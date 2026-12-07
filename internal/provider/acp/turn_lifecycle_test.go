package acp

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
)

func TestACPSteerReturnsErrNoActiveTurnWhenIdle(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	err := s.Steer(context.Background(), "follow up", provider.SendOptions{})
	if !errors.Is(err, ErrNoActiveTurn) {
		t.Fatalf("Steer when idle err = %v, want ErrNoActiveTurn", err)
	}
}

func TestACPFinishPromptNeverConfirmsCancelledOrClosing(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.inFlightPrompts = 1

	confirm := &pendingPromptConfirm{uuid: "uuid-cancel-1", content: "queued text"}
	s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, nil, confirm)

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventUserText {
			t.Fatalf("cancelled prompt must not emit EventUserText confirmation: %+v", ev)
		}
	}
}

func TestACPFinishPromptAsyncRPCErrorIncludesFailedProviderItemID(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.inFlightPrompts = 1

	confirm := &pendingPromptConfirm{uuid: "uuid-err-1", content: "bad prompt"}
	s.finishPrompt(nil, &RPCError{Method: "session/prompt", Code: ErrCodeInvalidParams, Message: "rejected"}, nil, confirm)

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventError {
			var m struct {
				FailedProviderItemID string `json:"failed_provider_item_id"`
			}
			if json.Unmarshal(ev.Meta, &m) == nil && m.FailedProviderItemID == "uuid-err-1" {
				return
			}
			t.Fatalf("EventError missing failed_provider_item_id, meta=%s", string(ev.Meta))
		}
	}
	t.Fatal("expected EventError on async RPC prompt failure")
}

func TestACPSpontaneousWakeDoesNotCloseWhileToolActive(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.turnOpen = true
	s.spontaneousTurnOpen = true
	s.activeTurnID = "wake-1"
	s.startedTools["call_1"] = NormalizedToolStart{ToolName: "Bash", ItemType: "command_execution"}

	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 1000, Size: 100000})

	mu.Lock()
	for _, ev := range events {
		if ev.Kind == provider.EventTurnComplete {
			mu.Unlock()
			t.Fatal("spontaneous wake closed prematurely while parent tool was still running")
		}
	}
	mu.Unlock()
	if !s.spontaneousTurnOpen {
		t.Fatal("spontaneousTurnOpen should remain true while tool is active")
	}
}

func TestExtractStructuredJSONObjectWithProseBraces(t *testing.T) {
	t.Parallel()
	got := extractStructuredJSONObject(`Use {foo} syntax when calling it. Here is the result: {"ok":true,"count":3}`)
	if string(got) != `{"ok":true,"count":3}` {
		t.Fatalf("extractStructuredJSONObject = %q, want {\"ok\":true,\"count\":3}", string(got))
	}
}

func TestACPOnResponseMultiSteerArmsNextConfirmAndSkipsCancelled(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	c0 := &pendingPromptConfirm{uuid: "u0", content: "first"}
	c0.confirmed.Store(true)
	c1 := &pendingPromptConfirm{uuid: "u1", content: "second"}
	c2 := &pendingPromptConfirm{uuid: "u2", content: "third"}
	s.wireInFlightPrompts = 3
	s.inFlightConfirms = []*pendingPromptConfirm{c0, c1, c2}

	settle0 := s.makeWirePromptSettler(c0)
	settle1 := s.makeWirePromptSettler(c1)
	settle2 := s.makeWirePromptSettler(c2)

	// Predecessor c0 completes with end_turn while 2 steered prompts remain -> arms c1!
	settle0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
	if len(s.armedConfirms) != 1 || s.armedConfirms[0] != c1 {
		t.Fatalf("after c0 end_turn, armedConfirms = %v, want [c1]", s.armedConfirms)
	}
	s.confirmArmedPrompt()

	// Next c1 is cancelled -> must NOT arm c2!
	settle1([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"cancelled"}}`))
	if len(s.armedConfirms) != 0 {
		t.Fatalf("after c1 cancelled, armedConfirms = %v, want empty", s.armedConfirms)
	}
	settle2([]byte(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}`))

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || events[0].Kind != provider.EventUserText || events[0].Content != "second" {
		t.Fatalf("unexpected confirmation events: %+v", events)
	}
}

type slowAfterPromptFlavor struct {
	DefaultFlavor
	// entered and release, when set, hold AfterPrompt until the test lets
	// it return.
	entered  chan struct{}
	release  chan struct{}
	override *PromptOutcomeOverride
}

