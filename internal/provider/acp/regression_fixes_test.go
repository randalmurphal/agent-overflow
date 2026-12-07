package acp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
)

type testChildAndCompactionFlavor struct {
	DefaultFlavor
	mu          sync.Mutex
	launchByCID map[string]string
	compactions map[int]*CompactionEvent
}

func (f *testChildAndCompactionFlavor) ResolveSubagentLaunch(_ context.Context, _, childID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.launchByCID[childID]
	return id, ok
}

func (f *testChildAndCompactionFlavor) DetectCompaction(_ context.Context, _ string, afterIdx int) (int, *CompactionEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bestIdx := afterIdx
	var best *CompactionEvent
	for idx, ev := range f.compactions {
		if idx > bestIdx {
			bestIdx = idx
			best = ev
		}
	}
	return bestIdx, best
}

func newUnitSession(flavor Flavor, collect *[]provider.ProviderEvent, mu *sync.Mutex) *Session {
	if flavor == nil {
		flavor = DefaultFlavor{Kind: provider.Agy}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Session{
		threadID:             "t-unit",
		sessionID:            "11111111-1111-4111-8111-111111111111",
		flavor:               flavor,
		startedTools:         make(map[string]NormalizedToolStart),
		childStartedTools:    make(map[string]NormalizedToolStart),
		childLaunchByConvID:  make(map[string]string),
		trackedSubagents:     make(map[string]SubagentLaunchContext),
		pendingPerms:         make(map[string]pendingPermission),
		pendingToolQuestions: make(map[string]pendingToolQuestion),
		lastCompactionIdx:    -1,
		sessionCtx:           ctx,
		sessionCancel:        cancel,
		readDone:             make(chan struct{}),
		onEvent: func(ev provider.ProviderEvent) {
			mu.Lock()
			*collect = append(*collect, ev)
			mu.Unlock()
		},
	}
}

func TestACPContentBlockStopSeparatesConsecutiveModelTurns(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	sendChunk := func(kind, text string) {
		raw, _ := json.Marshal(ContentBlock{Type: "text", Text: text})
		s.handleUpdate(SessionUpdate{SessionUpdate: kind, Content: raw})
	}

	sendChunk("agent_thought_chunk", "Thinking 1")
	sendChunk("agent_message_chunk", "Reply 1")
	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 1000, Size: 100000})
	sendChunk("agent_thought_chunk", "Thinking 2")
	sendChunk("agent_message_chunk", "Reply 2")
	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 2000, Size: 100000})

	mu.Lock()
	defer mu.Unlock()
	var stops []string
	for _, ev := range events {
		if ev.Kind == provider.EventContentBlockStop {
			var m struct {
				BlockType string `json:"blockType"`
			}
			_ = json.Unmarshal(ev.Meta, &m)
			stops = append(stops, m.BlockType)
		}
	}
	want := []string{"thinking", "text", "thinking", "text"}
	if strings.Join(stops, ",") != strings.Join(want, ",") {
		t.Fatalf("EventContentBlockStop sequence = %v, want %v", stops, want)
	}
}

func TestACPChildToolCallRoutingAndDrop(t *testing.T) {
	t.Parallel()
	knownChild := "8d1d87ec-d2f0-472e-8626-2c83eefc2bc1"
	unknownChild := "989ea20e-190d-4886-b619-52dcb3fcd838"

	flavor := &testChildAndCompactionFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		launchByCID:   map[string]string{knownChild: "call_launch_1"},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(flavor, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	// Open parent assistant text block; child tool call must NOT split it.
	rawText, _ := json.Marshal(ContentBlock{Type: "text", Text: "Parent streaming..."})
	s.handleUpdate(SessionUpdate{SessionUpdate: "agent_message_chunk", Content: rawText})

	// Known child tool call must route under ParentToolUseID="call_launch_1".
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    knownChild + ":call_bash_1",
		Name:          "run_command",
		Kind:          "execute",
		Status:        "in_progress",
	})
	// Unknown foreign child tool call must be DROPPED (never leak to main timeline).
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    unknownChild + ":call_bash_2",
		Name:          "run_command",
		Kind:          "execute",
		Status:        "in_progress",
	})

	mu.Lock()
	defer mu.Unlock()
	var sawNested, sawLeaked, sawBlockStop bool
	for _, ev := range events {
		if ev.Kind == provider.EventContentBlockStop {
			sawBlockStop = true
		}
		if ev.Kind == provider.EventToolStart {
			if ev.ItemID == knownChild+":call_bash_1" {
				if ev.ParentToolUseID != "call_launch_1" {
					t.Fatalf("known child ParentToolUseID = %q, want call_launch_1", ev.ParentToolUseID)
				}
				sawNested = true
			}
			if ev.ItemID == unknownChild+":call_bash_2" {
				sawLeaked = true
			}
		}
	}
	if !sawNested {
		t.Fatal("expected known child tool call to be routed under call_launch_1")
	}
	if sawLeaked {
		t.Fatal("unknown foreign child tool call leaked to timeline")
	}
	if sawBlockStop {
		t.Fatal("child tool call must not close parent's active assistant text block")
	}
}

func TestACPCompactionEmitsBoundaryBeforeTokenUsageOnContextDrop(t *testing.T) {
	t.Parallel()
	flavor := &testChildAndCompactionFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		compactions: map[int]*CompactionEvent{
			6286: {ItemID: "agy-compact-6286"},
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(flavor, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 500000, Size: 1048576})
	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 49000, Size: 1048576})
	// Second usage_update at same checkpoint index must not double-emit.
	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 45000, Size: 1048576})

	mu.Lock()
	defer mu.Unlock()
	var boundaries []provider.ProviderEvent
	boundaryPos, postUsagePos := -1, -1
	for i, ev := range events {
		if ev.Kind == provider.EventCompactBoundary {
			boundaries = append(boundaries, ev)
			boundaryPos = i
		}
		if ev.Kind == provider.EventTokenUsage && boundaryPos >= 0 && postUsagePos < 0 {
			postUsagePos = i
		}
	}
	if len(boundaries) != 1 {
		t.Fatalf("EventCompactBoundary count = %d, want 1", len(boundaries))
	}
	if boundaries[0].ItemID != "agy-compact-6286" {
		t.Fatalf("boundary ItemID = %q, want agy-compact-6286", boundaries[0].ItemID)
	}
	if postUsagePos <= boundaryPos {
		t.Fatalf("expected EventCompactBoundary (%d) before post-compaction EventTokenUsage (%d)", boundaryPos, postUsagePos)
	}
}

func TestACPSteerReturnsErrNoActiveTurnWhenIdle(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(nil, &events, &mu)
	err := s.Steer(context.Background(), "follow up", provider.SendOptions{})
	if !errors.Is(err, ErrNoActiveTurn) {
		t.Fatalf("Steer when idle err = %v, want ErrNoActiveTurn", err)
	}
}

