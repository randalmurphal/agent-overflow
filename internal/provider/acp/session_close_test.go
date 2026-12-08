package acp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workgroup"
)

// assertNoAdmittedPrompts fails when a prompt's admission outlived a refused
// response waiter.
func assertNoAdmittedPrompts(t *testing.T, s *Session) {
	t.Helper()
	s.mu.Lock()
	inFlight, finishers, wire := s.inFlightPrompts, s.activeFinishers, s.wireInFlightPrompts
	s.mu.Unlock()
	if inFlight != 0 || finishers != 0 || wire != 0 {
		t.Fatalf("admitted prompt counters after Close = inFlight %d, finishers %d, wire %d; want 0", inFlight, finishers, wire)
	}
	if n := s.prompts.Members(); n != 0 {
		t.Fatalf("prompt waiters running after Close: %d", n)
	}
	s.conn.pendingMu.Lock()
	pending := len(s.conn.pending)
	s.conn.pendingMu.Unlock()
	if pending != 0 {
		t.Fatalf("Conn keeps %d pending responses nobody will read", pending)
	}
}

// closeOnEvent opens a session on conn that calls Close from inside the
// first event matching pred, as an app teardown racing a prompt does.
func closeOnEvent(t *testing.T, conn *Conn, pred func(provider.ProviderEvent) bool) (*Session, *eventCollector, <-chan error) {
	t.Helper()
	ev := newEventCollector()
	closed := make(chan error, 1)
	var once sync.Once
	var sess *Session
	sess, err := conn.Open(t.Context(), "thread-close-race", SessionConfig{
		WorkDir: t.TempDir(),
		Flavor:  questionTestFlavor{DefaultFlavor{Kind: "acp"}},
	}, func(e provider.ProviderEvent) {
		ev.record(e)
		if pred(e) {
			once.Do(func() { closed <- sess.Close() })
		}
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return sess, ev, closed
}

// A Close that lands after a prompt reached the wire but before its response
// waiter started refuses the waiter and returns everything the prompt took.
func TestCloseBeforePromptWaiterStartsReturnsAdmission(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	sess, _, closed := closeOnEvent(t, conn, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTurnStart
	})

	err := sess.Send(t.Context(), "STEER_SLOW", provider.SendOptions{})
	if err == nil || !strings.Contains(err.Error(), "session is closed") {
		t.Fatalf("Send = %v, want session is closed", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertNoAdmittedPrompts(t, sess)
}

// The ask_question follow-up prompt has the same admission and refusal.
func TestCloseBeforeFollowUpWaiterStartsReturnsAdmission(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	sess, ev, closed := closeOnEvent(t, conn, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventToolComplete && e.ItemID == "call_q_1"
	})

	if err := sess.Send(t.Context(), "ASK_TOOL_Q", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	qEvt := ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventUserInputRequest && e.ItemID == "call_q_1"
	})
	var req provider.UserInputRequest
	if err := json.Unmarshal(qEvt.Meta, &req); err != nil {
		t.Fatalf("decode question: %v", err)
	}
	// The first turn is held open for the question; let its waiter finish.
	sess.prompts.Wait()
	if err := sess.RespondToUserInput(t.Context(), provider.UserInputResponse{
		RequestID: req.RequestID,
		Decision:  "accept",
		Answers:   map[string]provider.UserInputAnswer{req.Questions[0].ID: {"Beta"}},
	}); err != nil {
		t.Fatalf("RespondToUserInput: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertNoAdmittedPrompts(t, sess)
}

// Closing the Conn under a running prompt must not surface the cancellation
// of the Conn's operation context as a turn error: readLoop marks every
// Session closing before it cancels that context.
func TestConnCloseUnderRunningPromptReportsNoCancellation(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	ev := newEventCollector()
	sess, err := conn.Open(t.Context(), "thread-conn-close", SessionConfig{WorkDir: t.TempDir()}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := sess.Send(t.Context(), "STEER_SLOW", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("Conn.Close: %v", err)
	}
	for _, e := range ev.all() {
		if e.Kind == provider.EventError && strings.Contains(e.Content, "context canceled") {
			t.Fatalf("Conn.Close surfaced a cancellation as a turn error: %+v", e)
		}
	}
}

// Session.Close waits for a chunk emit in progress, so no streamed text is
// delivered after Close returns.
func TestSessionCloseWaitsForInFlightChunkEmit(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sess, err := conn.Open(t.Context(), "thread-close-chunk", SessionConfig{WorkDir: t.TempDir()}, func(e provider.ProviderEvent) {
		if e.Kind == provider.EventTextDelta {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	go sess.chunks.Buffer(provider.EventTextDelta, strings.Repeat("x", chunkCoalesceBytes))
	<-entered

	closed := make(chan error, 1)
	go func() { closed <- sess.Close() }()
	select {
	case <-closed:
		t.Fatal("Session.Close returned while a chunk emit was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Session.Close did not return after the emit ended")
	}
}

func TestACPMarkClosingCancelsSessionCtxToUnblockQuestionActionMu(t *testing.T) {
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, &DefaultFlavor{Kind: provider.Agy}, &events, &mu)

	select {
	case <-s.sessionCtx.Done():
		t.Fatal("sessionCtx already cancelled before MarkClosing")
	default:
	}

	s.MarkClosing()

	if !s.closing.Load() {
		t.Fatal("MarkClosing did not set closing flag")
	}
	select {
	case <-s.sessionCtx.Done():
	default:
		t.Fatal("MarkClosing did not cancel sessionCtx (would leave questionActionMu holder wedged)")
	}
}

// TestACPMarkClosingPreservesSessionCancelObligationInClose proves that when
// MarkClosing() cancels sessionCtx and local prompt finishers decrement
// inFlightPrompts back to 0 before Close() runs, Close() STILL sends
// session/cancel on a pooled server that lacks session/close.
func TestACPMarkClosingPreservesSessionCancelObligationInClose(t *testing.T) {
	cancelMarker := t.TempDir() + "/cancel_seen"
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"test","version":"1.0"},"agentCapabilities":{"loadSession":false}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-cancel-check"}}\n' "$id"
      ;;
    *'"method":"session/cancel"'*)
      echo seen > "` + cancelMarker + `"
      ;;
    *'"method":"session/close"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}\n' "$id"
      ;;
    *'"id":'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	bin := writeFakeACPServer(t, script)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "acp",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	sess, err := conn.OpenPooled(context.Background(), "thread-cancel-obl", SessionConfig{
		WorkDir: t.TempDir(),
	}, func(provider.ProviderEvent) {}, nil)
	if err != nil {
		t.Fatalf("OpenPooled: %v", err)
	}

	// Simulate an active prompt whose local finisher decrements inFlightPrompts
	// to 0 right after MarkClosing() cancels sessionCtx, BEFORE Close() runs.
	sess.mu.Lock()
	sess.inFlightPrompts = 1
	sess.mu.Unlock()

	sess.MarkClosing()

	sess.mu.Lock()
	sess.inFlightPrompts = 0
	sess.mu.Unlock()

	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	waitfor.Within(t, 10*time.Second, "Close to send session/cancel after MarkClosing let inFlightPrompts drop to 0", func() bool {
		_, err := os.Stat(cancelMarker)
		return err == nil
	})
}

// TestACPDrainPendingApprovalsHonorsContextOnFullPipe proves that draining
// pending permission responses during Interrupt or Close uses WriteLineCtx and
// unblocks promptly when provider stdin is full instead of hanging forever.
func TestACPDrainPendingApprovalsHonorsContextOnFullPipe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	proc, err := provider.Spawn(ctx, provider.Watched(procutiltest.Reaper()), provider.SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "sleep 60"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = proc.Kill() }()

	conn := newTestConn(t, proc)
	conn.requestTimeout = time.Second
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, &DefaultFlavor{Kind: provider.Agy}, &events, &mu)
	s.conn = conn
	s.sessionID = "sess-full-pipe-perm"

	// Fill stdin pipe completely with exact 4096-byte frames.
	filler := make([]byte, 4095)
	for i := range filler {
		filler[i] = 'a'
	}
	for i := 0; i < 256; i++ {
		fillCtx, fillCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		err := proc.WriteLineCtx(fillCtx, filler)
		fillCancel()
		if err != nil {
			break
		}
	}

	// Track a pending permission and exercise Interrupt(ctx) cancellation.
	s.approvals.Track("perm-1", provider.EventApprovalResolved, nil)
	s.mu.Lock()
	s.pendingPerms["perm-1"] = pendingPermission{rpcID: json.RawMessage(`99`)}
	s.mu.Unlock()

	// The deadline ends the drain write blocked on the full pipe.
	intCtx, cancelInt := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelInt()
	intDone := make(chan error, 1)
	go func() {
		intDone <- s.Interrupt(intCtx)
	}()

	select {
	case <-intDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ACP Interrupt hung draining pending permission on full stdin pipe")
	}

	// Exercise actual Session.Close() on the full stdin pipe with a pending permission.
	s.approvals.Track("perm-2", provider.EventApprovalResolved, nil)
	s.mu.Lock()
	s.pendingPerms["perm-2"] = pendingPermission{rpcID: json.RawMessage(`100`)}
	s.closeTimeout = 100 * time.Millisecond
	s.mu.Unlock()

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ACP Session.Close() hung draining pending permission on full stdin pipe")
	}
}

// A pooled session whose process is gone, or condemned by an aborted stdin
// write, closes without error before the connection's read loop has seen the
// exit: no session is left that session/close could have failed to close.
// The condemned process is killed.
func TestACPCloseReportsNoErrorForAGoneOrCondemnedProcess(t *testing.T) {
	for name, condemn := range map[string]func(*testing.T, context.Context, *provider.Process){
		"a stdin write was aborted partway": func(t *testing.T, ctx context.Context, proc *provider.Process) {
			// A line larger than the pipe buffer is cut off by its deadline.
			writeCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			if err := proc.WriteLineCtx(writeCtx, []byte(strings.Repeat("a", 1<<20))); !errors.Is(err, provider.ErrStdinWriteAborted) {
				t.Fatalf("WriteLineCtx of a line larger than the pipe = %v; want ErrStdinWriteAborted", err)
			}
		},
		"the process exited": func(_ *testing.T, _ context.Context, proc *provider.Process) {
			_ = proc.Kill()
			<-proc.Done()
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			proc, err := provider.Spawn(ctx, provider.Watched(procutiltest.Reaper()), provider.SpawnConfig{
				Binary: "sh",
				Args:   []string{"-c", "sleep 60"},
			})
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			defer func() { _ = proc.Kill() }()
			var mu sync.Mutex
			var events []provider.ProviderEvent
			s := newUnitSession(t, &DefaultFlavor{Kind: provider.Agy}, &events, &mu)
			// No read loop runs, so the connection never reads as closed.
			s.conn = newTestConn(t, proc)
			s.conn.requestTimeout = time.Second
			s.sessionID = "sess-gone-process"
			s.closeTimeout = 100 * time.Millisecond
			condemn(t, ctx, proc)
			if err := s.Close(); err != nil {
				t.Fatalf("Close() = %v; want nil", err)
			}
			select {
			case <-proc.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the condemned process is still running after Close()")
			}
		})
	}
}

