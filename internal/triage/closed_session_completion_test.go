package triage

import (
	"testing"

	"agent-overflow/internal/store"
)

// A background launch a closed Claude session left running is settled by
// the boot sweep after the thread switched to Codex, and its completion
// files in that session: at its last turn before the boundary turn, not at
// the launch's own earlier turn or the live session's write head.
func TestClosedSessionsBackgroundCompletionStaysInItsSession(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	appendRow(t, st, store.Item{ID: "u0", ThreadID: "t1", TurnIndex: 0, Kind: "user_text", Role: "user"})
	appendRow(t, st, store.Item{ID: "bg-tool", ThreadID: "t1", TurnIndex: 1, Kind: "tool_call", Role: "assistant", Status: "running",
		ToolName: "Bash", IsBackground: true, Meta: `{"toolName":"Bash","task_id":"task-1"}`})
	// The closed session runs two more turns after the launch's.
	appendRow(t, st, store.Item{ID: "u2", ThreadID: "t1", TurnIndex: 2, Kind: "user_text", Role: "user"})
	appendRow(t, st, store.Item{ID: "u3", ThreadID: "t1", TurnIndex: 3, Kind: "user_text", Role: "user"})
	live := switchSessions(t, st, "t1", "codex")
	appendRow(t, st, store.Item{ID: "t1-boundary", ThreadID: "t1", TurnIndex: live.FirstTurn() - 1, Kind: "notification", Role: "system"})
	appendRow(t, st, store.Item{ID: "live-0", ThreadID: "t1", TurnIndex: live.FirstTurn(), Kind: "user_text", Role: "user"})
	appendRow(t, st, store.Item{ID: "live-1", ThreadID: "t1", TurnIndex: live.FirstTurn() + 1, Kind: "user_text", Role: "user"})

	if settled, err := router.RecoverOrphanedBackgroundTasks(); err != nil || settled != 1 {
		t.Fatalf("boot sweep settled %d, %v; want the closed session's launch", settled, err)
	}
	items, err := st.ListItems("t1")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.CompletionOf == "bg-tool" {
			if want := live.FirstTurn() - 2; want != 3 || item.TurnIndex != want {
				t.Fatalf("completion at turn %d, want %d (the closed session's last turn, after the launch's turn 1)", item.TurnIndex, want)
			}
			return
		}
	}
	t.Fatal("no completion row")
}