func (f *slowAfterPromptFlavor) AfterPrompt(_ context.Context, _, _ string, _ any) *PromptOutcomeOverride {
	if f.release != nil {
		close(f.entered)
		<-f.release
	}
	return f.override
}

func TestACPInterruptWaitsForAfterPromptAndTurnComplete(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	fl := &slowAfterPromptFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.inFlightPrompts = 1
	s.activeFinishers = 1
	s.cancelling = true
	s.inFlightZeroCh = make(chan struct{})
	waitCh := s.inFlightZeroCh

	go func() {
		s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, nil, nil)
	}()
	<-fl.entered
	select {
	case <-waitCh:
		t.Fatal("inFlightZeroCh closed while AfterPrompt was still running")
	default:
	}
	close(fl.release)

	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("inFlightZeroCh did not close after finishPrompt")
	}

	mu.Lock()
	defer mu.Unlock()
	var sawComplete bool
	for _, ev := range events {
		if ev.Kind == provider.EventTurnComplete {
			sawComplete = true
		}
	}
	if !sawComplete {
		t.Fatalf("inFlightZeroCh closed BEFORE EventTurnComplete was emitted; events=%+v", events)
	}
}

func TestACPSteerFlushesPromptOneBeforeConfirmingPromptTwo(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	c0 := &pendingPromptConfirm{uuid: "u0", content: "first"}
	c0.confirmed.Store(true)
	c1 := &pendingPromptConfirm{uuid: "u1", content: "second"}
	s.wireInFlightPrompts = 2
	s.inFlightConfirms = []*pendingPromptConfirm{c0, c1}

	settle0 := s.makeWirePromptSettler(c0)
	// Buffer a chunk for Prompt #1 within the 35ms coalesce window.
	s.chunks.Buffer(provider.EventTextDelta, "tail of prompt 1")
	// Prompt #1 resolves on wire -> must flush & close block BEFORE arming c1.
	settle0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
	// First chunk of Prompt #2 confirms c1 and buffers Prompt #2 text.
	s.confirmArmedPrompt()
	s.chunks.Buffer(provider.EventTextDelta, "reply to prompt 2")
	s.chunks.CloseBlock()

	mu.Lock()
	defer mu.Unlock()
	var idxTail, idxStop, idxUser2, idxReply2 = -1, -1, -1, -1
	for i, ev := range events {
		switch {
		case ev.Kind == provider.EventTextDelta && ev.Content == "tail of prompt 1":
			idxTail = i
		case ev.Kind == provider.EventContentBlockStop && idxStop < 0:
			idxStop = i
		case ev.Kind == provider.EventUserText && ev.Content == "second":
			idxUser2 = i
		case ev.Kind == provider.EventTextDelta && ev.Content == "reply to prompt 2":
			idxReply2 = i
		}
	}
	if idxTail < 0 || idxStop <= idxTail || idxUser2 <= idxStop || idxReply2 <= idxUser2 {
		t.Fatalf("unexpected ordering tail=%d stop=%d user2=%d reply2=%d events=%+v", idxTail, idxStop, idxUser2, idxReply2, events)
	}
}

func TestACPPermissionCancelEmitsCommandCancelledForUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.inFlightPrompts = 1
	s.activeFinishers = 1
	s.cancelling = false // Not from Interrupt() — simulates RespondToApproval("cancel").
	confirm := &pendingPromptConfirm{uuid: "uuid-steer-perm-cancel", content: "queued steer"}

	s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, nil, confirm)

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventCommandLifecycle {
			var meta provider.CommandLifecycleMeta
			_ = json.Unmarshal(ev.Meta, &meta)
			if meta.CommandUUID == "uuid-steer-perm-cancel" && meta.State == provider.CommandCancelled {
				return
			}
		}
	}
	t.Fatalf("expected EventCommandLifecycle(cancelled) for unconfirmed steer, got %+v", events)
}

func TestACPSpontaneousWakeClosesWithBackgroundToolOpen(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.spontaneousTurnOpen = true
	s.activeTurnID = "wake-1"
	s.startedTools["bg-cmd-1"] = NormalizedToolStart{ToolName: "Bash", ItemType: "command_execution", IsBackground: true}

	s.handleUsageUpdate(1200, 100000)

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventTurnComplete {
			return
		}
	}
	t.Fatalf("expected spontaneous wake turn to close while only background tool is in startedTools, got %+v", events)
}

