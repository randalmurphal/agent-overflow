package sessionimport

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

func TestAgyEventsToIRChainedFingerprintDetectsDivergenceOnTurnComplete(t *testing.T) {
	t.Parallel()
	convA := []provider.ProviderEvent{
		{Kind: provider.EventTurnStart},
		{Kind: provider.EventUserText, Role: "user", Content: "question alpha"},
		{Kind: provider.EventTextDelta, Role: "assistant", Content: "answer alpha"},
		{Kind: provider.EventTurnComplete},
	}
	convB := []provider.ProviderEvent{
		{Kind: provider.EventTurnStart},
		{Kind: provider.EventUserText, Role: "user", Content: "question beta"},
		{Kind: provider.EventTextDelta, Role: "assistant", Content: "answer beta"},
		{Kind: provider.EventTurnComplete},
	}
	irA := agyEventsToIR("sess-1", convA, 1700000000000)
	irB := agyEventsToIR("sess-1", convB, 1700000000000)
	lastA := irA[len(irA)-1].SourceUUID
	lastB := irB[len(irB)-1].SourceUUID
	if lastA == lastB {
		t.Fatalf("divergent conversations produced identical trailing turn_complete cursor %q", lastA)
	}
}

func TestAgyTailPreservesLegacyCursorsPastManageToolsAndRejectsDivergence(t *testing.T) {
	t.Parallel()
	flavor := agy.NewFlavor("")
	// Exact pre-PR NormalizeToolStart meta for manage_subagents("list") and
	// manage_task("status", "task-1"). Any change to those normalized bytes
	// breaks refresh cursors on already-imported sessions.
	legacyPrefix := []provider.ProviderEvent{
		{Kind: provider.EventTurnStart},
		{
			Kind:     provider.EventToolStart,
			ItemID:   "call-sub-1",
			ItemType: "manage_subagents",
			Meta:     json.RawMessage(`{"input":{"action":"list","description":"list"},"toolName":"manage_subagents"}`),
		},
		{
			Kind:           provider.EventToolComplete,
			ItemID:         "call-sub-1",
			ItemType:       "manage_subagents",
			Content:        "[]",
			ContentPresent: true,
			Meta:           json.RawMessage(`{"is_error":false,"item_status":"completed","toolName":"manage_subagents"}`),
		},
		{
			Kind:     provider.EventToolStart,
			ItemID:   "call-task-1",
			ItemType: "manage_task",
			Meta:     json.RawMessage(`{"input":{"action":"status","description":"status task-1","task_id":"task-1"},"toolName":"manage_task"}`),
		},
		{
			Kind:           provider.EventToolComplete,
			ItemID:         "call-task-1",
			ItemType:       "manage_task",
			Content:        "running",
			ContentPresent: true,
			Meta:           json.RawMessage(`{"is_error":false,"item_status":"completed","toolName":"manage_task"}`),
		},
		{Kind: provider.EventTurnComplete},
	}
	legacyIR := agyEventsToIR("sess-legacy", legacyPrefix, 1700000000000)
	legacyCursor := legacyIR[len(legacyIR)-1].SourceUUID

	// Replay the same session plus one new follow-up turn through current
	// agy.Flavor.NormalizeToolStart + acp.ReplayUpdatesToEvents.
	updates := []acp.SessionUpdate{
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "call-sub-1",
			Name:          "manage_subagents",
			Status:        "in_progress",
			RawInput:      json.RawMessage(`{"Action":"list"}`),
		},
		{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "call-sub-1",
			Name:          "manage_subagents",
			Status:        "completed",
			RawOutput:     json.RawMessage(`"[]"`),
		},
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "call-task-1",
			Name:          "manage_task",
			Status:        "in_progress",
			RawInput:      json.RawMessage(`{"Action":"status","TaskId":"task-1"}`),
		},
		{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "call-task-1",
			Name:          "manage_task",
			Status:        "completed",
			RawOutput:     json.RawMessage(`"running"`),
		},
		{
			SessionUpdate: "user_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"new follow-up"}`),
		},
	}
	replayed := acp.ReplayUpdatesToEvents(updates, flavor)

	res, err := agyTail(context.Background(), Deps{
		AgyReplaySession: func(context.Context, string, string) ([]provider.ProviderEvent, error) {
			return replayed, nil
		},
	}, store.ThreadImportState{
		SourceSessionID: "sess-legacy",
		SourcePath:      "acp:sess-legacy",
		LastSourceUUID:  legacyCursor,
		ImportedAt:      1700000000000,
	}, "/tmp")
	if err != nil {
		t.Fatalf("agyTail diverged on legacy cursor past manage_subagents/manage_task: %v", err)
	}
	if len(res.events) == 0 {
		t.Fatal("agyTail returned no new tail events after legacy cursor")
	}

	// Genuine divergence (mutated earlier tool call) must still be rejected.
	mutated := append([]acp.SessionUpdate(nil), updates...)
	mutated[0].RawInput = json.RawMessage(`{"Action":"kill_all"}`)
	mutatedReplayed := acp.ReplayUpdatesToEvents(mutated, flavor)
	_, err = agyTail(context.Background(), Deps{
		AgyReplaySession: func(context.Context, string, string) ([]provider.ProviderEvent, error) {
			return mutatedReplayed, nil
		},
	}, store.ThreadImportState{
		SourceSessionID: "sess-legacy",
		SourcePath:      "acp:sess-legacy",
		LastSourceUUID:  legacyCursor,
		ImportedAt:      1700000000000,
	}, "/tmp")
	if err == nil {
		t.Fatal("agyTail failed to reject genuine history divergence")
	}
	if !errors.Is(err, errSourceDiverged) {
		t.Fatalf("expected errSourceDiverged, got %T: %v", err, err)
	}
}