func TestACPFinishPromptNeverConfirmsCancelledOrClosing(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(nil, &events, &mu)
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
	s := newUnitSession(nil, &events, &mu)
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
	s := newUnitSession(nil, &events, &mu)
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

func TestACPAutoAcceptEditsPolicy(t *testing.T) {
	t.Parallel()
	f := DefaultFlavor{Kind: provider.Agy}
	_, policy := f.MapRuntimeMode(provider.RuntimeAutoAcceptEdits, provider.ModeChat, []SessionMode{{ID: "default"}})
	if policy != PolicyAutoAcceptEdits {
		t.Fatalf("policy = %v, want PolicyAutoAcceptEdits", policy)
	}
	opts := []PermissionOption{
		{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
		{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
	}
	editCls := f.ClassifyPermission("t1", "turn-1", "req-1", RequestPermissionParams{
		ToolCall: ToolCallUpdate{ToolCallID: "c1", Name: "edit_file", Kind: "edit"},
		Options:  opts,
	}, policy)
	if editCls.Action != PermissionAutoAllow || editCls.OptionID != "allow" {
		t.Fatalf("edit classification = %+v, want auto-allow", editCls)
	}
	execCls := f.ClassifyPermission("t1", "turn-1", "req-2", RequestPermissionParams{
		ToolCall: ToolCallUpdate{ToolCallID: "c2", Name: "run_command", Kind: "execute"},
		Options:  opts,
	}, policy)
	if execCls.Action != PermissionAskUser {
		t.Fatalf("execute classification = %+v, want PermissionAskUser", execCls)
	}
}

func TestACPReplayLeavesZeroTimestamps(t *testing.T) {
	t.Parallel()
	rawText, _ := json.Marshal(ContentBlock{Type: "text", Text: "hello"})
	events := ReplayUpdatesToEvents([]SessionUpdate{
		{SessionUpdate: "user_message_chunk", Content: rawText},
		{SessionUpdate: "agent_message_chunk", Content: rawText},
	}, nil)
	if len(events) == 0 {
		t.Fatal("expected replayed events")
	}
	for i, ev := range events {
		if !ev.Timestamp.IsZero() {
			t.Fatalf("event[%d] (%s) stamped non-zero timestamp %v; replay must leave timestamps zero for sessionimport", i, ev.Kind, ev.Timestamp)
		}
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
	s := newUnitSession(nil, &events, &mu)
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
	_ = time.Now()
}

type slowAfterPromptFlavor struct {
	DefaultFlavor
	delay    time.Duration
	override *PromptOutcomeOverride
}

func (f *slowAfterPromptFlavor) AfterPrompt(_ context.Context, _, _ string, _ any) *PromptOutcomeOverride {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return f.override
}

func TestACPInterruptWaitsForAfterPromptAndTurnComplete(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	fl := &slowAfterPromptFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		delay:         60 * time.Millisecond,
	}
	s := newUnitSession(fl, &events, &mu)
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
	s := newUnitSession(nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	c0 := &pendingPromptConfirm{uuid: "u0", content: "first"}
	c0.confirmed.Store(true)
	c1 := &pendingPromptConfirm{uuid: "u1", content: "second"}
	s.wireInFlightPrompts = 2
	s.inFlightConfirms = []*pendingPromptConfirm{c0, c1}

	settle0 := s.makeWirePromptSettler(c0)
	// Buffer a chunk for Prompt #1 within the 35ms coalesce window.
	s.bufferChunk(provider.EventTextDelta, "tail of prompt 1")
	// Prompt #1 resolves on wire -> must flush & close block BEFORE arming c1.
	settle0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
	// First chunk of Prompt #2 confirms c1 and buffers Prompt #2 text.
	s.confirmArmedPrompt()
	s.bufferChunk(provider.EventTextDelta, "reply to prompt 2")
	s.closeActiveContentBlock()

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
	s := newUnitSession(nil, &events, &mu)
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
	s := newUnitSession(nil, &events, &mu)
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
	s := newUnitSession(fl, &events, &mu)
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

func TestACPChildInteractionQuestionNotAutoApprovedAndCarriesParentID(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(nil, &events, &mu)
	s.sessionID = "4d5f2b49-97b2-49e7-a214-7aff00575443"
	s.permissionPolicy = PolicyAutoAllowNonQuestion
	childUUID := "8d1d87ec-d2f0-472e-8626-2c83eefc2bc1"
	s.registerChildLaunch(childUUID, "launch-sub-1")

	req := RequestPermissionParams{
		SessionID: s.sessionID,
		ToolCall: ToolCallUpdate{
			ToolCallID: childUUID + ":interaction_42",
			Title:      "Choose an approach",
		},
		Options: []PermissionOption{
			{OptionID: "opt_a", Name: "Option A", Kind: "allow_once"},
			{OptionID: "opt_b", Name: "Option B", Kind: "allow_once"},
		},
	}
	s.handlePermissionRequest(json.RawMessage(`99`), req)

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventUserInputRequest {
			if ev.ParentToolUseID != "launch-sub-1" {
				t.Fatalf("ParentToolUseID = %q, want launch-sub-1", ev.ParentToolUseID)
			}
			return
		}
	}
	t.Fatalf("expected EventUserInputRequest (not auto-approved) for child interaction_*, got %+v", events)
}

type compactionStubFlavor struct {
	DefaultFlavor
	checkpointIdx int
}

func (f *compactionStubFlavor) DetectCompaction(_ context.Context, _ string, afterIdx int) (int, *CompactionEvent) {
	if f.checkpointIdx > afterIdx {
		return f.checkpointIdx, &CompactionEvent{ItemID: "agy-compact-stub"}
	}
	return afterIdx, nil
}

func TestACPCompactionEmitsBeforePostCompactionTextOnColdResume(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	fl := &compactionStubFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		checkpointIdx: 12,
	}
	s := newUnitSession(fl, &events, &mu)
	s.sessionID = "sess-cold"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.lastUsedTokens = 0 // cold resume
	s.compactionCheckPending = true

	s.handleUpdate(SessionUpdate{
		SessionUpdate: "agent_message_chunk",
		Content:       json.RawMessage(`{"type":"text","text":"After compaction"}`),
	})
	s.closeActiveContentBlock()

	mu.Lock()
	defer mu.Unlock()
	idxCompact, idxText := -1, -1
	for i, ev := range events {
		if ev.Kind == provider.EventCompactBoundary && idxCompact < 0 {
			idxCompact = i
		}
		if ev.Kind == provider.EventTextDelta && ev.Content == "After compaction" && idxText < 0 {
			idxText = i
		}
	}
	if idxCompact < 0 || idxText < 0 || idxCompact > idxText {
		t.Fatalf("expected EventCompactBoundary before post-compaction text; compact=%d text=%d events=%+v", idxCompact, idxText, events)
	}
}

func TestACPReplayEmitsContentBlockStop(t *testing.T) {
	t.Parallel()
	updates := []SessionUpdate{
		{SessionUpdate: "agent_thought_chunk", Content: json.RawMessage(`{"type":"text","text":"think"}`)},
		{SessionUpdate: "agent_message_chunk", Content: json.RawMessage(`{"type":"text","text":"answer"}`)},
		{SessionUpdate: "usage_update", Used: 100, Size: 1000},
	}
	events := ReplayUpdatesToEvents(updates, DefaultFlavor{Kind: provider.Agy})
	var stops int
	for _, ev := range events {
		if ev.Kind == provider.EventContentBlockStop {
			stops++
		}
	}
	if stops != 2 {
		t.Fatalf("expected 2 EventContentBlockStop events in replay (thinking + text), got %d: %+v", stops, events)
	}
}

type bgCommandStubFlavor struct {
	DefaultFlavor
	resolved map[string]string
}

func (f *bgCommandStubFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	if u.Name == "invoke_subagent" {
		return NormalizedToolStart{ToolName: "Agent", ItemType: "Agent", SubagentLaunch: true, SubagentType: "research"}
	}
	return NormalizedToolStart{ToolName: "Bash", ItemType: "command_execution"}
}

func (f *bgCommandStubFlavor) NormalizeToolComplete(u *ToolCallUpdate, started NormalizedToolStart) NormalizedToolComplete {
	if u.Status == "in_progress" {
		return NormalizedToolComplete{
			ToolName:         "Bash",
			ItemType:         "command_execution",
			IsBackground:     true,
			BackgroundTaskID: "sess/task-bg-1",
			OutputFile:       "/tmp/task-bg-1.log",
			CommandOut:       "Tool is running as a background task",
		}
	}
	zero := 0
	return NormalizedToolComplete{
		ToolName:   "Bash",
		ItemType:   "command_execution",
		ItemStatus: "completed",
		ExitCode:   &zero,
		CommandOut: "all tests passed",
	}
}

func (f *bgCommandStubFlavor) CanTrackSubagent(sessionID string) bool { return sessionID != "" }

func (f *bgCommandStubFlavor) ResolveSubagentLaunch(_ context.Context, sessionID, childID string) (string, bool) {
	if id, ok := f.resolved[sessionID+":"+childID]; ok {
		return id, true
	}
	return "", false
}

func TestACPBackgroundCommandEmitsTerminalSiblingInsteadOfInPlaceComplete(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(&bgCommandStubFlavor{DefaultFlavor: DefaultFlavor{Kind: provider.Agy}}, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	s.handleToolCallStart(&ToolCallUpdate{ToolCallID: "cmd-bg-1", Name: "run_command", Kind: "execute", Status: "in_progress"}, "")
	s.handleToolCallInProgress(&ToolCallUpdate{ToolCallID: "cmd-bg-1", Name: "run_command", Kind: "execute", Status: "in_progress"}, "")
	s.handleToolCallComplete(&ToolCallUpdate{ToolCallID: "cmd-bg-1", Name: "run_command", Kind: "execute", Status: "completed"}, "")

	mu.Lock()
	defer mu.Unlock()
	var sawTerm bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolComplete {
			t.Fatalf("backgrounded command must emit EventBackgroundTaskTerminal, not in-place EventToolComplete: %+v", events)
		}
		if ev.Kind == provider.EventCommandOutput {
			t.Fatalf("backgrounded command with output_file must not pollute launch row with handoff EventCommandOutput: %+v", events)
		}
		if ev.Kind == provider.EventBackgroundTaskTerminal {
			sawTerm = true
			if ev.ItemID != "cmd-bg-1" || ev.Content != "all tests passed" {
				t.Fatalf("unexpected EventBackgroundTaskTerminal: %+v", ev)
			}
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["source"] != "agy_command_complete" || m["task_id"] != "sess/task-bg-1" || m["status"] != "completed" {
				t.Fatalf("unexpected terminal meta: %v", m)
			}
		}
	}
	if !sawTerm {
		t.Fatalf("expected EventBackgroundTaskTerminal for backgrounded command, got %+v", events)
	}
}

func TestACPNestedSubagentRoutesGrandchildToChildLaunch(t *testing.T) {
	t.Parallel()
	parentID := "4d5f2b49-97b2-49e7-a214-7aff00575443"
	childA := "11111111-1111-1111-1111-111111111111"
	childB := "22222222-2222-2222-2222-222222222222"

	fl := &bgCommandStubFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		resolved: map[string]string{
			parentID + ":" + childA: "launch-A",
			childA + ":" + childB:   "call-launch-B",
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(fl, &events, &mu)
	s.sessionID = parentID
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	// childA launches childB via invoke_subagent; trackedSubagents records it under childA.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    childA + ":call-launch-B",
		Name:          "invoke_subagent",
		Status:        "in_progress",
	})
	// Grandchild childB runs a tool call -> must resolve parentToolUseID = childA:call-launch-B.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    childB + ":call-read-1",
		Name:          "read_file",
		Status:        "in_progress",
	})

	mu.Lock()
	defer mu.Unlock()
	var sawGrandchild bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == childB+":call-read-1" {
			if ev.ParentToolUseID != childA+":call-launch-B" {
				t.Fatalf("grandchild ParentToolUseID = %q, want %q", ev.ParentToolUseID, childA+":call-launch-B")
			}
			sawGrandchild = true
		}
	}
	if !sawGrandchild {
		t.Fatalf("expected grandchild tool_call routed to childA:call-launch-B, got %+v", events)
	}
}

