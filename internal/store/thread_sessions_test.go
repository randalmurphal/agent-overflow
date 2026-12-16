package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"agent-overflow/internal/sessionswitch"
)

// codexSession is the settings of a next session on Codex, each unlike a
// new thread's default, so a setting the boundary does not write shows.
var codexSession = ThreadModelSettings{Provider: "codex", Model: "gpt-test", ReasoningEffort: "medium", FastMode: true, ContextWindow: 400_000,
	AutoCompactStandardPercent: 40, AutoCompactExtendedPercent: 60}

// writesFacts is a SessionBoundary.Facts that writes facts whatever settled.
func writesFacts(facts json.RawMessage) func([]string) (json.RawMessage, error) {
	return func([]string) (json.RawMessage, error) { return facts, nil }
}

// mustLiveSession reads the session threadID runs now.
func mustLiveSession(t testing.TB, s *Store, threadID string) LiveSession {
	t.Helper()
	live, err := s.LiveSession(threadID)
	if err != nil {
		t.Fatal(err)
	}
	return live
}

// mustStartNextSession closes threadID's live session at its next turn.
func mustStartNextSession(t *testing.T, s *Store, threadID string, next ThreadModelSettings, boundary string) LiveSession {
	t.Helper()
	live, err := s.LiveSession(threadID)
	if err != nil {
		t.Fatal(err)
	}
	started, _, _, err := s.StartNextSession(live, next, SessionBoundary{ItemID: boundary})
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

// twoClosedSessions builds a thread whose turns 0-2 ran on Claude, 4-5 on
// Codex and 7 on Claude again, which is its live session. Turns 3 and 6
// are the closed sessions' boundary turns, and each closed session ended
// at its own time.
func twoClosedSessions(t *testing.T, s *Store, threadID string) {
	t.Helper()
	mustCreateThread(t, s, threadID)
	appendTurns(t, s, threadID, 0, 3)
	if err := s.SetThreadForkResume(threadID, "claude-ref", "", ""); err != nil {
		t.Fatal(err)
	}
	mustStartNextSession(t, s, threadID, codexSession, threadID+"-boundary-3")
	appendTurns(t, s, threadID, 4, 6)
	if _, err := s.UpdateSessionRef(threadID, "codex-ref"); err != nil {
		t.Fatal(err)
	}
	mustStartNextSession(t, s, threadID, ThreadModelSettings{Provider: "claude", Model: "opus-test"}, threadID+"-boundary-6")
	appendTurns(t, s, threadID, 7, 8)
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

// Each turn belongs to the session that ran it: a closed session's
// boundary turn is its own, and the next session starts after it.
func TestSessionForTurnAtTheBoundaries(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	for _, tc := range []struct {
		turn     int
		closed   int // the closed seq, or -1 for the live session
		provider string
	}{
		{0, 0, "claude"}, {3, 0, "claude"}, {4, 1, "codex"}, {6, 1, "codex"}, {7, -1, "claude"}, {9, -1, "claude"},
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
			if !isLive || live.Seq() != 2 || live.FirstTurn() != 7 || live.Provider() != tc.provider {
				t.Errorf("turn %d = live %v %+v, want the live session 2 from turn 7", tc.turn, isLive, live)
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
	if err := s.SetThreadLiveTodo("T", ThreadLiveTodo{Steps: []ThreadLiveTodoStep{{ID: "1", Step: "open", Status: "in_progress"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutProviderThreadCost(ProviderThreadCost{ThreadID: "T", Provider: "claude", SessionRef: "claude-ref", CostUSDMicros: 5, CostSource: ProviderThreadCostSourceEstimate}); err != nil {
		t.Fatal(err)
	}
	before, err = s.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now().UnixMilli()
	facts := json.RawMessage(`{"workers":["w"]}`)
	// A switch never changes the thread's runtime mode, so a next session
	// that names one is refused.
	withMode := codexSession
	withMode.RuntimeMode = "read-only"
	if _, _, _, err := s.StartNextSession(live, withMode, SessionBoundary{ItemID: "boundary-1", Facts: writesFacts(facts)}); err == nil {
		t.Fatal("a switch that names a runtime mode started")
	}
	started, row, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary-1", Facts: writesFacts(facts)})
	if err != nil {
		t.Fatal(err)
	}
	endedBy := time.Now().UnixMilli()
	if started.ThreadID() != "T" || started.Seq() != 1 || started.FirstTurn() != 4 || started.Provider() != "codex" || started.Model() != "gpt-test" || started.SessionRef() != "" {
		t.Fatalf("started session = %+v", started)
	}
	want := before
	want.Provider, want.Model, want.ReasoningEffort, want.FastMode, want.ContextWindow = "codex", "gpt-test", "medium", true, 400_000
	want.AutoCompactStandardPercent, want.AutoCompactExtendedPercent = 40, 60
	want.SessionRef, want.PendingForkRef, want.PendingForkResumeAt, want.LastTokenUsage = "", "", "", ""
	after, err := s.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, want) {
		t.Errorf("thread after the boundary:\n got %+v\nwant %+v", after, want)
	}
	if _, found, err := s.ThreadLiveTodo("T"); err != nil || found {
		t.Errorf("the closed session's task list outlived it: found %v, %v", found, err)
	}
	got := closedSessions(t, s, "T")
	if len(got) != 1 || got[0].EndedAt < startedAt || got[0].EndedAt > endedBy {
		t.Fatalf("closed sessions = %+v, want one that ended between %d and %d", got, startedAt, endedBy)
	}
	wantClosed := []ClosedSession{{ThreadID: "T", Seq: 0, Provider: "claude", Model: before.Model, SessionRef: "claude-ref", FirstTurn: 0, EndTurn: 4, EndedAt: got[0].EndedAt, BoundaryItemID: "boundary-1"}}
	if !reflect.DeepEqual(got, wantClosed) {
		t.Errorf("closed sessions = %+v, want %+v", got, wantClosed)
	}
	// The boundary row is the boundary turn's one row, a system row that
	// names both sides and keeps the facts as written in its payload.
	if row.ID != "boundary-1" || row.TurnIndex != 3 || row.Kind != ItemKindSession || row.Role != "system" || row.Status != "completed" || row.PayloadID != "boundary-1" {
		t.Fatalf("boundary row = %+v", row)
	}
	var meta SessionBoundaryMeta
	if err := json.Unmarshal([]byte(row.Meta), &meta); err != nil {
		t.Fatal(err)
	}
	wantMeta := SessionBoundaryMeta{From: SessionSettings{Provider: "claude", Model: before.Model}, To: SessionSettings{Provider: "codex", Model: "gpt-test"}}
	if !reflect.DeepEqual(meta, wantMeta) {
		t.Errorf("boundary meta = %+v, want %+v", meta, wantMeta)
	}
	if kept, err := s.GetPayloadData("T", "boundary-1"); err != nil || string(kept) != string(facts) {
		t.Errorf("boundary facts = %q, %v; want %q", kept, err, facts)
	}
	if turn, err := s.ListTurnItems("T", 3); err != nil || len(turn) != 1 || turn[0].ID != "boundary-1" {
		t.Errorf("boundary turn rows = %+v, %v", turn, err)
	}

	// The session read before the boundary is no longer the thread's.
	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary-2"}); !errors.Is(err, ErrLiveSessionChanged) {
		t.Errorf("a stale live session started another: %v", err)
	}
	mustCreateThread(t, s, "E")
	if empty, err := s.LiveSession("E"); err != nil {
		t.Fatal(err)
	} else if _, _, _, err := s.StartNextSession(empty, codexSession, SessionBoundary{ItemID: "boundary-e"}); !errors.Is(err, ErrInvalidThreadSession) {
		t.Errorf("a thread with no turn closed a session: %v", err)
	}
	if _, _, _, err := s.StartNextSession(LiveSession{}, codexSession, SessionBoundary{ItemID: "boundary-2"}); err == nil {
		t.Error("the zero live session closed")
	}
	if got := closedSessions(t, s, "T"); len(got) != 1 {
		t.Errorf("a refused boundary wrote sessions: %+v", got)
	}
}

// A failed boundary row write leaves nothing of the switch: the closed
// session, the thread's settings and its task list are as they were.
func TestStartNextSessionCommitsWhole(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 2)
	if err := s.SetThreadLiveTodo("T", ThreadLiveTodo{Steps: []ThreadLiveTodoStep{{ID: "1", Step: "open", Status: "pending"}}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	live := mustLiveSession(t, s, "T")
	// An id a row of the thread already has fails the boundary row's insert,
	// after the closed session's.
	turn0, err := s.ListTurnItems("T", 0)
	if err != nil || len(turn0) == 0 {
		t.Fatalf("turn 0 rows = %+v, %v", turn0, err)
	}
	taken := turn0[0].ID
	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: taken}); err == nil {
		t.Fatal("a boundary row with a taken id committed")
	}
	if got := closedSessions(t, s, "T"); len(got) != 0 {
		t.Errorf("a failed switch closed sessions: %+v", got)
	}
	after, err := s.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Errorf("a failed switch changed the thread:\n got %+v\nwant %+v", after, before)
	}
	if _, found, err := s.ThreadLiveTodo("T"); err != nil || !found {
		t.Errorf("a failed switch cleared the task list: found %v, %v", found, err)
	}
}

// A live session that kept no turn of its own (it ran and a revert cut
// its turns, or the thread switched again before a send) closes like any
// other: it holds only its own boundary turn, keeps its seq and its
// figure, and the boundary row that started it, with its facts, is never
// rewritten.
func TestStartNextSessionClosesASessionWithNoTurnOfItsOwn(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 2)
	first := json.RawMessage(`{"n":1}`)
	live := mustLiveSession(t, s, "T")
	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary-1", Facts: writesFacts(first)}); err != nil {
		t.Fatal(err)
	}
	// The session started on its provider and spent, and a revert removed
	// the turn it ran.
	if _, err := s.UpdateSessionRef("T", "codex-ref"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutProviderThreadCost(ProviderThreadCost{ThreadID: "T", Provider: "codex", SessionRef: "codex-ref", CostUSDMicros: 7, CostSource: ProviderThreadCostSourceEstimate}); err != nil {
		t.Fatal(err)
	}
	empty := mustLiveSession(t, s, "T")
	second := json.RawMessage(`{"n":2}`)
	started, row, _, err := s.StartNextSession(empty, ThreadModelSettings{Provider: "agy", Model: "gemini-test"}, SessionBoundary{ItemID: "boundary-2", Facts: writesFacts(second)})
	if err != nil {
		t.Fatalf("close the session with no turn: %v", err)
	}
	if started.Seq() != empty.Seq()+1 || started.FirstTurn() != empty.FirstTurn()+1 {
		t.Fatalf("next session = seq %d from turn %d; want seq %d from turn %d", started.Seq(), started.FirstTurn(), empty.Seq()+1, empty.FirstTurn()+1)
	}
	got := closedSessions(t, s, "T")
	if len(got) != 2 || got[1].Seq != empty.Seq() || got[1].FirstTurn != 3 || got[1].EndTurn != 4 || got[1].SessionRef != "codex-ref" || got[1].BoundaryItemID != "boundary-2" {
		t.Fatalf("closed sessions = %+v, want the empty session to hold turn 3 alone", got)
	}
	var kept int64
	if err := s.reader().QueryRow(`SELECT cost_usd_micros FROM thread_sessions WHERE thread_id = 'T' AND seq = 1`).Scan(&kept); err != nil || kept != 7 {
		t.Errorf("the empty session's figure = %d, %v; want 7 kept", kept, err)
	}
	if row.ID != "boundary-2" || row.TurnIndex != 3 {
		t.Fatalf("boundary row = %+v", row)
	}
	if facts, err := s.GetPayloadData("T", "boundary-1"); err != nil || string(facts) != string(first) {
		t.Errorf("the first boundary's facts = %q, %v; want them as written, %q", facts, err, first)
	}
	if facts, err := s.GetPayloadData("T", "boundary-2"); err != nil || string(facts) != string(second) {
		t.Errorf("the second boundary's facts = %q, %v; want %q", facts, err, second)
	}
	if owner, err := s.SessionForTurn("T", 3); err != nil {
		t.Fatal(err)
	} else if closed, ok := owner.Closed(); !ok || closed.Seq != 1 {
		t.Errorf("turn 3 belongs to %+v; want closed session 1", owner)
	}
}

// A closed session holds at least its boundary turn: one that would end
// where the previous one ended is refused.
func TestAClosedSessionHoldsItsBoundaryTurn(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 2)
	mustStartNextSession(t, s, "T", codexSession, "boundary-1")
	insert := func(end int) error {
		return s.writeItems("T", nil, "test", func(tx *sql.Tx, _ *cardWrite) error {
			return insertClosedSessionTx(tx, storedSession{ThreadID: "T", Seq: 1, Provider: "codex", EndTurn: end, EndedAt: 1, BoundaryItemID: "b"}, ProviderThreadCost{})
		})
	}
	if err := insert(3); !errors.Is(err, ErrInvalidThreadSession) {
		t.Fatalf("a session ending where the previous one ended = %v, want ErrInvalidThreadSession", err)
	}
	if err := insert(4); err != nil {
		t.Fatalf("a session holding only its boundary turn = %v", err)
	}
}

// The check a switch makes before it changes anything refuses what the
// commit refuses, and writes nothing.
func TestCheckStartNextSessionRefusesWhatTheCommitRefuses(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	appendTurns(t, s, "T", 0, 1)
	live := mustLiveSession(t, s, "T")
	if err := s.CheckStartNextSession(live, codexSession, sessionswitch.Choice{}); err != nil {
		t.Fatalf("check of a thread that can switch = %v", err)
	}
	if err := s.InsertTurn(Turn{ThreadID: "T", TurnID: "T:0", TurnIndex: 0, StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckStartNextSession(live, codexSession, sessionswitch.Choice{}); !errors.Is(err, ErrTurnRunning) {
		t.Fatalf("check with a turn running = %v, want ErrTurnRunning", err)
	}
	if got := closedSessions(t, s, "T"); len(got) != 0 {
		t.Errorf("a check wrote sessions: %+v", got)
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
	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary"}); !errors.Is(err, ErrTurnRunning) {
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
		_, _, _, err = s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary"})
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
	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary"}); !errors.Is(err, ErrThreadAccountBound) {
		t.Fatalf("a bound thread moved to another provider: %v", err)
	}
	if got := closedSessions(t, s, "T"); len(got) != 0 {
		t.Fatalf("the refused boundary wrote sessions: %+v", got)
	}
	started, _, _, err := s.StartNextSession(live, ThreadModelSettings{Provider: "claude", Model: "opus-next"}, SessionBoundary{ItemID: "boundary"})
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

// A transfer carries the closed sessions as they are, and the receiver
// holds them to the same continuity as the writer.
func TestTransferCarriesClosedSessions(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	twoClosedSessions(t, source, "T")
	thread, err := source.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), "T", &snapshot); err != nil {
		t.Fatal(err)
	}
	target := thread
	target.ID = "copy"
	if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(snapshot.Bytes())); err != nil {
		t.Fatal(err)
	}
	want := closedSessions(t, source, "T")
	for i := range want {
		want[i].ThreadID = "copy"
	}
	if got := closedSessions(t, destination, "copy"); len(want) != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("copied sessions = %+v, want %+v", got, want)
	}

	// A session's first turn is the previous one's end, so the archive
	// states only the end.
	if bytes.Contains(snapshot.Bytes(), []byte(`"firstTurn"`)) {
		t.Error("the archive states a first turn")
	}

	// An archive whose sessions do not continue each other, or do not fit
	// the history it carries, is refused whole.
	for _, edit := range []struct{ name, from, to string }{
		{"a gap in the sessions", `"seq":1`, `"seq":2`},
		{"a session past the history", `"endTurn":7`, `"endTurn":9`},
		{"a session that holds no turn", `"endTurn":7`, `"endTurn":4`},
		{"a boundary outside the history", `"boundaryItemId":"T-boundary-6"`, `"boundaryItemId":"T-9-0"`},
		{"a boundary outside its boundary turn", `"boundaryItemId":"T-boundary-6"`, `"boundaryItemId":"T-5-1"`},
	} {
		if n := bytes.Count(snapshot.Bytes(), []byte(edit.from)); n != 1 {
			t.Fatalf("the archive holds %q %d times", edit.from, n)
		}
		target.ID = "broken"
		broken := bytes.Replace(snapshot.Bytes(), []byte(edit.from), []byte(edit.to), 1)
		if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(broken)); !errors.Is(err, ErrInvalidThreadSession) {
			t.Errorf("imported %s: %v", edit.name, err)
		}
		if n := countRows(t, destination, `SELECT count(*) FROM threads WHERE id = 'broken'`); n != 0 {
			t.Errorf("the refused import of %s left its thread", edit.name)
		}
	}
}

