package store

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
)

// openingTurn is the opening_turn of threadID's newest closed session, -1
// for NULL.
func openingTurn(t *testing.T, s *Store, threadID string) int {
	t.Helper()
	var turn *int
	if err := s.db.QueryRow(`SELECT opening_turn FROM thread_sessions WHERE thread_id = ? ORDER BY seq DESC LIMIT 1`, threadID).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	if turn == nil {
		return -1
	}
	return *turn
}

// openingTaken builds twoClosedSessions, whose live session starts at turn
// 7, with turns 7 to 9 run and the opening taken in turn 8.
func openingTaken(t *testing.T, s *Store, threadID string) {
	t.Helper()
	twoClosedSessions(t, s, threadID)
	appendTurns(t, s, threadID, 8, 10)
	if recorded, err := s.MarkSessionOpeningTaken(threadID, 7, 8); err != nil || !recorded {
		t.Fatalf("take the opening in turn 8: %v, %v", recorded, err)
	}
}

// The first acceptance of a message that carried the opening is kept, and
// the session's start reads it with its first turn. A thread that never
// switched has no opening, and no message of the session is before its
// first turn.
func TestTheFirstAcceptanceTakesTheOpening(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustCreateThread(t, s, "plain")
	appendTurns(t, s, "plain", 0, 2)
	if next, start, err := s.NextTurn("plain"); err != nil || next != 2 || start != (SessionStart{}) {
		t.Fatalf("a never-switched thread: next %d, start %+v, %v; want 2 and no session start", next, start, err)
	}

	twoClosedSessions(t, s, "T")
	if _, start, err := s.NextTurn("T"); err != nil || start != (SessionStart{FirstTurn: 7}) {
		t.Fatalf("before any acceptance: %+v, %v; want the session from turn 7, its opening not taken", start, err)
	}
	if _, err := s.MarkSessionOpeningTaken("T", 7, 6); err == nil {
		t.Fatal("an opening taken before its session's first turn was recorded")
	}
	if recorded, err := s.MarkSessionOpeningTaken("T", 7, 7); err != nil || !recorded {
		t.Fatalf("the first acceptance: %v, %v", recorded, err)
	}
	if recorded, err := s.MarkSessionOpeningTaken("T", 7, 8); err != nil || recorded {
		t.Fatalf("a second acceptance: recorded %v, %v; want the first kept", recorded, err)
	}
	if got := openingTurn(t, s, "T"); got != 7 {
		t.Fatalf("the opening turn = %d, want the first acceptance's 7", got)
	}
	if _, start, err := s.NextTurn("T"); err != nil || start != (SessionStart{FirstTurn: 7, OpeningTaken: true}) {
		t.Fatalf("after the acceptance: %+v, %v; want the opening taken", start, err)
	}
	if start := mustLiveSession(t, s, "T").Start(); start != (SessionStart{FirstTurn: 7, OpeningTaken: true}) {
		t.Fatalf("the live session's start = %+v; want the opening taken", start)
	}

	// The next switch's session starts with its opening not taken.
	mustStartNextSession(t, s, "T", codexSession, "T-boundary-8")
	if _, start, err := s.NextTurn("T"); err != nil || start != (SessionStart{FirstTurn: 9}) {
		t.Fatalf("the next session: %+v, %v; want its opening not taken", start, err)
	}
}