// TestACPCloseSurfacesSessionCancelErrorWhenSessionCloseUnsupported verifies
// that when a pooled ACP server does not support session/close (-32601) and
// writing session/cancel for an in-flight prompt fails, Session.Close() returns
// the cancel error instead of silently returning nil.
func TestACPCloseSurfacesSessionCancelErrorWhenSessionCloseUnsupported(t *testing.T) {
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"test","version":"1.0"},"agentCapabilities":{"loadSession":false}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-cancel-err"}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}\n' "$id"
      ;;
    *'"id":'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	bin := writeFakeACPServer(t, script)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "acp",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	sess, err := conn.OpenPooled(context.Background(), "thread-cancel-err", SessionConfig{
		WorkDir: t.TempDir(),
	}, func(provider.ProviderEvent) {}, nil)
	if err != nil {
		t.Fatalf("OpenPooled: %v", err)
	}

	injected := errors.New("injected session/cancel write failure")
	conn.testWriteNotification = func(_ context.Context, method string, _ any) error {
		if method == "session/cancel" {
			return injected
		}
		return nil
	}

	sess.mu.Lock()
	sess.inFlightPrompts = 1
	sess.mu.Unlock()

	closeErr := sess.Close()
	if closeErr == nil {
		t.Fatal("Close() = nil, want session/cancel error when session/close is unsupported")
	}
	if !errors.Is(closeErr, injected) {
		t.Fatalf("Close() error = %v, want wrapped %v", closeErr, injected)
	}
}