// A closed session that kept no turn of its own travels like any other.
func TestTransferCarriesASessionWithNoTurnOfItsOwn(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	twoClosedSessions(t, source, "T")
	mustStartNextSession(t, source, "T", codexSession, "T-boundary-9")
	mustStartNextSession(t, source, "T", ThreadModelSettings{Provider: "claude", Model: "opus-test"}, "T-boundary-10")
	thread, err := source.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), "T", &snapshot); err != nil {
		t.Fatal(err)
	}
	thread.ID = "copy"
	if err := destination.ImportThreadHistory(context.Background(), thread, &snapshot); err != nil {
		t.Fatalf("import a session with no turn of its own: %v", err)
	}
	got := closedSessions(t, destination, "copy")
	if len(got) != 4 || got[3].FirstTurn != 9 || got[3].EndTurn != 10 {
		t.Fatalf("copied sessions = %+v, want the last to hold turn 9 alone", got)
	}
}

// A transfer refuses a closed session whose boundary turn is not what a
// switch leaves: one holding a user or an assistant row, one a provider
// ran, and a boundary row without its facts, with a payload of another
// kind, or of another kind itself. Each case breaks only its own rule. The source store's
// boundary-turn triggers would refuse the first three, so they stand for
// an archive written elsewhere.
func TestTransferRefusesAMalformedBoundaryTurn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		breakIt func(t *testing.T, s *Store)
	}{
		{"a boundary that is a user message", func(t *testing.T, s *Store) {
			mustExec(t, s.db, `DROP TRIGGER trg_items_boundary_turn_update`)
			mustExec(t, s.db, `UPDATE items SET kind = 'user_text', role = 'user' WHERE id = 'T-boundary-6'`)
		}},
		{"an assistant row in the boundary turn", func(t *testing.T, s *Store) {
			mustExec(t, s.db, `DROP TRIGGER trg_items_boundary_turn_insert`)
			mustExec(t, s.db, `INSERT INTO items (id, thread_id, turn_index, item_index, kind, role, status, summary, meta, created_at, updated_at)
				VALUES ('reply-at-boundary', 'T', 6, 5, 'assistant_text', 'assistant', 'completed', '', '{}', 1, 1)`)
		}},
		{"a boundary turn a provider ran", func(t *testing.T, s *Store) {
			mustExec(t, s.db, `DROP TRIGGER trg_turns_boundary_turn_insert`)
			mustExec(t, s.db, `INSERT INTO turns (turn_id, thread_id, turn_index, started_at, completed_at) VALUES ('T:6', 'T', 6, 1, 2)`)
		}},
		{"a boundary row without its facts", func(t *testing.T, s *Store) {
			mustExec(t, s.db, `UPDATE items SET payload_id = NULL WHERE id = 'T-boundary-6'`)
		}},
		{"a boundary row whose payload is not facts", func(t *testing.T, s *Store) {
			mustExec(t, s.db, `UPDATE payloads SET kind = 'text' WHERE id = 'T-boundary-6'`)
		}},
		{"a boundary labeled as a notification", func(t *testing.T, s *Store) {
			mustExec(t, s.db, `UPDATE items SET kind = 'notification' WHERE id = 'T-boundary-6'`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, destination := newTestStore(t), newTestStore(t)
			twoClosedSessions(t, source, "T")
			tc.breakIt(t, source)
			thread, err := source.GetThread("T")
			if err != nil {
				t.Fatal(err)
			}
			var snapshot bytes.Buffer
			if err := source.ExportThreadHistory(context.Background(), "T", &snapshot); err != nil {
				t.Fatal(err)
			}
			thread.ID = "copy"
			if err := destination.ImportThreadHistory(context.Background(), thread, &snapshot); !errors.Is(err, ErrInvalidThreadSession) {
				t.Fatalf("imported %s: %v", tc.name, err)
			}
			if n := countRows(t, destination, `SELECT count(*) FROM threads WHERE id = 'copy'`); n != 0 {
				t.Errorf("the refused import of %s left its thread", tc.name)
			}
		})
	}
}

