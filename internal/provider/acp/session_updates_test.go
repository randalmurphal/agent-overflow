package acp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"agent-overflow/internal/provider"
)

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
	s := newUnitSession(t, flavor, &events, &mu)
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
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-cold"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.lastUsedTokens = 0 // cold resume
	s.compactionCheckPending = true

	s.handleUpdate(SessionUpdate{
		SessionUpdate: "agent_message_chunk",
		Content:       json.RawMessage(`{"type":"text","text":"After compaction"}`),
	})
	s.chunks.CloseBlock()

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
	s := newUnitSession(t, fl, &events, &mu)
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
