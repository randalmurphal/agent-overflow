package sessionimport

import (
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// An import adds turns past the thread's last one, so every imported usage
// row is spent in the thread's live session and names its provider, even
// when a closed session ran another provider.
func TestImportedUsageIsTheLiveSessions(t *testing.T) {
	st := newTestStore(t)
	thread := seedThread(t, st, testThreadID, "claude", t.TempDir())
	for _, item := range []store.Item{
		{ID: "first", ThreadID: thread.ID, TurnIndex: 0, Kind: "user_text", Role: "user"},
		{ID: "boundary", ThreadID: thread.ID, TurnIndex: 1, Kind: "notification", Role: "system"},
	} {
		item.Status, item.Meta, item.CreatedAt, item.UpdatedAt = "completed", "{}", 1, 1
		if item.ID == "boundary" {
			live, err := st.LiveSession(thread.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.StartNextSession(live, store.ThreadModelSettings{Provider: "codex", Model: "gpt-5-codex"}, "boundary"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.AppendItem(item); err != nil {
			t.Fatal(err)
		}
	}
	live, err := st.LiveSession(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	var events []provider.ProviderEvent
	for i, turnID := range []string{"turn_a", "turn_b"} {
		events = append(events,
			provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: testThreadID, TurnID: turnID, Timestamp: at(int64(10 * i))},
			provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: testThreadID, TurnID: turnID, Timestamp: at(int64(10*i + 1)),
				TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn", ModelUsage: []provider.ModelTokenUsage{{
					Model: "gpt-5-codex", TokenUsage: provider.TokenUsage{OutputTokens: 1},
				}}}})
	}
	batch, _, err := NewWriter(st, thread).Build(importEvents(events))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Usage) != 2 {
		t.Fatalf("usage rows = %+v, want one in each of two turns", batch.Usage)
	}
	for _, row := range batch.Usage {
		if row.Session != live.UsageSession() || row.Provider != "codex" {
			t.Errorf("usage row of %s = session %+v of %q, want the live session %+v of Codex", row.TurnID, row.Session, row.Provider, live.UsageSession())
		}
	}
}