type lookupBgFlavor struct {
	DefaultFlavor
	mu                sync.Mutex
	byID              map[string]BackgroundCommandInfo
	liveCalls         int
	includeComplCalls int
}

func (f *lookupBgFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	return NormalizedToolStart{
		ToolName: "Bash",
		ItemType: "command_execution",
		Input:    u.EffectiveInput(),
	}
}

func (f *lookupBgFlavor) NormalizeToolComplete(u *ToolCallUpdate, started NormalizedToolStart) NormalizedToolComplete {
	zero := 0
	return NormalizedToolComplete{
		ToolName:   "Bash",
		ItemType:   "command_execution",
		ItemStatus: "completed",
		ExitCode:   &zero,
		CommandOut: "output for " + u.ToolCallID,
	}
}

func (f *lookupBgFlavor) CanLookupBackgroundCommands(sessionID string) bool { return sessionID != "" }

func (f *lookupBgFlavor) LookupBackgroundCommands(_ context.Context, _ string, toolCallIDs []string, includeCompleted bool, _ int) map[string]BackgroundCommandInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if includeCompleted {
		f.includeComplCalls++
	} else {
		f.liveCalls++
	}
	out := make(map[string]BackgroundCommandInfo)
	for _, id := range toolCallIDs {
		if info, ok := f.byID[id]; ok {
			out[id] = info
		}
	}
	return out
}