// A cut at or before the turn of the message that took the opening, by
// turn or by row, forgets it in the cut's transaction, and the next
// message carries the opening again; a cut after it keeps it.
func TestACutAtOrBeforeTheOpeningTurnForgetsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cut  func(*Store, LiveSession) error
		want int
	}{
		{"from the turn after it", func(s *Store, live LiveSession) error {
			_, _, _, err := s.DeleteConversationFromTurn(live, 9)
			return err
		}, 8},
		{"from its turn", func(s *Store, live LiveSession) error {
			_, _, _, err := s.DeleteConversationFromTurn(live, 8)
			return err
		}, -1},
		{"from the turn before it", func(s *Store, live LiveSession) error {
			_, _, _, err := s.DeleteConversationFromTurn(live, 7)
			return err
		}, -1},
		{"from a row of the turn after it", func(s *Store, live LiveSession) error {
			_, _, _, err := s.DeleteConversationFromItem(live, "T-9-0")
			return err
		}, 8},
		{"from a row of its turn", func(s *Store, live LiveSession) error {
			_, _, _, err := s.DeleteConversationFromItem(live, "T-8-1")
			return err
		}, -1},
		{"from a row of the turn before it", func(s *Store, live LiveSession) error {
			_, _, _, err := s.DeleteConversationFromItem(live, "T-7-0")
			return err
		}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			openingTaken(t, s, "T")
			if err := tc.cut(s, mustLiveSession(t, s, "T")); err != nil {
				t.Fatal(err)
			}
			if got := openingTurn(t, s, "T"); got != tc.want {
				t.Fatalf("the opening turn after the cut = %d, want %d", got, tc.want)
			}
			if got := mustLiveSession(t, s, "T").Start().OpeningTaken; got != (tc.want >= 0) {
				t.Fatalf("the live session's opening taken = %v after the cut", got)
			}
		})
	}
}

// A fork keeps the opening taken only when it keeps the turn of the
// message that took it whole; a fork whose cut falls in that turn, or
// before it, has its next message carry the opening. The source keeps it.
func TestAForkKeepsTheOpeningOnlyWithItsTurnWhole(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	openingTaken(t, s, "S")
	for _, tc := range []struct {
		fork string
		cut  ForkCut
		want int
	}{
		{"above", throughTurn(9), 8},
		{"through-it", throughTurn(8), 8},
		{"inside-it", ForkCut{BeforeItemID: "S-8-1"}, -1},
		{"before-its-message", ForkCut{BeforeItemID: "S-8-0"}, -1},
		{"below", throughTurn(7), -1},
	} {
		mustPointerFork(t, s, "S", tc.fork, tc.cut)
		if got := openingTurn(t, s, tc.fork); got != tc.want {
			t.Errorf("fork %s: the opening turn = %d, want %d", tc.fork, got, tc.want)
		}
	}
	if got := openingTurn(t, s, "S"); got != 8 {
		t.Fatalf("the source's opening turn = %d after its forks, want 8", got)
	}
}

// A transfer carries whether the opening was taken, and a session whose
// opening no message took arrives with it not taken.
func TestATransferCarriesTheOpening(t *testing.T) {
	t.Parallel()
	for _, taken := range []bool{true, false} {
		source, destination := newTestStore(t), newTestStore(t)
		want := -1
		if taken {
			openingTaken(t, source, "T")
			want = 8
		} else {
			twoClosedSessions(t, source, "T")
		}
		thread, err := source.GetThread("T")
		if err != nil {
			t.Fatal(err)
		}
		var snapshot bytes.Buffer
		if err := source.ExportThreadHistory(context.Background(), "T", &snapshot); err != nil {
			t.Fatal(err)
		}
		thread.ID = "copy"
		if err := destination.ImportThreadHistory(context.Background(), thread, bytes.NewReader(snapshot.Bytes())); err != nil {
			t.Fatal(err)
		}
		if got := openingTurn(t, destination, "copy"); got != want {
			t.Fatalf("taken %v: the copy's opening turn = %d, want %d", taken, got, want)
		}
	}
}

