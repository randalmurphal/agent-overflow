package codex

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

func TestInterruptSubagentTargetsOwnedChildTurnAndIsIdempotent(t *testing.T) {
	t.Parallel()
	events := make(chan provider.ProviderEvent, 4)
	s, fx := newCapturingSession(t, "root-provider-thread")
	s.onEvent = func(event provider.ProviderEvent) { events <- event }
	ownChild(t, s, "root-provider-thread", "child-provider-thread", "/root/reviewer", "spawn-1")
	s.drainDeferredChildWireEvents("child-provider-thread")
	feed(t, s, []byte(`{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"child-provider-thread","turn":{"id":"child-turn-7"}}}`))

	answerer := newPendingAnswerer(t, s)
	done := make(chan struct {
		stopped bool
		err     error
	}, 1)
	go func() {
		stopped, err := s.InterruptSubagent(context.Background(), "spawn-1")
		done <- struct {
			stopped bool
			err     error
		}{stopped, err}
	}()
	answerer.answer(t, `{}`)
	result := <-done
	if result.err != nil || !result.stopped {
		t.Fatalf("InterruptSubagent = (%v, %v), want (true, nil)", result.stopped, result.err)
	}

	frames := waitForCapturedRawFrames(t, fx, 1)
	var request struct {
		Method string `json:"method"`
		Params struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frames[0], &request); err != nil {
		t.Fatalf("decode interrupt request: %v", err)
	}
	if request.Method != "turn/interrupt" || request.Params.ThreadID != "child-provider-thread" || request.Params.TurnID != "child-turn-7" {
		t.Fatalf("interrupt request = %+v, want child-provider-thread/child-turn-7", request)
	}

	for {
		select {
		case event := <-events:
			if event.Kind == provider.EventSubagentStatus && event.ParentToolUseID == "spawn-1" {
				var meta struct {
					Status string `json:"status"`
				}
				if err := json.Unmarshal(event.Meta, &meta); err != nil {
					t.Fatalf("decode child status event: %v", err)
				}
				if meta.Status != "interrupted" {
					continue
				}
				goto statusObserved
			}
		case <-time.After(3 * time.Second):
			t.Fatal("interrupted child status event not emitted")
		}
	}

statusObserved:
	stopped, err := s.InterruptSubagent(context.Background(), "spawn-1")
	if err != nil || stopped {
		t.Fatalf("repeated InterruptSubagent = (%v, %v), want (false, nil)", stopped, err)
	}
	if got := len(readCapturedRawFrames(t, fx)); got != 1 {
		t.Fatalf("repeated stop wrote %d interrupt requests, want 1", got)
	}
}

func TestInterruptSubagentUsesStartupInterruptBeforeTurnStarted(t *testing.T) {
	t.Parallel()
	s, fx := newCapturingSession(t, "root-provider-thread")
	ownChild(t, s, "root-provider-thread", "child-pending", "", "spawn-pending")
	answerer := newPendingAnswerer(t, s)

	done := make(chan error, 1)
	go func() {
		_, err := s.InterruptSubagent(context.Background(), "spawn-pending")
		done <- err
	}()
	answerer.answer(t, `{}`)
	if err := <-done; err != nil {
		t.Fatalf("InterruptSubagent pending start: %v", err)
	}

	frames := waitForCapturedRawFrames(t, fx, 1)
	var request struct {
		Params struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frames[0], &request); err != nil {
		t.Fatalf("decode startup interrupt request: %v", err)
	}
	if request.Params.ThreadID != "child-pending" || request.Params.TurnID != "" {
		t.Fatalf("startup interrupt params = %+v, want child-pending with empty turnId", request.Params)
	}
}