// A thread's delete removes its sessions; a delete that keeps the thread
// as a holder for its forks clears them, and the fork keeps its copies.
func TestDeletedThreadLeavesNoSessions(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "alone")
	if err := s.DeleteThread("alone"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM thread_sessions WHERE thread_id = 'alone'`); n != 0 {
		t.Errorf("the deleted thread left %d sessions", n)
	}

	twoClosedSessions(t, s, "S")
	mustPointerFork(t, s, "S", "F", ForkCut{})
	if err := s.DeleteThread("S"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM threads WHERE id = 'S'`); n != 1 {
		t.Fatal("the source was not kept as a holder")
	}
	if n := countRows(t, s, `SELECT count(*) FROM thread_sessions WHERE thread_id = 'S'`); n != 0 {
		t.Errorf("the holder kept %d sessions", n)
	}
	if got := closedSessions(t, s, "F"); len(got) != 2 {
		t.Errorf("the fork lost its sessions: %+v", got)
	}
}

// A fork continues its source's live session with the source's closed
// sessions; a cut inside a closed session is refused.
func TestForkCopiesClosedSessions(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "S")
	mustPointerFork(t, s, "S", "F", throughTurn(7))
	want := closedSessions(t, s, "S")
	for i := range want {
		want[i].ThreadID = "F"
	}
	if got := closedSessions(t, s, "F"); !reflect.DeepEqual(got, want) {
		t.Fatalf("fork sessions = %+v, want %+v", got, want)
	}
	if ts, err := s.SessionForTurn("F", 5); err != nil {
		t.Fatal(err)
	} else if closed, ok := ts.Closed(); !ok || closed.Seq != 1 {
		t.Errorf("the fork's turn 5 = %+v, want closed session 1", ts)
	}

	fork := makeThread("G", "claude")
	if err := s.CreatePointerFork(fork, mustLiveSession(t, s, "S"), throughTurn(5), testInterruptedSummary, 999); !errors.Is(err, ErrForkInClosedSession) {
		t.Fatalf("forked inside a closed session: %v", err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM threads WHERE id = 'G'`); n != 0 {
		t.Error("the refused fork left its thread")
	}

	// A fork that keeps nothing keeps no closed turn either.
	if err := s.CreatePointerFork(makeThread("H", "claude"), mustLiveSession(t, s, "S"), throughTurn(-1), testInterruptedSummary, 999); !errors.Is(err, ErrForkInClosedSession) {
		t.Fatalf("forked keeping nothing of a thread with closed sessions: %v", err)
	}
	mustCreateThread(t, s, "plain")
	appendTurns(t, s, "plain", 0, 1)
	mustPointerFork(t, s, "plain", "plain-fork", throughTurn(-1))
}

// A conversation cut is a cut of the live session: one from a closed
// session's turn, its boundary turn included, is refused whole, and so is
// one made against a session the thread no longer runs. Cutting the live
// session's opening prompt keeps the boundary turn, and the next turn
// opens the live session again.
func TestCutsStayInTheLiveSession(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	live := mustLiveSession(t, s, "T")
	before := itemIDs(forkRows(t, s, "T"))
	for _, turn := range []int{0, 5, 6} {
		if _, _, _, err := s.DeleteConversationFromTurn(live, turn); !errors.Is(err, ErrCutInClosedSession) {
			t.Errorf("cut from closed turn %d: %v", turn, err)
		}
	}
	for _, item := range []string{"T-4-0", "T-boundary-6"} {
		if _, _, _, err := s.DeleteConversationFromItem(live, item); !errors.Is(err, ErrCutInClosedSession) {
			t.Errorf("cut from closed row %s: %v", item, err)
		}
	}
	stale := live
	stale.seq = 1
	if _, _, _, err := s.DeleteConversationFromTurn(stale, 7); !errors.Is(err, ErrLiveSessionChanged) {
		t.Errorf("a cut of a session the thread no longer runs: %v", err)
	}
	if _, _, _, err := s.DeleteConversationFromItem(stale, "T-7-0"); !errors.Is(err, ErrLiveSessionChanged) {
		t.Errorf("an item cut of a session the thread no longer runs: %v", err)
	}
	requireIDs(t, "rows after refused cuts", itemIDs(forkRows(t, s, "T")), before)

	if _, _, _, err := s.DeleteConversationFromTurn(live, 7); err != nil {
		t.Fatalf("cut the live session's opening prompt: %v", err)
	}
	requireIDs(t, "rows after the opening prompt's cut", itemIDs(forkRows(t, s, "T")), before[:len(before)-2])
	if next, err := s.NextTurnIndex("T"); err != nil || next != 7 {
		t.Errorf("next turn after the cut = %d, %v; want the live session's first turn 7", next, err)
	}
	if got := closedSessions(t, s, "T"); len(got) != 2 || got[1].EndTurn != 7 {
		t.Errorf("sessions after the cut = %+v", got)
	}
}

// A fork continues its source's live session, so it inherits every closed
// turn whole: a cut through the newest boundary turn starts the fork's
// live session with no turn of its own, and a cut inside the boundary
// turn or before it is refused, as is a fork of a session the source no
// longer runs.
func TestForkInheritsTheClosedTurnsWhole(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "S")
	if err := insertCarded(s, Item{ID: "S-brief-6", ThreadID: "S", TurnIndex: 6, ItemIndex: 1, Kind: "notification", Role: "system",
		Status: "completed", Summary: "brief", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	live := mustLiveSession(t, s, "S")
	for name, cut := range map[string]ForkCut{
		"through the boundary turn": throughTurn(6),
		"before the opening prompt": {BeforeItemID: "S-7-0"},
	} {
		fork := makeThread("F-"+name, "claude")
		if err := s.CreatePointerFork(fork, live, cut, testInterruptedSummary, 999); err != nil {
			t.Fatalf("fork %s: %v", name, err)
		}
		if got := mustLiveSession(t, s, fork.ID); got.Seq() != 2 || got.FirstTurn() != 7 || got.SessionRef() != "" {
			t.Errorf("fork %s live session = %+v, want session 2 from turn 7 with no ref", name, got)
		}
		requireIDs(t, "fork "+name+" rows", itemIDs(forkRows(t, s, fork.ID)), itemIDs(forkRows(t, s, "S"))[:13])
	}
	for name, cut := range map[string]ForkCut{
		"inside the boundary turn": {BeforeItemID: "S-brief-6"},
		"through a closed turn":    throughTurn(5),
	} {
		if err := s.CreatePointerFork(makeThread("G", "claude"), live, cut, testInterruptedSummary, 999); !errors.Is(err, ErrForkInClosedSession) {
			t.Errorf("fork %s: %v", name, err)
		}
	}
	stale := live
	stale.seq = 1
	if err := s.CreatePointerFork(makeThread("G", "claude"), stale, ForkCut{}, testInterruptedSummary, 999); !errors.Is(err, ErrLiveSessionChanged) {
		t.Errorf("a fork of a session the source no longer runs: %v", err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM threads WHERE id = 'G'`); n != 0 {
		t.Error("a refused fork left its thread")
	}
}