func TestACPConcurrentRunCommandsPromoteOnlyTimedOutCommand(t *testing.T) {
	t.Parallel()
	fl := &lookupBgFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		byID:          map[string]BackgroundCommandInfo{},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(fl, &events, &mu)
	s.sessionID = "sess-concurrent"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.pendingBgCommands = make(map[string]pendingBackgroundCommand)
	s.bgCmdWakeCh = make(chan struct{}, 1)
	defer func() {
		s.closing.Store(true)
		s.sessionCancel()
		s.bgCmdWG.Wait()
	}()

	// Launch two concurrent commands: cmd-fast finishes inline, cmd-slow backgrounds after 50ms.
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-fast",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":5000}`),
	}, "")
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-slow",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":50}`),
	}, "")

	// cmd-fast finishes synchronously before timeout -> must stay inline (EventToolComplete).
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "cmd-fast",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "completed",
	}, "")

	// Simulate agy backgrounding cmd-slow (populating task_details on disk, zero in_progress wire output).
	fl.mu.Lock()
	fl.byID["cmd-slow"] = BackgroundCommandInfo{
		TaskID:     "sess-concurrent/task-42",
		OutputFile: "/tmp/task-42.log",
	}
	fl.mu.Unlock()

	// Wait for the per-command watcher to promote cmd-slow after its 50ms timeout + 100ms grace.
	deadline := time.Now().Add(2 * time.Second)
	promoted := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventToolStart && ev.ItemID == "cmd-slow" {
				var m map[string]any
				_ = json.Unmarshal(ev.Meta, &m)
				if m["meta_update_only"] == true && m["is_background"] == true && m["task_id"] == "sess-concurrent/task-42" && m["output_file"] == "/tmp/task-42.log" {
					promoted = true
					break
				}
			}
		}
		mu.Unlock()
		if promoted {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !promoted {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("cmd-slow was not promoted to background via LookupBackgroundCommands; events=%+v", events)
	}

	// Now cmd-slow completes -> must emit EventBackgroundTaskTerminal, NOT EventToolComplete.
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "cmd-slow",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "completed",
	}, "")

	mu.Lock()
	defer mu.Unlock()
	var sawFastComplete, sawSlowTerminal bool
	for _, ev := range events {
		if ev.ItemID == "cmd-fast" {
			if ev.Kind == provider.EventBackgroundTaskTerminal {
				t.Fatalf("inline cmd-fast must not emit EventBackgroundTaskTerminal: %+v", events)
			}
			if ev.Kind == provider.EventToolComplete {
				sawFastComplete = true
			}
		}
		if ev.ItemID == "cmd-slow" {
			if ev.Kind == provider.EventToolComplete {
				t.Fatalf("backgrounded cmd-slow must emit EventBackgroundTaskTerminal, not EventToolComplete: %+v", events)
			}
			if ev.Kind == provider.EventBackgroundTaskTerminal {
				sawSlowTerminal = true
			}
		}
	}
	if !sawFastComplete || !sawSlowTerminal {
		t.Fatalf("expected fast EventToolComplete (%v) and slow EventBackgroundTaskTerminal (%v); events=%+v", sawFastComplete, sawSlowTerminal, events)
	}
}

func TestACPBgCmdWatcherSkipsPendingApprovalAndCatchesNearTimeoutCompletion(t *testing.T) {
	t.Parallel()
	fl := &lookupBgFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		byID: map[string]BackgroundCommandInfo{
			"cmd-gated": {TaskID: "sess-gate/task-1", OutputFile: "/tmp/task-1.log"},
			"cmd-near":  {TaskID: "sess-gate/task-2", OutputFile: "/tmp/task-2.log"},
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(fl, &events, &mu)
	s.sessionID = "sess-gate"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.pendingBgCommands = make(map[string]pendingBackgroundCommand)
	s.bgCmdWakeCh = make(chan struct{}, 1)
	defer func() {
		s.closing.Store(true)
		s.sessionCancel()
		s.bgCmdWG.Wait()
	}()

	// Block cmd-gated on a pending approval before starting it so the watcher
	// must skip lookups even after its short timeout expires.
	s.mu.Lock()
	s.pendingPerms["perm-1"] = pendingPermission{toolCallID: "cmd-gated"}
	s.mu.Unlock()

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-gated",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":20}`),
	}, "")

	// Wait longer than 20ms + 100ms grace; while approval is pending, zero live lookups may run.
	time.Sleep(200 * time.Millisecond)
	fl.mu.Lock()
	callsWhilePending := fl.liveCalls
	fl.mu.Unlock()
	if callsWhilePending != 0 {
		t.Fatalf("expected 0 live lookups while approval is pending, got %d", callsWhilePending)
	}

	// Clearing the approval and resetting the command lets the watcher promote cmd-gated.
	s.mu.Lock()
	delete(s.pendingPerms, "perm-1")
	s.resetBgCommandAfterApprovalLocked("cmd-gated")
	s.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	promoted := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventToolStart && ev.ItemID == "cmd-gated" {
				var m map[string]any
				_ = json.Unmarshal(ev.Meta, &m)
				if m["meta_update_only"] == true && m["is_background"] == true {
					promoted = true
					break
				}
			}
		}
		mu.Unlock()
		if promoted {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !promoted {
		t.Fatalf("cmd-gated was not promoted after approval resolved")
	}

	// Verify completion-boundary check catches a command that finished near its
	// timeout (before liveCheckDelay fires) without needing prose heuristics.
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "cmd-near",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"timeout":5000}`),
	}, "")
	// Simulate elapsed = 4800ms (past completionCheckAfter = 4750ms, before nextCheckAt = 5100ms).
	s.mu.Lock()
	p := s.pendingBgCommands["cmd-near"]
	p.completionCheckAfter = time.Now().Add(-50 * time.Millisecond)
	p.nextCheckAt = time.Now().Add(10 * time.Second)
	s.pendingBgCommands["cmd-near"] = p
	s.mu.Unlock()

	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "cmd-near",
		Name:       "run_command",
		Kind:       "execute",
		Status:     "completed",
	}, "")

	fl.mu.Lock()
	complCalls := fl.includeComplCalls
	fl.mu.Unlock()
	if complCalls != 1 {
		t.Fatalf("expected 1 completion-boundary lookup for cmd-near, got %d", complCalls)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawNearTerminal bool
	for _, ev := range events {
		if ev.ItemID == "cmd-near" {
			if ev.Kind == provider.EventToolComplete {
				t.Fatalf("cmd-near must emit EventBackgroundTaskTerminal, not EventToolComplete")
			}
			if ev.Kind == provider.EventBackgroundTaskTerminal {
				sawNearTerminal = true
			}
		}
	}
	if !sawNearTerminal {
		t.Fatalf("expected EventBackgroundTaskTerminal for cmd-near, events=%+v", events)
	}
}