// A fold whose joined row carries the opening takes it in the joined
// row's turn, in the fold's transaction: an opening its carrying message's
// own turn took moves there, an opening no acceptance took yet is taken,
// and a later acceptance changes nothing. A fork that keeps the carrying
// message's old turn whole without the joined row then has the opening
// not taken. A fold that carries no opening leaves it alone.
func TestAFoldTakesTheOpeningInTheJoinedRowsTurn(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	const carries = `{"handOffBlock":"block","opensSession":7}`
	for _, tc := range []struct {
		thread, meta string
		takenFirst   bool
		want         int
	}{
		{"moved", carries, true, 9},
		{"untaken", carries, false, 9},
		{"unmarked", `{"sendId":"s"}`, false, -1},
	} {
		twoClosedSessions(t, s, tc.thread)
		appendTurns(t, s, tc.thread, 8, 10)
		if tc.takenFirst {
			if recorded, err := s.MarkSessionOpeningTaken(tc.thread, 7, 8); err != nil || !recorded {
				t.Fatalf("%s: take the opening in turn 8: %v, %v", tc.thread, recorded, err)
			}
		}
		if _, err := s.FoldUserTextRows(tc.thread, tc.thread+"-9-0", []string{tc.thread + "-8-0"}, nil, "joined", tc.meta, 2); err != nil {
			t.Fatalf("%s: fold: %v", tc.thread, err)
		}
		if got := openingTurn(t, s, tc.thread); got != tc.want {
			t.Fatalf("%s: the opening turn after the fold = %d, want %d", tc.thread, got, tc.want)
		}
	}
	if recorded, err := s.MarkSessionOpeningTaken("untaken", 7, 8); err != nil || recorded {
		t.Fatalf("an acceptance after the fold recorded the opening again: %v, %v", recorded, err)
	}
	mustPointerFork(t, s, "moved", "moved-fork", throughTurn(8))
	if got := openingTurn(t, s, "moved-fork"); got != -1 {
		t.Fatalf("a fork through the folded message's old turn has the opening taken in turn %d", got)
	}
}

// A fold whose row carries no opening, on a thread that never switched,
// runs no statement for the opening; a fold whose row carries it runs one.
func TestAFoldWithoutAnOpeningRunsNoStatementForIt(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	statements := func() uint64 {
		stats := s.PoolStats()
		return stats.Reader.StatementHits + stats.Reader.StatementMisses + stats.Writer.StatementHits + stats.Writer.StatementMisses
	}
	fold := func(threadID, survivor, folded, meta string) uint64 {
		t.Helper()
		before := statements()
		if _, err := s.FoldUserTextRows(threadID, survivor, []string{folded}, nil, "joined", meta, 2); err != nil {
			t.Fatalf("fold %s: %v", threadID, err)
		}
		return statements() - before
	}
	mustCreateThread(t, s, "plain")
	appendTurns(t, s, "plain", 0, 2)
	plain := fold("plain", "plain-1-0", "plain-0-0", `{"sendId":"s"}`)
	twoClosedSessions(t, s, "marked")
	appendTurns(t, s, "marked", 8, 10)
	marked := fold("marked", "marked-9-0", "marked-8-0", `{"sendId":"s","opensSession":7}`)
	if marked != plain+1 {
		t.Fatalf("a fold ran %d statements without an opening and %d with one; want exactly one more with it", plain, marked)
	}
}

// A fork whose provider session starts fresh keeps no opening of its live
// session's switch, whatever its cut keeps; an earlier session's opening
// is history and stays.
func TestAFreshForkKeepsOnlyEarlierSessionsOpenings(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	openingTaken(t, s, "S")
	if recorded, err := s.MarkSessionOpeningTaken("S", 4, 5); err != nil || !recorded {
		t.Fatalf("take the earlier session's opening: %v, %v", recorded, err)
	}
	through := 9
	fork := makeThread("F", "claude")
	fork.ForkedFromThreadID = "S"
	if err := s.CreatePointerFork(fork, mustLiveSession(t, s, "S"), ForkCut{ThroughTurn: &through, FreshSession: true}, testInterruptedSummary, 999); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(`SELECT end_turn, opening_turn FROM thread_sessions WHERE thread_id = 'F' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer closeT(t, rows, "rows")
	var got []string
	for rows.Next() {
		var end int
		var opening *int
		if err := rows.Scan(&end, &opening); err != nil {
			t.Fatal(err)
		}
		if opening == nil {
			got = append(got, fmt.Sprintf("%d:-", end))
		} else {
			got = append(got, fmt.Sprintf("%d:%d", end, *opening))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"4:5", "7:-"}; !slices.Equal(got, want) {
		t.Fatalf("the fresh fork's sessions (end:opening) = %v, want %v", got, want)
	}
}