func TestImportAgyStampsSendMessageRecipientDescriptionWithoutClaudeAck(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	proj := store.Project{ID: "proj-agy", Name: "p", Path: "/tmp"}
	if _, err := st.CreateProject(proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	childID := "b3e34c87-e1cf-4024-a90a-ea95dc3ee16d"
	events := []provider.ProviderEvent{
		{Kind: provider.EventTurnStart},
		{
			Kind:     provider.EventToolStart,
			ItemID:   "launch-1",
			ItemType: "Agent",
			Meta: json.RawMessage(`{
				"toolName": "Agent",
				"subagent_launch": true,
				"task_id": "` + childID + `",
				"input": {"description": "Track 2 Implementer", "subagent_type": "self", "prompt": "Implement fix"}
			}`),
		},
		{
			Kind:     provider.EventToolComplete,
			ItemID:   "launch-1",
			ItemType: "Agent",
			Meta:     json.RawMessage(`{"toolName": "Agent", "item_status": "completed"}`),
		},
		{
			Kind:     provider.EventToolStart,
			ItemID:   "send-1",
			ItemType: "SendMessage",
			Meta:     json.RawMessage(`{"toolName": "SendMessage", "input": {"to": "` + childID + `", "message": "status?"}}`),
		},
		{
			Kind:           provider.EventToolComplete,
			ItemID:         "send-1",
			ItemType:       "SendMessage",
			Content:        "Message queued.",
			ContentPresent: true,
			Meta:           json.RawMessage(`{"toolName": "SendMessage", "is_error": false, "item_status": "completed"}`),
		},
		{Kind: provider.EventTurnComplete},
	}

	outcome, err := importAgy(context.Background(), Deps{
		Store: st,
		AgyReplaySession: func(context.Context, string, string) ([]provider.ProviderEvent, error) {
			return events, nil
		},
	}, Row{
		Provider:       "agy",
		SessionID:      "sess-send-import",
		ProjectPath:    "/tmp",
		Title:          "Agy import",
		LastActivityAt: 1700000000000,
	}, proj)
	if err != nil {
		t.Fatalf("importAgy: %v", err)
	}
	if len(outcome.Threads) != 1 {
		t.Fatalf("imported threads = %d, want 1", len(outcome.Threads))
	}
	row, found, err := st.GetThreadItem(outcome.Threads[0].ID, "send-1")
	if err != nil || !found {
		t.Fatalf("send-1 lookup: found=%v err=%v", found, err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(row.Meta), &m); err != nil {
		t.Fatalf("unmarshal send-1 meta: %v", err)
	}
	if m[triage.MetaRecipientDescriptionKey] != "Track 2 Implementer" {
		t.Fatalf("imported agy SendMessage recipient_description = %v, want 'Track 2 Implementer'", m[triage.MetaRecipientDescriptionKey])
	}
}