func TestInterruptSubagentDropsIntentAcrossRootRevert(t *testing.T) {
	t.Parallel()
	called := false
	s := &Session{
		collab: sessionCollabState{
			childParentByThread: map[string]string{"child": "spawn"},
			childRuntimeByThread: map[string]childRuntimeState{
				"child": {phase: childRuntimeRunning, turnID: "child-turn", generation: 1},
			},
		},
		interruptChildTurnFn: func(context.Context, string, string) error {
			called = true
			return nil
		},
	}
	fence := s.CaptureInterruptFence()
	s.revertEpoch.Add(1)
	stopped, err := s.interruptSubagentIfCurrent(context.Background(), "spawn", fence)
	if err != nil || stopped {
		t.Fatalf("stale InterruptSubagent = (%v, %v), want (false, nil)", stopped, err)
	}
	if called {
		t.Fatal("stale child interrupt reached the reloaded provider thread")
	}
	if runtime := s.collab.childRuntimeByThread["child"]; runtime.phase != childRuntimeRunning {
		t.Fatalf("stale child interrupt changed runtime to %v", runtime.phase)
	}
}

func TestInterruptSubagentTargetsNestedLaunchWithoutStoppingAncestor(t *testing.T) {
	t.Parallel()
	var targets []string
	s := &Session{
		threadID: "ao-thread",
		collab: sessionCollabState{
			childParentByThread: map[string]string{
				"parent-child": "spawn-parent",
				"nested-child": "spawn-nested",
			},
			childRuntimeByThread: map[string]childRuntimeState{
				"parent-child": {phase: childRuntimeRunning, turnID: "parent-turn", generation: 1},
				"nested-child": {phase: childRuntimeRunning, turnID: "nested-turn", generation: 1},
			},
		},
		onEvent: func(provider.ProviderEvent) {},
		interruptChildTurnFn: func(_ context.Context, childThreadID, turnID string) error {
			targets = append(targets, childThreadID+"/"+turnID)
			return nil
		},
	}
	stopped, err := s.InterruptSubagent(context.Background(), "spawn-nested")
	if err != nil || !stopped {
		t.Fatalf("InterruptSubagent nested = (%v, %v)", stopped, err)
	}
	if len(targets) != 1 || targets[0] != "nested-child/nested-turn" {
		t.Fatalf("nested stop targets = %v, want nested child only", targets)
	}
	s.mu.Lock()
	ancestor := s.collab.childRuntimeByThread["parent-child"]
	s.mu.Unlock()
	if ancestor.phase != childRuntimeRunning || ancestor.turnID != "parent-turn" {
		t.Fatalf("ancestor runtime changed: %+v", ancestor)
	}
}

func TestInterruptSubagentDrainsOnlyTargetChildApprovals(t *testing.T) {
	t.Parallel()
	s := NewInterruptSubagentTestSession("spawn-1", func(context.Context, string, string) error { return nil })
	s.approvals.TrackScoped("root-approval", provider.EventApprovalResolved, nil, "test-root-thread")
	s.approvals.TrackScoped("child-approval", provider.EventApprovalResolved, nil, "test-child-thread")
	s.approvals.TrackScoped("sibling-approval", provider.EventApprovalResolved, nil, "sibling-child-thread")

	stopped, err := s.InterruptSubagent(context.Background(), "spawn-1")
	if err != nil || !stopped {
		t.Fatalf("InterruptSubagent = (%v, %v)", stopped, err)
	}
	if s.approvals.Claim("child-approval", provider.EventApprovalResolved) {
		t.Fatal("target child approval remained pending")
	}
	if !s.approvals.Claim("root-approval", provider.EventApprovalResolved) {
		t.Fatal("target child stop drained the root approval")
	}
	if !s.approvals.Claim("sibling-approval", provider.EventApprovalResolved) {
		t.Fatal("target child stop drained the sibling approval")
	}
}