type todoTestFlavor struct {
	DefaultFlavor
}

func (todoTestFlavor) ExtractTodoUpdate(u *ToolCallUpdate) ([]PlanEntry, bool) {
	if u == nil {
		return nil, false
	}
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = strings.TrimSpace(u.Title)
	}
	if name != "update_steps" {
		return nil, false
	}
	raw := u.EffectiveInput()
	if len(raw) == 0 {
		return nil, true
	}
	var in struct {
		Steps []struct {
			Title  string `json:"title"`
			Status string `json:"status"`
		} `json:"steps"`
	}
	if json.Unmarshal(raw, &in) != nil {
		return nil, true
	}
	out := make([]PlanEntry, 0, len(in.Steps))
	for _, s := range in.Steps {
		out = append(out, PlanEntry{Content: s.Title, Status: s.Status})
	}
	return out, true
}

func TestACPTodoToolSuppressedAndRoutedToEventTodoUpdate(t *testing.T) {
	t.Parallel()
	fl := todoTestFlavor{DefaultFlavor: DefaultFlavor{Kind: provider.Agy}}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(fl, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	// 1. Live parent update_steps with immediate input -> EventTodoUpdate only, zero tool rows.
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "todo-1",
		Name:       "update_steps",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"steps":[{"title":"Step A","status":"done"},{"title":"Step B","status":"in_progress"},{"title":"Step C","status":"pending"}]}`),
	}, "")
	s.handleToolCallInProgress(&ToolCallUpdate{
		ToolCallID: "todo-1",
		Name:       "update_steps",
		Status:     "in_progress",
	}, "")
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "todo-1",
		Name:       "update_steps",
		Status:     "completed",
	}, "")

	// 2. Deferred input arriving only on completion -> still emits EventTodoUpdate, zero tool rows.
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "todo-2",
		Name:       "update_steps",
		Status:     "in_progress",
	}, "")
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "todo-2",
		Name:       "update_steps",
		Status:     "completed",
		RawInput:   json.RawMessage(`{"steps":[{"title":"Deferred","status":"skipped"}]}`),
	}, "")

	// 3. Child/subagent update_steps -> suppressed cleanly without overwriting parent live_todo.
	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "child:todo-3",
		Name:       "update_steps",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"steps":[{"title":"Child private step","status":"in_progress"}]}`),
	}, "launch-1")
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "child:todo-3",
		Name:       "update_steps",
		Status:     "completed",
	}, "launch-1")

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("expected exactly 2 EventTodoUpdate events (and 0 tool rows), got %d: %+v", len(events), events)
	}
	for i, ev := range events {
		if ev.Kind != provider.EventTodoUpdate {
			t.Fatalf("event[%d].Kind = %q, want EventTodoUpdate", i, ev.Kind)
		}
	}
	var m0 struct {
		Kind string `json:"kind"`
		Plan []struct {
			Step   string `json:"step"`
			Status string `json:"status"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(events[0].Meta, &m0); err != nil {
		t.Fatalf("unmarshal todo meta: %v", err)
	}
	if m0.Kind != "todo_update" || len(m0.Plan) != 3 ||
		m0.Plan[0].Status != "completed" || m0.Plan[1].Status != "inProgress" || m0.Plan[2].Status != "pending" {
		t.Fatalf("unexpected todo plan[0]: %+v", m0)
	}
	var m1 struct {
		Plan []struct {
			Step   string `json:"step"`
			Status string `json:"status"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(events[1].Meta, &m1); err != nil {
		t.Fatalf("unmarshal deferred todo meta: %v", err)
	}
	if len(m1.Plan) != 1 || m1.Plan[0].Step != "Deferred" || m1.Plan[0].Status != "completed" {
		t.Fatalf("unexpected deferred todo plan: %+v", m1)
	}

	// 4. ReplayUpdatesToEvents must also suppress update_steps tool rows and emit EventTodoUpdate.
	replayed := ReplayUpdatesToEvents([]SessionUpdate{
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "replay-todo-1",
			Title:         "update_steps",
			Status:        "completed",
			RawInput:      json.RawMessage(`{"steps":[{"title":"Replayed","status":"in_progress"}]}`),
		},
	}, fl)
	var sawReplayTodo bool
	for _, ev := range replayed {
		if ev.Kind == provider.EventToolStart || ev.Kind == provider.EventToolComplete {
			t.Fatalf("replayed update_steps must not emit tool row: %+v", ev)
		}
		if ev.Kind == provider.EventTodoUpdate {
			sawReplayTodo = true
		}
	}
	if !sawReplayTodo {
		t.Fatalf("expected EventTodoUpdate in replayed events, got %+v", replayed)
	}
}

type genericAsyncBgFlavor struct {
	DefaultFlavor
	mu        sync.Mutex
	byID      map[string]BackgroundCommandInfo
	liveCalls int
	compCalls int
}

func (f *genericAsyncBgFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	return NormalizedToolStart{
		ToolName: u.Name,
		ItemType: "tool_call",
		Input:    u.EffectiveInput(),
	}
}

func (f *genericAsyncBgFlavor) NormalizeToolComplete(u *ToolCallUpdate, started NormalizedToolStart) NormalizedToolComplete {
	return NormalizedToolComplete{
		ToolName:   started.ToolName,
		ItemType:   started.ItemType,
		ItemStatus: "completed",
		Content:    "completed " + u.ToolCallID,
	}
}

func (f *genericAsyncBgFlavor) CanLookupBackgroundCommands(sessionID string) bool {
	return sessionID != ""
}

func (f *genericAsyncBgFlavor) LookupBackgroundCommands(_ context.Context, _ string, toolCallIDs []string, includeCompleted bool, _ int) map[string]BackgroundCommandInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if includeCompleted {
		f.compCalls++
	} else {
		f.liveCalls++
	}
	out := make(map[string]BackgroundCommandInfo)
	for _, id := range toolCallIDs {
		if info, ok := f.byID[id]; ok {
			out[id] = info
		}
	}
	return out
}

