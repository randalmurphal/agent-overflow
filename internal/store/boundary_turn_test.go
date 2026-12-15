package store

import (
	"fmt"
	"strings"
	"testing"
)

// A closed session's boundary turn is never a provider turn: it takes
// system rows (the divider and the brief), and refuses a user or assistant
// row, a row moved into it, and a turns row. Other turns of the same
// thread, and a thread that never switched, take any row.
func TestBoundaryTurnIsNeverAProviderTurn(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	row := func(id string, turn int, kind, role string) Item {
		return Item{ID: id, ThreadID: "T", TurnIndex: turn, ItemIndex: 5, Kind: kind, Role: role, Status: "completed",
			Summary: id, Meta: "{}", CreatedAt: 1, UpdatedAt: 1}
	}
	if err := insertCarded(s, row("brief", 6, "notification", "system")); err != nil {
		t.Fatalf("a system row in the boundary turn: %v", err)
	}
	for _, refused := range []Item{
		row("user-at-boundary", 6, "user_text", "user"),
		row("reply-at-boundary", 3, "assistant_text", "assistant"),
		row("tool-at-boundary", 6, "tool_call", "assistant"),
	} {
		if err := insertCarded(s, refused); err == nil || !strings.Contains(err.Error(), "boundary turn") {
			t.Errorf("%s: %v", refused.ID, err)
		}
	}
	if _, err := s.db.Exec(`UPDATE items SET turn_index = 6, item_index = 9 WHERE id = 'T-5-0'`); err == nil {
		t.Error("a user row moved into the boundary turn")
	}
	if _, err := s.db.Exec(`INSERT INTO turns (turn_id, thread_id, turn_index, started_at) VALUES ('T:6', 'T', 6, 1)`); err == nil {
		t.Error("a turns row at the boundary turn")
	}
	if _, err := s.db.Exec(`INSERT INTO turns (turn_id, thread_id, turn_index, started_at) VALUES ('T:7', 'T', 7, 1)`); err != nil {
		t.Errorf("a turns row in the live session: %v", err)
	}
	if err := insertCarded(s, row("live-user", 8, "user_text", "user")); err != nil {
		t.Errorf("a user row in the live session: %v", err)
	}

	mustCreateThread(t, s, "plain")
	for turn := range 3 {
		if err := insertCarded(s, Item{ID: fmt.Sprintf("plain-%d", turn), ThreadID: "plain", TurnIndex: turn, Kind: "user_text", Role: "user",
			Status: "completed", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatalf("plain thread turn %d: %v", turn, err)
		}
	}
}

// The turn a provider event files into, and the next send's turn, are never
// a closed session's boundary turn, even before the switch has written the
// boundary row. A thread that never switched reads its last turn and the
// one after it, as before.
func TestFilingTurnsSkipTheBoundaryTurn(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 3)
	check := func(stage string, wantLast, wantLive, wantNext int) {
		t.Helper()
		last, err := s.LastTurnIndex("T")
		if err != nil {
			t.Fatal(err)
		}
		live, err := s.LiveTurnIndex("T")
		if err != nil {
			t.Fatal(err)
		}
		next, err := s.NextTurnIndex("T")
		if err != nil {
			t.Fatal(err)
		}
		if last != wantLast || live != wantLive || next != wantNext {
			t.Errorf("%s: last %d, live %d, next %d; want %d, %d, %d", stage, last, live, next, wantLast, wantLive, wantNext)
		}
	}
	check("before the switch", 2, 2, 3)
	mustStartNextSession(t, s, "T", codexSession, "T-boundary-3")
	check("switched, no boundary row yet", 2, 4, 4)
	writeBoundary(t, s, "T", 3)
	check("with the boundary row", 3, 4, 4)
	appendTurns(t, s, "T", 4, 5)
	check("after the live session's first turn", 4, 4, 5)

	mustCreateThread(t, s, "empty")
	if live, err := s.LiveTurnIndex("empty"); err != nil || live != 0 {
		t.Errorf("empty thread's live turn = %d, %v; want 0", live, err)
	}
	if next, err := s.NextTurnIndex("empty"); err != nil || next != 0 {
		t.Errorf("empty thread's next turn = %d, %v; want 0", next, err)
	}
}