func TestACPAPIErrorEmitsAPIErrorEnumAndExpectTurnComplete(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	fl := &slowAfterPromptFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		override: &PromptOutcomeOverride{
			ErrorMessage: "RESOURCE_EXHAUSTED: quota exceeded",
			Failure: &provider.FailureMeta{
				Class:    provider.FailureTransient,
				Boundary: provider.FailureBoundaryTurn,
				Reason:   provider.FailureReasonUsageLimit,
				Code:     "rate_limit",
			},
		},
	}
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.inFlightPrompts = 1
	s.activeFinishers = 1

	s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 1, nil)

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventError {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["api_error_enum"] != "rate_limit" || m["expect_turn_complete"] != true {
				t.Fatalf("EventError meta = %v, want api_error_enum=rate_limit and expect_turn_complete=true", m)
			}
			return
		}
	}
	t.Fatalf("expected EventError with api_error_enum, got %+v", events)
}

// TestACPPreCanceledSendAndInterruptDoNotBlockOnQuestionActionMu verifies that
// Send and Interrupt check ctx.Err() BEFORE acquiring questionActionMu so a
// pre-cancelled context from StopSession never deadlocks against a
// RespondToUserInput holding questionActionMu.
func TestACPPreCanceledSendAndInterruptDoNotBlockOnQuestionActionMu(t *testing.T) {
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, &DefaultFlavor{Kind: provider.Agy}, &events, &mu)
	s.sessionID = "sess-qmu"

	s.questionActionMu.Lock()
	defer s.questionActionMu.Unlock()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	sendErrCh := make(chan error, 1)
	go func() {
		sendErrCh <- s.Send(canceledCtx, "hello", provider.SendOptions{})
	}()
	select {
	case err := <-sendErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send(canceledCtx) = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Send(canceledCtx) deadlocked on questionActionMu")
	}

	intErrCh := make(chan error, 1)
	go func() {
		intErrCh <- s.Interrupt(canceledCtx)
	}()
	select {
	case err := <-intErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Interrupt(canceledCtx) = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Interrupt(canceledCtx) deadlocked on questionActionMu")
	}
}

func TestACPSpontaneousWakeSteeredByExplicitPromptPreservesPreSteerWakeUsage(t *testing.T) {
	t.Parallel()
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		wakeUsage:     &provider.TokenUsage{InputTokens: 1500, CacheReadInputTokens: 25000, OutputTokens: 200},
		wakeModels: []provider.ModelTokenUsage{{
			Model:      "model-a",
			TokenUsage: provider.TokenUsage{InputTokens: 1500, CacheReadInputTokens: 25000, OutputTokens: 200},
		}},
		nudgedCh: make(chan string, 1),
	}

	bin := writeFakeACPServer(t, standardFakeACPServer)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "agy",
		Flavor:       fl,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ev := newEventCollector()
	sess, err := conn.Open(context.Background(), "t-steer-wake", SessionConfig{
		WorkDir: t.TempDir(),
		Flavor:  fl,
	}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// Open a spontaneous wake turn (also verifies NudgeSubagentWatchers fired).
	sess.ensureSpontaneousTurnOpen()
	select {
	case sid := <-fl.nudgedCh:
		if sid == "" {
			t.Fatal("NudgeSubagentWatchers received empty sessionID")
		}
	case <-time.After(time.Second):
		t.Fatal("ensureSpontaneousTurnOpen did not nudge subagent watchers")
	}

	// Explicit user Send steers into the open spontaneous wake; standardFakeACPServer
	// default prompt returns inputTokens=400, cachedReadTokens=500, outputTokens=120.
	if err := sess.Send(context.Background(), "Follow-up direction", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	done := ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTurnComplete
	})

	got, ok := done.TurnComplete.(*provider.WireTurnCompleteMeta)
	if !ok || got.Usage == nil {
		t.Fatalf("missing EventTurnComplete usage after steering spontaneous wake: %+v", done.TurnComplete)
	}
	// Combined usage: 1500+400 input, 25000+500 cache read, 200+120 output.
	if got.Usage.InputTokens != 1900 || got.Usage.CacheReadInputTokens != 25500 || got.Usage.OutputTokens != 320 {
		t.Fatalf("combined usage = %+v, want in=1900 cache=25500 out=320", got.Usage)
	}
	if len(got.ModelUsage) != 1 || got.ModelUsage[0].InputTokens != 1900 || got.ModelUsage[0].OutputTokens != 320 {
		t.Fatalf("combined ModelUsage = %+v", got.ModelUsage)
	}
}