func TestACPNonCommandAsyncToolsPromoteToBackgroundAndCloseSpontaneousWake(t *testing.T) {
	t.Parallel()

	t.Run("schedule promotes on usage_update and closes spontaneous wake without hanging", func(t *testing.T) {
		t.Parallel()
		fl := &genericAsyncBgFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			byID: map[string]BackgroundCommandInfo{
				"sched-1": {
					TaskID:     "sess-sched/task-1040",
					OutputFile: "/tmp/task-1040.log",
				},
			},
		}
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(fl, &events, &mu)
		s.sessionID = "sess-sched"
		s.pendingBgCommands = make(map[string]pendingBackgroundCommand)
		s.bgCmdWakeCh = make(chan struct{}, 1)
		defer func() {
			s.closing.Store(true)
			s.sessionCancel()
			s.bgCmdWG.Wait()
		}()

		// Fast synchronous read_file finishes well under 250ms -> zero DB lookups, inline completion.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "read-fast",
			Name:          "read_file",
			Kind:          "read",
			Status:        "in_progress",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "read-fast",
			Status:        "completed",
		})

		fl.mu.Lock()
		readsBeforeSched := fl.liveCalls + fl.compCalls
		fl.mu.Unlock()
		if readsBeforeSched != 0 {
			t.Fatalf("fast synchronous read_file should not trigger DB lookups, got %d", readsBeforeSched)
		}

		// Spontaneous wake invokes schedule (non-command_execution tool), streams final
		// text, and immediately emits usage_update before the 500ms watcher tick.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "sched-1",
			Name:          "schedule",
			Kind:          "other",
			Status:        "in_progress",
			RawInput:      json.RawMessage(`{"DurationSeconds":120,"Prompt":"Check CI"}`),
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"Checking back in 2 minutes."}`),
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "usage_update",
			Used:          540800,
			Size:          1000000,
		})

		mu.Lock()
		var sawPromote, sawTurnComplete bool
		for _, ev := range events {
			if ev.Kind == provider.EventToolStart && ev.ItemID == "sched-1" {
				var m map[string]any
				_ = json.Unmarshal(ev.Meta, &m)
				if m["meta_update_only"] == true && m["is_background"] == true && m["task_id"] == "sess-sched/task-1040" {
					sawPromote = true
				}
			}
			if ev.Kind == provider.EventTurnComplete {
				sawTurnComplete = true
			}
		}
		mu.Unlock()
		if !sawPromote {
			t.Fatalf("schedule tool was not promoted to background on usage_update; events=%+v", events)
		}
		if !sawTurnComplete {
			t.Fatalf("spontaneous wake turn hung open after schedule promoted to background; events=%+v", events)
		}

		// Later, when the timer fires and agy completes schedule, it must emit
		// EventBackgroundTaskTerminal sibling instead of mutating the launch row.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "sched-1",
			Status:        "completed",
		})

		mu.Lock()
		defer mu.Unlock()
		var sawFastComplete, sawSchedTerminal bool
		for _, ev := range events {
			if ev.ItemID == "read-fast" {
				if ev.Kind == provider.EventBackgroundTaskTerminal {
					t.Fatalf("fast read_file must not emit EventBackgroundTaskTerminal")
				}
				if ev.Kind == provider.EventToolComplete {
					sawFastComplete = true
				}
			}
			if ev.ItemID == "sched-1" {
				if ev.Kind == provider.EventToolComplete {
					t.Fatalf("backgrounded schedule must emit EventBackgroundTaskTerminal, not EventToolComplete")
				}
				if ev.Kind == provider.EventBackgroundTaskTerminal {
					sawSchedTerminal = true
				}
			}
		}
		if !sawFastComplete || !sawSchedTerminal {
			t.Fatalf("expected read-fast EventToolComplete (%v) and sched-1 EventBackgroundTaskTerminal (%v)", sawFastComplete, sawSchedTerminal)
		}
	})

	t.Run("future unknown async tool promotes on watcher tick and closes held spontaneous wake", func(t *testing.T) {
		t.Parallel()
		fl := &genericAsyncBgFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			byID:          map[string]BackgroundCommandInfo{},
		}
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(fl, &events, &mu)
		s.sessionID = "sess-future-async"
		s.pendingBgCommands = make(map[string]pendingBackgroundCommand)
		s.bgCmdWakeCh = make(chan struct{}, 1)
		defer func() {
			s.closing.Store(true)
			s.sessionCancel()
			s.bgCmdWG.Wait()
		}()

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "async-future-1",
			Name:          "custom_future_async_tool",
			Kind:          "other",
			Status:        "in_progress",
		})
		// usage_update arrives before agy commits task_details -> must NOT close turn yet.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "usage_update",
			Used:          1000,
			Size:          100000,
		})
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventTurnComplete {
				mu.Unlock()
				t.Fatalf("spontaneous wake closed prematurely while foreground tool was still unpromoted")
			}
		}
		mu.Unlock()

		// Now agy commits task_details; watcher promotes custom_future_async_tool and closes the wake turn.
		fl.mu.Lock()
		fl.byID["async-future-1"] = BackgroundCommandInfo{
			TaskID:     "sess-future-async/task-99",
			OutputFile: "/tmp/task-99.log",
		}
		fl.mu.Unlock()

		deadline := time.Now().Add(2 * time.Second)
		var sawPromote, sawTurnComplete bool
		for time.Now().Before(deadline) {
			mu.Lock()
			for _, ev := range events {
				if ev.Kind == provider.EventToolStart && ev.ItemID == "async-future-1" {
					var m map[string]any
					_ = json.Unmarshal(ev.Meta, &m)
					if m["meta_update_only"] == true && m["is_background"] == true {
						sawPromote = true
					}
				}
				if ev.Kind == provider.EventTurnComplete {
					sawTurnComplete = true
				}
			}
			mu.Unlock()
			if sawPromote && sawTurnComplete {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !sawPromote || !sawTurnComplete {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("expected watcher promotion (%v) and spontaneous turn close (%v); events=%+v", sawPromote, sawTurnComplete, events)
		}
	})

	t.Run("mixed foreground completion after usage_update prevents premature spontaneous close", func(t *testing.T) {
		t.Parallel()
		fl := &genericAsyncBgFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			byID:          map[string]BackgroundCommandInfo{},
		}
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(fl, &events, &mu)
		s.sessionID = "sess-mixed-wake"
		s.pendingBgCommands = make(map[string]pendingBackgroundCommand)
		s.bgCmdWakeCh = make(chan struct{}, 1)
		defer func() {
			s.closing.Store(true)
			s.sessionCancel()
			s.bgCmdWG.Wait()
		}()

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "fg-read",
			Name:          "read_file",
			Kind:          "read",
			Status:        "in_progress",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "bg-sched",
			Name:          "schedule",
			Kind:          "other",
			Status:        "in_progress",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "usage_update",
			Used:          2000,
			Size:          100000,
		})
		// fg-read completes -> model still needs to respond to fg-read's result!
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "fg-read",
			Status:        "completed",
		})
		// bg-sched promotes -> must NOT close the turn because fg-read completed after usage_update.
		s.promoteBackgroundCommand("bg-sched", "", s.activeTurnID, BackgroundCommandInfo{
			TaskID:     "sess-mixed-wake/task-2",
			OutputFile: "/tmp/task-2.log",
		})

		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Kind == provider.EventTurnComplete {
				t.Fatalf("spontaneous wake closed prematurely after foreground tool completed; events=%+v", events)
			}
		}
	})
}

func TestACPPreWriteCancelledSessionNewDoesNotLeakPendingSessionOpen(t *testing.T) {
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

	conn := &Conn{
		proc:               proc,
		pending:            make(map[int64]chan json.RawMessage),
		pendingSessionOpen: make(map[int64]*pendingOpenEntry),
		pendingOnResponse:  make(map[int64]func([]byte)),
		sessions:           make(map[string]*Session),
		replays:            make(map[string]*replayCapture),
		requestTimeout:     time.Second,
		done:               make(chan struct{}),
	}

	canceledCtx, cancelReq := context.WithCancel(context.Background())
	cancelReq()

	if _, err := conn.NewRawSession(canceledCtx, SessionNewParams{CWD: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewRawSession(canceled) err = %v, want context.Canceled", err)
	}

	conn.pendingMu.Lock()
	leakedOpen := len(conn.pendingSessionOpen)
	leakedPending := len(conn.pending)
	conn.pendingMu.Unlock()
	if leakedOpen != 0 || leakedPending != 0 {
		t.Fatalf("pre-write cancelled session/new leaked map entries: pendingSessionOpen=%d pending=%d", leakedOpen, leakedPending)
	}
}

func TestACPMarkClosingCancelsSessionCtxToUnblockQuestionActionMu(t *testing.T) {
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(&DefaultFlavor{Kind: provider.Agy}, &events, &mu)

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

// TestACPPreCanceledSendAndInterruptDoNotBlockOnQuestionActionMu verifies that
// Send and Interrupt check ctx.Err() BEFORE acquiring questionActionMu so a
// pre-cancelled context from StopSession never deadlocks against a
// RespondToUserInput holding questionActionMu.
func TestACPPreCanceledSendAndInterruptDoNotBlockOnQuestionActionMu(t *testing.T) {
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(&DefaultFlavor{Kind: provider.Agy}, &events, &mu)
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

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(cancelMarker); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("Close() skipped session/cancel after MarkClosing() caused local inFlightPrompts to drop to 0")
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

	conn := &Conn{
		proc:               proc,
		pending:            make(map[int64]chan json.RawMessage),
		pendingSessionOpen: make(map[int64]*pendingOpenEntry),
		pendingOnResponse:  make(map[int64]func([]byte)),
		sessions:           make(map[string]*Session),
		replays:            make(map[string]*replayCapture),
		requestTimeout:     time.Second,
		done:               make(chan struct{}),
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(&DefaultFlavor{Kind: provider.Agy}, &events, &mu)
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

	intCtx, cancelInt := context.WithCancel(ctx)
	intDone := make(chan error, 1)
	go func() {
		intDone <- s.Interrupt(intCtx)
	}()
	time.Sleep(40 * time.Millisecond)
	cancelInt()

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
			s := newUnitSession(&DefaultFlavor{Kind: provider.Agy}, &events, &mu)
			// No read loop runs, so the connection never reads as closed.
			s.conn = &Conn{
				proc:               proc,
				pending:            make(map[int64]chan json.RawMessage),
				pendingSessionOpen: make(map[int64]*pendingOpenEntry),
				pendingOnResponse:  make(map[int64]func([]byte)),
				sessions:           make(map[string]*Session),
				replays:            make(map[string]*replayCapture),
				requestTimeout:     time.Second,
				done:               make(chan struct{}),
			}
			s.sessionID = "sess-gone-process"
			s.closeTimeout = 100 * time.Millisecond
			condemn(t, ctx, proc)
			if err := s.Close(); err != nil {
				t.Fatalf("Close() = %v; want nil", err)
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

type fakeResumeHandle struct {
	info        SubagentResumeInfo
	claimResult bool
	watchedCh   chan SubagentLaunchContext
	released    atomic.Int32
}

func (h *fakeResumeHandle) Info() SubagentResumeInfo { return h.info }

func (h *fakeResumeHandle) Claim(string) bool { return h.claimResult }

func (h *fakeResumeHandle) Watch(_ context.Context, launch SubagentLaunchContext) {
	if h.watchedCh != nil {
		h.watchedCh <- launch
	}
}

func (h *fakeResumeHandle) Release() { h.released.Add(1) }

type resumeSubagentFlavor struct {
	DefaultFlavor
	claimResult  bool
	watchedCh    chan SubagentLaunchContext
	wakeUsage    *provider.TokenUsage
	wakeModels   []provider.ModelTokenUsage
	prepareInfo  SubagentResumeInfo
	prepareFound bool
	lastHandle   *fakeResumeHandle
	nudgedCh     chan string
}

func (f *resumeSubagentFlavor) CanTrackSubagent(sessionID string) bool { return sessionID != "" }

func (f *resumeSubagentFlavor) NormalizeToolStart(u *ToolCallUpdate) NormalizedToolStart {
	norm := f.DefaultFlavor.NormalizeToolStart(u)
	if u.Name == "send_message" {
		norm.ToolName = "SendMessage"
		norm.ItemType = "SendMessage"
	}
	return norm
}

func (f *resumeSubagentFlavor) EnrichToolStart(_ context.Context, _, _ string, u *ToolCallUpdate, norm *NormalizedToolStart) {
	if u.Name == "send_message" && f.prepareInfo.Description != "" {
		if norm.ExtraMeta == nil {
			norm.ExtraMeta = map[string]any{}
		}
		norm.ExtraMeta["recipient_description"] = f.prepareInfo.Description
	}
}

func (f *resumeSubagentFlavor) PrepareSubagentResume(_ context.Context, _ string, u *ToolCallUpdate) SubagentResumeHandle {
	if u.Name == "send_message" && f.prepareFound {
		h := &fakeResumeHandle{
			info:        f.prepareInfo,
			claimResult: f.claimResult,
			watchedCh:   f.watchedCh,
		}
		f.lastHandle = h
		return h
	}
	return nil
}

func (f *resumeSubagentFlavor) NudgeSubagentWatchers(sessionID string) {
	if f.nudgedCh != nil {
		select {
		case f.nudgedCh <- sessionID:
		default:
		}
	}
}

func (f *resumeSubagentFlavor) WatchSubagent(_ context.Context, launch SubagentLaunchContext) {
	if f.watchedCh != nil {
		f.watchedCh <- launch
	}
}

func (f *resumeSubagentFlavor) CollectSpontaneousWakeUsage(_ context.Context, _, _ string) (*provider.TokenUsage, []provider.ModelTokenUsage) {
	u, m := f.wakeUsage, f.wakeModels
	f.wakeUsage = nil
	f.wakeModels = nil
	return u, m
}

func TestACPSendMessageResumesIdleSubagentAsCarrierAndCollectsWakeUsage(t *testing.T) {
	t.Parallel()
	watched := make(chan SubagentLaunchContext, 1)
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		claimResult:   true,
		watchedCh:     watched,
		prepareFound:  true,
		prepareInfo: SubagentResumeInfo{
			ChildID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			TranscriptRootID: "call_launch_1",
			SubagentType:     "self",
			Description:      "Track 2 Implementer",
			Model:            "gemini-4-neon",
			Effort:           "high",
			Prompt:           "Apply final fix.",
		},
		wakeUsage: &provider.TokenUsage{InputTokens: 2000, CacheReadInputTokens: 50000, OutputTokens: 300},
		wakeModels: []provider.ModelTokenUsage{{
			Model:      "gemini-4-neon",
			TokenUsage: provider.TokenUsage{InputTokens: 2000, CacheReadInputTokens: 50000, OutputTokens: 300},
		}},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(fl, &events, &mu)
	s.sessionID = "sess-parent"
	s.model = "gemini-4-neon"
	s.turnOpen = true
	s.spontaneousTurnOpen = true
	s.activeTurnID = "acp-wake-1"
	defer func() {
		s.closing.Store(true)
		s.sessionCancel()
		s.subagentWG.Wait()
	}()

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"Recipient":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","Message":"Apply final fix."}`),
	}, "")
	// Even if activeTurnID advances before completion, carrier/prompt/watcher
	// must bind to the turn that started the send_message call.
	s.mu.Lock()
	s.activeTurnID = "acp-wake-later"
	s.mu.Unlock()

	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "call_send_2",
		Name:       "send_message",
		Status:     "completed",
	}, "")

	select {
	case launch := <-watched:
		if launch.ToolCallID != "call_send_2" || launch.TranscriptRootID != "call_launch_1" || launch.TurnID != "acp-wake-1" {
			t.Fatalf("WatchSubagent launch = %+v", launch)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WatchSubagent not spawned for send_message resume carrier")
	}

	// Trailing usage_update closes the spontaneous wake and attaches wake usage.
	s.handleUsageUpdate(120000, 1000000)

	mu.Lock()
	defer mu.Unlock()
	var sawCarrierMeta, sawResumePrompt, sawBgComplete, sawWakeTurnUsage bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == "call_send_2" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["meta_update_only"] == true && m["transcript_root_id"] == "call_launch_1" && m["task_id"] == "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d" && ev.TurnID == "acp-wake-1" {
				sawCarrierMeta = true
			}
		} else if ev.Kind == provider.EventUserText && ev.ParentToolUseID == "call_send_2" && ev.ItemID == provider.SubagentOpeningPromptItemID("call_send_2") && ev.ContentPresent && ev.Content == "Apply final fix." && ev.TurnID == "acp-wake-1" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m[provider.MetaSubagentResumePromptKey] == true && m[provider.MetaTranscriptRootIDKey] == "call_launch_1" {
				sawResumePrompt = true
			}
		} else if ev.Kind == provider.EventToolComplete && ev.ItemID == "call_send_2" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["is_background"] == true && m["task_id"] == "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d" {
				sawBgComplete = true
			}
		} else if ev.Kind == provider.EventTurnComplete {
			if wire, ok := ev.TurnComplete.(*provider.WireTurnCompleteMeta); ok && wire.Usage != nil {
				if wire.Usage.InputTokens == 2000 && len(wire.ModelUsage) == 1 && wire.ModelUsage[0].Model == "gemini-4-neon" {
					sawWakeTurnUsage = true
				}
			}
		}
	}
	if !sawCarrierMeta || !sawResumePrompt || !sawBgComplete {
		t.Fatalf("missing carrier events: meta=%v prompt=%v bgComplete=%v", sawCarrierMeta, sawResumePrompt, sawBgComplete)
	}
	if !sawWakeTurnUsage {
		t.Fatal("spontaneous wake EventTurnComplete did not attach CollectSpontaneousWakeUsage")
	}
}