type blockingBeforePromptFlavor struct {
	*DefaultFlavor
	entered chan struct{}
	release chan struct{}
}

func (f *blockingBeforePromptFlavor) BeforePrompt(_ context.Context, _ string) any {
	close(f.entered)
	<-f.release
	return nil
}

// TestACPBeforePromptMarkClosingRacePreventsLateAdmission proves that when
// MarkClosing() runs while Send() is inside BeforePrompt() (before acquiring
// s.mu to increment inFlightPrompts), dispatchPrompt observes s.closing under
// s.mu and refuses to admit or write session/prompt onto the wire.
func TestACPBeforePromptMarkClosingRacePreventsLateAdmission(t *testing.T) {
	promptMarker := t.TempDir() + "/prompt_seen"
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"test","version":"1.0"},"agentCapabilities":{"loadSession":false}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-before-prompt-race"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      echo seen > "` + promptMarker + `"
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}\n' "$id"
      ;;
    *'"id":'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	bin := writeFakeACPServer(t, script)
	flavor := &blockingBeforePromptFlavor{
		DefaultFlavor: &DefaultFlavor{Kind: provider.Agy},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "acp",
		Flavor:       flavor,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	sess, err := conn.OpenPooled(context.Background(), "thread-before-prompt-race", SessionConfig{
		WorkDir: t.TempDir(),
	}, func(provider.ProviderEvent) {}, nil)
	if err != nil {
		t.Fatalf("OpenPooled: %v", err)
	}

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- sess.Send(context.Background(), "late prompt", provider.SendOptions{})
	}()

	select {
	case <-flavor.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("Send did not enter BeforePrompt")
	}

	// MarkClosing runs while Send is suspended inside BeforePrompt (inFlightPrompts == 0).
	sess.MarkClosing()
	close(flavor.release)

	select {
	case sendErr := <-sendDone:
		if sendErr == nil {
			t.Fatal("Send() = nil after MarkClosing(), want closed-session error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Send() did not return after BeforePrompt release")
	}

	sess.mu.Lock()
	inFlight := sess.inFlightPrompts
	sess.mu.Unlock()
	if inFlight != 0 {
		t.Fatalf("inFlightPrompts = %d after rejected Send, want 0", inFlight)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(promptMarker); err == nil {
		t.Fatal("session/prompt was written to the wire after MarkClosing()")
	}
}

// When the Conn goes away under a Session, the Session joins its workers
// before its teardown status: consumers retire a session on that status, so
// a prompt finishing in AfterPrompt must not emit after it.
func TestConnLossJoinsSessionWorkersBeforeTeardownStatus(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	fl := &slowAfterPromptFlavor{
		DefaultFlavor: DefaultFlavor{Kind: "acp"},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	ev := newEventCollector()
	sess, err := conn.Open(t.Context(), "thread-conn-loss", SessionConfig{WorkDir: t.TempDir(), Flavor: fl}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := sess.Send(t.Context(), "hello", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	<-fl.entered

	closed := make(chan error, 1)
	go func() { closed <- conn.Close() }()
	sawStatus := func() bool {
		for _, e := range ev.all() {
			if e.Kind == provider.EventSessionStatus {
				return true
			}
		}
		return false
	}
	waitfor.Within(t, 10*time.Second, "the teardown status or a join of the running prompt", func() bool {
		return sawStatus() || sess.prompts.Waiting()
	})
	close(fl.release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Conn.Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Conn.Close did not return")
	}
	if !sawStatus() {
		t.Fatal("Conn.Close returned before the Session emitted its teardown status")
	}

	for name, g := range map[string]*workgroup.Group{
		"prompts": &sess.prompts, "subagentWatchers": &sess.subagentWatchers, "bgCmdWatchers": &sess.bgCmdWatchers,
	} {
		if g.Go(func() {}) {
			t.Errorf("%s admitted a worker after the Conn was lost", name)
		}
	}
	// Let a waiter that outlived the teardown finish emitting before the
	// order is checked.
	sess.prompts.Wait()
	all := ev.all()
	status := -1
	for i, e := range all {
		if e.Kind == provider.EventSessionStatus {
			status = i
			break
		}
	}
	if status < 0 {
		t.Fatal("no teardown status after the Conn closed")
	}
	if later := all[status+1:]; len(later) != 0 {
		t.Fatalf("events after the teardown status: %+v", later)
	}
}

// Losing a pooled Conn stops every Session on it before any of them joins
// its workers: one Session still finishing a prompt neither keeps a sibling
// running nor keeps the dead Conn looking usable to the pool.
func TestConnLossStopsEverySessionBeforeJoiningAny(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	fl := &slowAfterPromptFlavor{
		DefaultFlavor: DefaultFlavor{Kind: "acp"},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	var releaseOnce sync.Once
	releasePrompt := func() { releaseOnce.Do(func() { close(fl.release) }) }
	t.Cleanup(releasePrompt) // runs before the Conn's cleanup Close
	busyEvents := newEventCollector()
	busy, err := conn.OpenPooled(t.Context(), "thread-busy", SessionConfig{WorkDir: t.TempDir(), Flavor: fl}, busyEvents.record, func() {})
	if err != nil {
		t.Fatalf("Open busy: %v", err)
	}
	idle, err := conn.OpenPooled(t.Context(), "thread-idle", SessionConfig{WorkDir: t.TempDir()}, func(provider.ProviderEvent) {}, func() {})
	if err != nil {
		t.Fatalf("Open idle: %v", err)
	}
	if err := busy.Send(t.Context(), "hello", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	<-fl.entered

	_ = conn.proc.Kill()
	select {
	case <-conn.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Conn.Done stayed open while one Session finished a prompt")
	}
	if idle.sessionCtx.Err() == nil || !idle.closing.Load() {
		t.Fatal("sibling Session still running after Conn.Done closed")
	}
	select {
	case <-conn.readDone:
		t.Fatal("readLoop finished before the busy Session joined its prompt")
	default:
	}

	releasePrompt()
	select {
	case <-conn.readDone:
	case <-time.After(10 * time.Second):
		t.Fatal("readLoop did not finish after the prompt was released")
	}
	all := busyEvents.all()
	if last := all[len(all)-1]; last.Kind != provider.EventSessionStatus {
		t.Fatalf("busy Session's last event = %s, want its teardown status", last.Kind)
	}
}