// The readers that place a native cut count the live session's rows only;
// with no closed session they read the whole thread, as before.
func TestNativeCutReadersReadTheLiveSession(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	live := mustLiveSession(t, s, "T")
	meta, err := s.ListUserTextMetaBefore(t.Context(), live, 9)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta) != 1 || meta[0].TurnIndex != 7 {
		t.Errorf("user rows before turn 9 = %+v, want only turn 7's", meta)
	}
	if meta, err := s.ListUserTextMetaBefore(t.Context(), live, 7); err != nil || len(meta) != 0 {
		t.Errorf("user rows before the live session = %+v, %v; want none", meta, err)
	}
	prompts, err := s.ListTopLevelAgyPromptItems(live)
	if err != nil {
		t.Fatal(err)
	}
	requireIDs(t, "live prompts", itemIDs(prompts), []string{"T-7-0"})
	if prior, err := s.HasTopLevelAgyPromptBefore(live, 7, 0); err != nil || prior {
		t.Errorf("a prompt before the live session's first = %v, %v; want none", prior, err)
	}
	if prior, err := s.HasTopLevelAgyPromptBefore(live, 8, 0); err != nil || !prior {
		t.Errorf("a prompt before turn 8 = %v, %v; want the live session's first", prior, err)
	}

	mustCreateThread(t, s, "plain")
	appendTurns(t, s, "plain", 0, 3)
	plain := mustLiveSession(t, s, "plain")
	if meta, err := s.ListUserTextMetaBefore(t.Context(), plain, 3); err != nil || len(meta) != 3 {
		t.Errorf("a thread with no closed session: user rows = %+v, %v; want all 3", meta, err)
	}
	if prompts, err := s.ListTopLevelAgyPromptItems(plain); err != nil || len(prompts) != 3 {
		t.Errorf("a thread with no closed session: prompts = %d, %v; want all 3", len(prompts), err)
	}
}