func TestACPSendMessageToRunningSubagentStaysOrdinaryRow(t *testing.T) {
	t.Parallel()
	watched := make(chan SubagentLaunchContext, 1)
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		claimResult:   false, // already active
		watchedCh:     watched,
		prepareFound:  true,
		prepareInfo: SubagentResumeInfo{
			ChildID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			TranscriptRootID: "call_launch_1",
			Description:      "Track 2 Implementer",
			Prompt:           "Also check X.",
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(fl, &events, &mu)
	s.sessionID = "sess-parent"
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "call_send_live",
		Name:       "send_message",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"Recipient":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","Message":"Also check X."}`),
	}, "")
	s.handleToolCallComplete(&ToolCallUpdate{
		ToolCallID: "call_send_live",
		Name:       "send_message",
		Status:     "completed",
	}, "")

	select {
	case l := <-watched:
		t.Fatalf("WatchSubagent unexpectedly spawned for already-running subagent: %+v", l)
	default:
	}
	if fl.lastHandle == nil || fl.lastHandle.released.Load() != 1 {
		t.Fatalf("unclaimed resume handle released = %v, want 1", fl.lastHandle)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawRecipientDesc bool
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart && ev.ItemID == "call_send_live" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["recipient_description"] == "Track 2 Implementer" {
				sawRecipientDesc = true
			}
		}
		if ev.Kind == provider.EventToolComplete && ev.ItemID == "call_send_live" {
			var m map[string]any
			_ = json.Unmarshal(ev.Meta, &m)
			if m["is_background"] == true {
				t.Fatal("mid-flight SendMessage to running subagent must not become a background carrier")
			}
		}
	}
	if !sawRecipientDesc {
		t.Fatal("ordinary SendMessage missing recipient_description from EnrichToolStart")
	}
}