func TestInterruptSubagentDoesNotPanicWhenSessionClosesMidInterrupt(t *testing.T) {
	t.Parallel()
	var events []provider.ProviderEvent
	var s *Session
	s = &Session{
		ctx:      t.Context(),
		threadID: "ao-thread",
		collab: sessionCollabState{
			childParentByThread: map[string]string{"child": "spawn"},
			childRuntimeByThread: map[string]childRuntimeState{
				// Pending child has empty turnID and generation 0, which used to
				// bypass finishChildInterrupt's generation check and write to a
				// nil childRuntimeByThread map after Close() zeroed s.collab.
				"child": {phase: childRuntimePending},
			},
		},
		onEvent: func(ev provider.ProviderEvent) {
			events = append(events, ev)
		},
		interruptChildTurnFn: func(context.Context, string, string) error {
			if err := s.Close(); err != nil {
				t.Errorf("Close() during interrupt: %v", err)
			}
			return nil
		},
	}

	stopped, err := s.InterruptSubagent(context.Background(), "spawn")
	if err != nil {
		t.Fatalf("InterruptSubagent err = %v, want nil", err)
	}
	if !stopped {
		t.Fatal("expected interrupt RPC completion to report stopped=true")
	}
	if len(events) != 0 {
		t.Fatalf("expected no post-close status events, got %+v", events)
	}
	s.mu.Lock()
	runtimeMap := s.collab.childRuntimeByThread
	s.mu.Unlock()
	if runtimeMap != nil {
		t.Fatalf("expected closed session childRuntimeByThread to remain nil, got %+v", runtimeMap)
	}
}

func TestClosedSessionGuardsChildRuntimeAndRouteRegistration(t *testing.T) {
	t.Parallel()
	conn := &Conn{
		byThread:    make(map[string]*Session),
		bySessionID: make(map[string]*Session),
		loaded:      make(map[string]struct{}),
		allSessions: make(map[*Session]struct{}),
	}
	s := &Session{
		ctx:      t.Context(),
		threadID: "ao-thread",
		conn:     conn,
		collab: sessionCollabState{
			childParentByThread:  map[string]string{"child": "spawn"},
			childRuntimeByThread: map[string]childRuntimeState{"child": {phase: childRuntimePending}},
		},
	}
	conn.allSessions[s] = struct{}{}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	conn.detachSession(s, "", "", []string{"child"})

	if s.recordChildTurnStarted("child", "turn-1") {
		t.Fatal("recordChildTurnStarted succeeded on closed session")
	}
	if s.recordChildTurnCompleted("child", "turn-1") {
		t.Fatal("recordChildTurnCompleted succeeded on closed session")
	}
	if conn.registerChildRoute("child", s) {
		t.Fatal("registerChildRoute claimed frames on closed/detached session")
	}
	conn.routesMu.Lock()
	_, routed := conn.byThread["child"]
	conn.routesMu.Unlock()
	if routed {
		t.Fatal("registerChildRoute re-inserted closed session into byThread")
	}
	s.mu.Lock()
	runtimeMap := s.collab.childRuntimeByThread
	s.mu.Unlock()
	if runtimeMap != nil {
		t.Fatalf("closed session reallocated childRuntimeByThread: %+v", runtimeMap)
	}
}