// A lazy fork's pin is its own live session: its source starting another
// session leaves the fork's pending ref and cut as they were.
func TestLazyForkKeepsItsPinWhenItsSourceSwitches(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "S")
	appendTurns(t, s, "S", 0, 2)
	if _, err := s.UpdateSessionRef("S", "source-ref"); err != nil {
		t.Fatal(err)
	}
	mustPointerFork(t, s, "S", "F", ForkCut{})
	if err := s.SetThreadForkResume("F", "", "source-ref", "leaf-1"); err != nil {
		t.Fatal(err)
	}
	mustStartNextSession(t, s, "S", codexSession, "S-boundary-2")
	fork := mustLiveSession(t, s, "F")
	if fork.PendingForkRef() != "source-ref" || fork.PendingForkResumeAt() != "leaf-1" || fork.ResolvedSessionRef() != "source-ref" {
		t.Errorf("the fork's session after its source switched = %+v", fork)
	}
}

// A switch settles only requests to its own thread: a running request to
// another thread fails the commit, which writes nothing and leaves that
// request running. One to the thread settles.
func TestASwitchSettlesOnlyItsOwnThreadsRequests(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"T", "U", "caller"} {
		mustCreateThread(t, s, id)
	}
	appendTurns(t, s, "T", 0, 1)
	running := func(token, target string) {
		t.Helper()
		seedAgentRequest(t, s, token, "caller", ThreadRequestSend, target, false, 1)
		if _, _, err := s.AcceptThreadRequestReceipt(ThreadRequestReceipt{Token: token, OwnerDeviceID: "local", Kind: ThreadRequestSend,
			SourceThreadID: "caller", TargetThreadID: target, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatalf("accept %s: %v", token, err)
		}
		if dispatched, err := s.MarkThreadReceiptDispatched(token, "item-"+token); err != nil || !dispatched {
			t.Fatalf("dispatch %s: %v %v", token, dispatched, err)
		}
	}
	running("tok-t", "T")
	running("tok-u", "U")
	interrupted := ThreadRequestSettlement{State: ThreadReceiptInterrupted, AnswerKind: ThreadAnswerError, Cause: "session_ended_unanswered"}
	live := mustLiveSession(t, s, "T")

	if _, _, _, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary-1", Settle: []SessionRequestSettle{
		{Token: "tok-t", Settlement: interrupted}, {Token: "tok-u", Settlement: interrupted},
	}}); err == nil {
		t.Fatal("a switch of T settled a request to U")
	}
	for _, token := range []string{"tok-t", "tok-u"} {
		if receipt, _, err := s.GetThreadRequestReceipt(token); err != nil || receipt.State != ThreadReceiptRunning {
			t.Fatalf("%s after the refused commit: %+v, %v; want it running", token, receipt, err)
		}
	}
	if got := closedSessions(t, s, "T"); len(got) != 0 {
		t.Fatalf("the refused commit closed %+v", got)
	}

	_, _, settled, err := s.StartNextSession(live, codexSession, SessionBoundary{ItemID: "boundary-1", Settle: []SessionRequestSettle{
		{Token: "tok-t", Settlement: interrupted},
	}})
	if err != nil || len(settled) != 1 || settled[0].Receipt.Token != "tok-t" {
		t.Fatalf("a switch of T settling its own request: %+v, %v", settled, err)
	}
}