func TestACPFinishPromptScrubsAndReleasesOrphanedResumeHandles(t *testing.T) {
	t.Parallel()
	fl := &resumeSubagentFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		claimResult:   true,
		prepareFound:  true,
		prepareInfo: SubagentResumeInfo{
			ChildID:          "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d",
			TranscriptRootID: "call_launch_1",
			Description:      "Track 2 Implementer",
			Prompt:           "Never completed.",
		},
	}
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(fl, &events, &mu)
	s.sessionID = "sess-parent"
	s.turnOpen = true
	s.inFlightPrompts = 1
	s.activeFinishers = 1
	s.activeTurnID = "turn-1"

	s.handleToolCallStart(&ToolCallUpdate{
		ToolCallID: "call_send_orphan",
		Name:       "send_message",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"Recipient":"b3e34c87-e1cf-4024-a90a-ea95dc3ee16d","Message":"Never completed."}`),
	}, "")
	if fl.lastHandle == nil {
		t.Fatal("expected PrepareSubagentResume to create a handle")
	}

	// End the prompt without a terminal tool_call_update for call_send_orphan.
	s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, nil, nil)

	if fl.lastHandle.released.Load() != 1 {
		t.Fatalf("orphaned handle Release() calls = %d, want 1", fl.lastHandle.released.Load())
	}
	s.mu.Lock()
	remaining := len(s.trackedSubagentResumes)
	s.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("trackedSubagentResumes = %d after finishPrompt, want 0", remaining)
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
