package triage

import (
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// switchSessions closes threadID's live session after its last turn, the
// way a switch does, and returns the new live session.
func switchSessions(t *testing.T, st *store.Store, threadID, nextProvider string) store.LiveSession {
	t.Helper()
	live, err := st.LiveSession(threadID)
	if err != nil {
		t.Fatal(err)
	}
	next, err := st.StartNextSession(live, store.ThreadModelSettings{Provider: nextProvider, Model: "m"}, threadID+"-boundary")
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func appendRow(t *testing.T, st *store.Store, item store.Item) {
	t.Helper()
	item.CreatedAt, item.UpdatedAt = 1, 1
	if item.Meta == "" {
		item.Meta = "{}"
	}
	if item.Status == "" {
		item.Status = "completed"
	}
	if _, err := st.AppendItem(item); err != nil {
		t.Fatalf("append %s: %v", item.ID, err)
	}
}

// With no turn open, a provider event files into the live session: an
// error right after a switch, before the boundary row or any live turn,
// lands on the live session's first turn, not in the closed session.
func TestErrorWithNoOpenTurnFilesIntoTheLiveSession(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	appendRow(t, st, store.Item{ID: "u0", ThreadID: "t1", TurnIndex: 0, Kind: "user_text", Role: "user"})
	live := switchSessions(t, st, "t1", "codex")

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventError, ThreadID: "t1", Content: "after the switch", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("error: %v", err)
	}
	items, err := st.ListItems("t1")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == ItemKindError && item.Summary == "after the switch" {
			if item.TurnIndex != live.FirstTurn() {
				t.Fatalf("error at turn %d, want the live session's first turn %d", item.TurnIndex, live.FirstTurn())
			}
			return
		}
	}
	t.Fatal("no error row")
}

// The first turn a provider starts from outside the app after a switch
// opens on the live session's first turn: the closed session's rows do not
// push it past that turn, and no turn opens in the boundary turn.
func TestFirstExternalTurnAfterASwitchOpensTheLiveSession(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThreadWithProvider(t, st, "t1", "codex")
	appendRow(t, st, store.Item{ID: "u0", ThreadID: "t1", TurnIndex: 0, Kind: "user_text", Role: "user"})
	live := switchSessions(t, st, "t1", "codex")
	appendRow(t, st, store.Item{ID: "t1-boundary", ThreadID: "t1", TurnIndex: live.FirstTurn() - 1, Kind: "notification", Role: "system"})

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: "t1", TurnID: "codex-turn-foreign",
		Meta: json.RawMessage(`{"origin":"external-queue"}`), Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("foreign turn/started: %v", err)
	}
	if open, ok := router.openTurnIndex("t1"); !ok || open != live.FirstTurn() {
		t.Fatalf("open turn = %d (%v), want the live session's first turn %d", open, ok, live.FirstTurn())
	}
}
