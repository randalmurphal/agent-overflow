package store

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// codexSession is the settings of a next session on Codex, each unlike a
// new thread's default, so a setting the boundary does not write shows.
var codexSession = ThreadModelSettings{Provider: "codex", Model: "gpt-test", ReasoningEffort: "medium", FastMode: true, ContextWindow: 400_000,
	AutoCompactStandardPercent: 40, AutoCompactExtendedPercent: 60, RuntimeMode: "auto-accept-edits"}

// mustStartNextSession closes threadID's live session at its next turn.
func mustStartNextSession(t *testing.T, s *Store, threadID string, next ThreadModelSettings, boundary string) LiveSession {
	t.Helper()
	live, err := s.LiveSession(threadID)
	if err != nil {
		t.Fatal(err)
	}
	started, err := s.StartNextSession(live, next, boundary)
	if err != nil {
		t.Fatalf("start the next session of %s: %v", threadID, err)
	}
	return started
}

// appendTurns adds a user and an assistant row to each turn in [from, to).
func appendTurns(t *testing.T, s *Store, threadID string, from, to int) {
	t.Helper()
	for turn := from; turn < to; turn++ {
		for i, kind := range []string{"user_text", "assistant_text"} {
			if err := insertCarded(s, Item{ID: fmt.Sprintf("%s-%d-%d", threadID, turn, i), ThreadID: threadID, TurnIndex: turn, ItemIndex: i,
				Kind: kind, Role: "user", Status: "completed", Summary: kind, Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// twoClosedSessions builds a thread whose turns 0-2 ran on Claude, 3-4 on
// Codex and 5 on Claude again, which is its live session. Each boundary is
// the first row of the next session's first turn, and each closed session
// ended at its own time.
func twoClosedSessions(t *testing.T, s *Store, threadID string) {
	t.Helper()
	mustCreateThread(t, s, threadID)
	appendTurns(t, s, threadID, 0, 3)
	if err := s.SetThreadForkResume(threadID, "claude-ref", "", ""); err != nil {
		t.Fatal(err)
	}
	mustStartNextSession(t, s, threadID, codexSession, threadID+"-3-0")
	appendTurns(t, s, threadID, 3, 5)
	if _, err := s.UpdateSessionRef(threadID, "codex-ref"); err != nil {
		t.Fatal(err)
	}
	mustStartNextSession(t, s, threadID, ThreadModelSettings{Provider: "claude", Model: "opus-test"}, threadID+"-5-0")
	appendTurns(t, s, threadID, 5, 6)
	if _, err := s.db.Exec(`UPDATE thread_sessions SET ended_at = 1000 + 111 * seq WHERE thread_id = ?`, threadID); err != nil {
		t.Fatal(err)
	}
}

func closedSessions(t *testing.T, s *Store, threadID string) []ClosedSession {
	t.Helper()
	rows, err := s.db.Query(`SELECT `+closedSessionColumns+` FROM thread_sessions WHERE thread_id = ? ORDER BY seq`, threadID)
	if err != nil {
		t.Fatal(err)
	}
	defer closeT(t, rows, "rows")
	var out []ClosedSession
	for rows.Next() {
		c, err := scanClosedSession(rows)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Each turn belongs to the session that ran it: the last turn of a closed
// session and the first of the next sit on either side of the boundary.
func TestSessionForTurnAtTheBoundaries(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	for _, tc := range []struct {
		turn     int
		closed   int // the closed seq, or -1 for the live session
		provider string
	}{
		{0, 0, "claude"}, {2, 0, "claude"}, {3, 1, "codex"}, {4, 1, "codex"}, {5, -1, "claude"}, {9, -1, "claude"},
	} {
		got, err := s.SessionForTurn("T", tc.turn)
		if err != nil {
			t.Fatalf("turn %d: %v", tc.turn, err)
		}
		live, isLive := got.Live()
		closed, isClosed := got.Closed()
		if isLive == isClosed {
			t.Fatalf("turn %d: live %v and closed %v", tc.turn, isLive, isClosed)
		}
		if tc.closed < 0 {
			if !isLive || live.Seq() != 2 || live.FirstTurn() != 5 || live.Provider() != tc.provider {
				t.Errorf("turn %d = live %v %+v, want the live session 2 from turn 5", tc.turn, isLive, live)
			}
			continue
		}
		if !isClosed || closed.Seq != tc.closed || closed.Provider != tc.provider {
			t.Errorf("turn %d = closed %v %+v, want closed session %d on %s", tc.turn, isClosed, closed, tc.closed, tc.provider)
		}
	}
	if _, err := s.SessionForTurn("T", -1); err == nil {
		t.Error("a negative turn has a session")
	}
	if ts, err := s.SessionForTurn("missing", 0); err == nil {
		t.Errorf("a missing thread has session %+v", ts)
	}
	var zero TurnSession
	if _, ok := zero.Live(); ok {
		t.Error("the zero TurnSession is live")
	}
	if _, ok := zero.Closed(); ok {
		t.Error("the zero TurnSession is closed")
	}
}

// StartNextSession records the live session as closed and changes on the
// thread row exactly its settings and the live session's own state.
func TestStartNextSessionClosesExactlyTheLiveSession(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 3)
	if err := s.SetThreadForkResume("T", "claude-ref", "pending-ref", "pinned"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateLastTokenUsage("T", `{"input":1}`); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.LiveSession("T")
	if err != nil {
		t.Fatal(err)
	}
	if live.Seq() != 0 || live.FirstTurn() != 0 || live.SessionRef() != "claude-ref" || live.Provider() != "claude" || live.Model() != before.Model {
		t.Fatalf("live session before = %+v", live)
	}
	startedAt := time.Now().UnixMilli()
	started, err := s.StartNextSession(live, codexSession, "boundary-1")
	if err != nil {
		t.Fatal(err)
	}
	endedBy := time.Now().UnixMilli()
	if started.ThreadID() != "T" || started.Seq() != 1 || started.FirstTurn() != 3 || started.Provider() != "codex" || started.Model() != "gpt-test" || started.SessionRef() != "" {
		t.Fatalf("started session = %+v", started)
	}
	want := before
	want.Provider, want.Model, want.ReasoningEffort, want.FastMode, want.ContextWindow = "codex", "gpt-test", "medium", true, 400_000
	want.AutoCompactStandardPercent, want.AutoCompactExtendedPercent, want.RuntimeMode = 40, 60, "auto-accept-edits"
	want.SessionRef, want.PendingForkRef, want.PendingForkResumeAt, want.LastTokenUsage = "", "", "", ""
	after, err := s.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, want) {
		t.Errorf("thread after the boundary:\n got %+v\nwant %+v", after, want)
	}
	got := closedSessions(t, s, "T")
	if len(got) != 1 || got[0].EndedAt < startedAt || got[0].EndedAt > endedBy {
		t.Fatalf("closed sessions = %+v, want one that ended between %d and %d", got, startedAt, endedBy)
	}
	wantClosed := []ClosedSession{{ThreadID: "T", Seq: 0, Provider: "claude", Model: before.Model, SessionRef: "claude-ref", FirstTurn: 0, EndTurn: 3, EndedAt: got[0].EndedAt, BoundaryItemID: "boundary-1"}}
	if !reflect.DeepEqual(got, wantClosed) {
		t.Errorf("closed sessions = %+v, want %+v", got, wantClosed)
	}

	// The session read before the boundary is no longer the thread's.
	if _, err := s.StartNextSession(live, codexSession, "boundary-2"); !errors.Is(err, ErrLiveSessionChanged) {
		t.Errorf("a stale live session started another: %v", err)
	}
	// A session with no turn of its own does not close.
	if _, err := s.StartNextSession(started, codexSession, "boundary-2"); !errors.Is(err, ErrInvalidThreadSession) {
		t.Errorf("an empty session closed: %v", err)
	}
	if _, err := s.StartNextSession(LiveSession{}, codexSession, "boundary-2"); err == nil {
		t.Error("the zero live session closed")
	}
	if got := closedSessions(t, s, "T"); len(got) != 1 {
		t.Errorf("a refused boundary wrote sessions: %+v", got)
	}
}

func TestStartNextSessionWaitsForTheRunningTurn(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 1)
	if err := s.InsertTurn(Turn{ThreadID: "T", TurnID: "T:0", TurnIndex: 0, StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	live, err := s.LiveSession("T")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartNextSession(live, codexSession, "boundary"); !errors.Is(err, ErrTurnRunning) {
		t.Fatalf("a session closed while its turn ran: %v", err)
	}
	if thread, err := s.GetThread("T"); err != nil || thread.Provider != "claude" {
		t.Fatalf("the refused boundary changed the thread: %+v %v", thread, err)
	}
}

// A thread that runs no session on this computer starts none: a holder,
// a fork still being prepared, and a thread a transfer holds.
func TestStartNextSessionRefusesAThreadThatRunsNoSession(t *testing.T) {
	s := newTestStore(t)
	refused := func(threadID string) error {
		t.Helper()
		live, err := s.LiveSession(threadID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.StartNextSession(live, codexSession, "boundary")
		if got := closedSessions(t, s, threadID); len(got) != 0 {
			t.Errorf("%s closed a session: %+v", threadID, got)
		}
		return err
	}

	seedLinearSource(t, s, "held", 2)
	mustPointerFork(t, s, "held", "reader", ForkCut{})
	if err := s.DeleteThread("held"); err != nil {
		t.Fatal(err)
	}
	if err := refused("held"); !errors.Is(err, ErrThreadGone) {
		t.Errorf("a holder started a session: %v", err)
	}

	mustCreateThread(t, s, "preparing")
	appendTurns(t, s, "preparing", 0, 1)
	if _, err := s.db.Exec(`UPDATE threads SET fork_preparing = 1 WHERE id = 'preparing'`); err != nil {
		t.Fatal(err)
	}
	if err := refused("preparing"); !errors.Is(err, ErrForkPreparing) {
		t.Errorf("a fork being prepared started a session: %v", err)
	}

	mustCreateThread(t, s, "leaving")
	appendTurns(t, s, "leaving", 0, 1)
	move := transferRequest("leaving", "move", "outgoing")
	if _, err := s.CreateThreadTransfer(move); err != nil {
		t.Fatal(err)
	}
	advanceTransfer(t, s, move.ID, "prepared")
	var held *ThreadTransferError
	if err := refused("leaving"); !errors.As(err, &held) {
		t.Errorf("a thread a transfer holds started a session: %v", err)
	}
}

// A thread bound to a dedicated account keeps it across a boundary: its
// next session runs on the same provider and account, and a next session
// on another provider is refused before anything is written.
func TestStartNextSessionKeepsTheDedicatedAccount(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	ref, _, err := s.ThreadAccount("T")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindThreadAccount(ref, "account-1"); err != nil {
		t.Fatal(err)
	}
	appendTurns(t, s, "T", 0, 2)
	live, err := s.LiveSession("T")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartNextSession(live, codexSession, "boundary"); !errors.Is(err, ErrThreadAccountBound) {
		t.Fatalf("a bound thread moved to another provider: %v", err)
	}
	if got := closedSessions(t, s, "T"); len(got) != 0 {
		t.Fatalf("the refused boundary wrote sessions: %+v", got)
	}
	started, err := s.StartNextSession(live, ThreadModelSettings{Provider: "claude", Model: "opus-next"}, "boundary")
	if err != nil {
		t.Fatalf("a bound thread's next session on its provider: %v", err)
	}
	if started.Provider() != "claude" || started.Model() != "opus-next" {
		t.Errorf("started session = %+v", started)
	}
	if _, account, err := s.ThreadAccount("T"); err != nil || account != "account-1" {
		t.Errorf("account after the boundary = %q, %v; want account-1", account, err)
	}
}
