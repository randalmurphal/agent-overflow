package store

import (
	"fmt"
	"testing"
)

// Each sweep settles what its provider left running, by the provider of
// the session that ran the launch: after a switch from Claude to Codex the
// Claude sweep takes the closed session's launch and the Codex retirement
// takes the live session's, and neither takes the other's.
func TestBackgroundSweepsSettleByTheSessionThatRanTheLaunch(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 2)
	launch := func(id string, turn int) {
		t.Helper()
		if err := insertCarded(s, Item{ID: id, ThreadID: "T", TurnIndex: turn, ItemIndex: 5, Kind: "tool_call", Role: "assistant",
			Status: "running", ToolName: "Bash", IsBackground: true, Summary: id, Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	launch("claude-launch", 1)
	mustStartNextSession(t, s, "T", codexSession, "T-boundary-2")
	writeBoundary(t, s, "T", 2)
	appendTurns(t, s, "T", 3, 4)
	launch("codex-launch", 3)

	claude, err := s.ListRecoverableClaudeBackgroundLaunches()
	if err != nil {
		t.Fatal(err)
	}
	if ids := collectIDs(claude); fmt.Sprint(ids) != "[claude-launch]" {
		t.Errorf("Claude sweep = %v, want the closed Claude session's launch", ids)
	}
	retired, err := s.RecoverCodexBackgroundRuntime(func(summary string) string { return summary }, 2)
	if err != nil {
		t.Fatal(err)
	}
	if ids := collectIDs(retired); fmt.Sprint(ids) != "[codex-launch]" {
		t.Errorf("Codex retirement = %v, want the live Codex session's launch", ids)
	}
}