func TestInterruptSubagentDoesNotEmitOrMutateWhenCloseFinishesDuringApprovalDrain(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	pipe := newLinePipe(func(line []byte) {
		var frame map[string]json.RawMessage
		if json.Unmarshal(line, &frame) == nil && string(frame["id"]) == "42" {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
	})
	conn := &Conn{
		proc:        pipe,
		byThread:    make(map[string]*Session),
		bySessionID: make(map[string]*Session),
		loaded:      make(map[string]struct{}),
		allSessions: make(map[*Session]struct{}),
		pending:     make(map[int64]chan json.RawMessage),
		done:        make(chan struct{}),
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		pipe.exit()
	})

	var eventsMu sync.Mutex
	var events []provider.ProviderEvent
	s := &Session{
		ctx:      t.Context(),
		threadID: "ao-thread",
		conn:     conn,
		ownsConn: false,
		collab: sessionCollabState{
			childParentByThread: map[string]string{"child": "spawn"},
			childRuntimeByThread: map[string]childRuntimeState{
				"child": {phase: childRuntimeRunning, turnID: "turn-1", generation: 1},
			},
		},
		onEvent: func(ev provider.ProviderEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		},
		interruptChildTurnFn: func(context.Context, string, string) error { return nil },
	}
	conn.allSessions[s] = struct{}{}
	s.approvals.TrackScoped("42", provider.EventApprovalResolved, nil, "child")

	done := make(chan error, 1)
	go func() {
		_, err := s.InterruptSubagent(context.Background(), "spawn")
		done <- err
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scoped approval drain write")
	}

	// Close finishes while the scoped approval drain is blocked writing to the
	// pipe. Because the approval was already removed from s.approvals, Close
	// completes teardown and zeroes childLifecycleRevision before release.
	if err := s.Close(); err != nil {
		t.Fatalf("Close() during approval drain: %v", err)
	}
	close(release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("InterruptSubagent err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for InterruptSubagent to return")
	}

	eventsMu.Lock()
	gotEvents := append([]provider.ProviderEvent(nil), events...)
	eventsMu.Unlock()
	teardownIdx := -1
	for i, ev := range gotEvents {
		if ev.Kind == provider.EventSessionStatus && ev.Content == "disconnected" {
			teardownIdx = i
			break
		}
	}
	if teardownIdx < 0 {
		t.Fatalf("expected teardown disconnected status event, got %+v", gotEvents)
	}
	if len(gotEvents) != teardownIdx+1 {
		t.Fatalf("unexpected events emitted after disconnect: %+v", gotEvents[teardownIdx+1:])
	}

	s.childLifecycleMu.Lock()
	rev := s.childLifecycleRevision
	s.childLifecycleMu.Unlock()
	if rev != nil {
		t.Fatalf("closed session recreated childLifecycleRevision: %+v", rev)
	}
}

func TestEmitRecoveredChildStatusSkipsAfterDisconnect(t *testing.T) {
	t.Parallel()
	var eventsMu sync.Mutex
	var events []provider.ProviderEvent
	s := &Session{
		ctx:      t.Context(),
		threadID: "ao-thread",
		collab: sessionCollabState{
			childParentByThread:  map[string]string{"child": "spawn"},
			childRuntimeByThread: map[string]childRuntimeState{},
		},
		onEvent: func(ev provider.ProviderEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		},
	}

	// Simulate an unexpected EOF disconnect: onConnClosed emits teardown
	// (setting teardownEmitted=true) while s.closing remains false.
	s.onConnClosed(nil, false)
	if s.closing.Load() {
		t.Fatal("expected unexpected disconnect to leave closing=false")
	}

	eventsMu.Lock()
	beforeCount := len(events)
	eventsMu.Unlock()

	recovered := provider.ProviderEvent{
		Kind:            provider.EventSubagentStatus,
		ThreadID:        "ao-thread",
		ParentToolUseID: "spawn",
		TurnID:          "turn-recovered",
		Meta:            json.RawMessage(`{"status":"running"}`),
	}
	if s.emitRecoveredChildStatus("child", 0, recovered) {
		t.Fatal("emitRecoveredChildStatus succeeded after teardown disconnect")
	}

	eventsMu.Lock()
	afterCount := len(events)
	eventsMu.Unlock()
	if afterCount != beforeCount {
		t.Fatalf("emitRecoveredChildStatus emitted %d event(s) after disconnect", afterCount-beforeCount)
	}
	s.mu.Lock()
	_, mutated := s.collab.childRuntimeByThread["child"]
	s.mu.Unlock()
	if mutated {
		t.Fatal("emitRecoveredChildStatus mutated childRuntimeByThread after disconnect")
	}
}
