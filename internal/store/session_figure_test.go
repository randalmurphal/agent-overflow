package store

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func putFigure(t *testing.T, s *Store, threadID, ref string, usd int64) {
	t.Helper()
	if err := s.PutProviderThreadCost(ProviderThreadCost{ThreadID: threadID, SessionRef: ref, Provider: "codex",
		CostUSDMicros: usd * 1_000_000, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
}

func sessionFigures(t *testing.T, s *Store, threadID string) []SessionFigure {
	t.Helper()
	spend, err := s.ReadThreadSpend(threadID, "")
	if err != nil {
		t.Fatal(err)
	}
	return spend.Figures
}

// A session that closes takes the figure of its provider thread with it,
// and provider_thread_cost keeps no row: a figure has one owner. A row
// for another provider thread than the session's is not its figure, and
// goes too.
func TestAClosedSessionTakesItsFigure(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateThread(makeThread("T", "codex")); err != nil {
		t.Fatal(err)
	}
	appendTurns(t, s, "T", 0, 1)
	if _, err := s.UpdateSessionRef("T", "codex-a"); err != nil {
		t.Fatal(err)
	}
	putFigure(t, s, "T", "codex-a", 100)
	if got, want := sessionFigures(t, s, "T"), []SessionFigure{{Seq: 0, Provider: "codex", CostUSDMicros: 100e6}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live figures = %+v, want %+v", got, want)
	}
	mustStartNextSession(t, s, "T", codexSession, "T-boundary-1")
	writeBoundary(t, s, "T", 1)
	if got, want := sessionFigures(t, s, "T"), []SessionFigure{{Seq: 0, Provider: "codex", CostUSDMicros: 100e6}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("figures after the switch = %+v, want session 0's $100", got)
	}
	if n := countRows(t, s, `SELECT count(*) FROM provider_thread_cost WHERE thread_id = 'T'`); n != 0 {
		t.Fatalf("provider_thread_cost holds %d rows for the thread after the switch, want none", n)
	}
	if _, err := s.UpdateSessionRef("T", "codex-b"); err != nil {
		t.Fatal(err)
	}
	putFigure(t, s, "T", "codex-b", 20)
	want := []SessionFigure{{Seq: 0, Provider: "codex", CostUSDMicros: 100e6}, {Seq: 1, Provider: "codex", CostUSDMicros: 20e6}}
	if got := sessionFigures(t, s, "T"); !reflect.DeepEqual(got, want) {
		t.Fatalf("figures with the next session's = %+v, want %+v", got, want)
	}

	if err := s.CreateThread(makeThread("U", "codex")); err != nil {
		t.Fatal(err)
	}
	appendTurns(t, s, "U", 0, 1)
	putFigure(t, s, "U", "codex-old", 50)
	if _, err := s.UpdateSessionRef("U", "codex-new"); err != nil {
		t.Fatal(err)
	}
	mustStartNextSession(t, s, "U", codexSession, "U-boundary-1")
	if got := sessionFigures(t, s, "U"); len(got) != 0 {
		t.Fatalf("a session took the figure of another provider thread: %+v", got)
	}
	if n := countRows(t, s, `SELECT count(*) FROM provider_thread_cost WHERE thread_id = 'U'`); n != 0 {
		t.Fatalf("provider_thread_cost kept %d rows of a closed session, want none", n)
	}
	if got := sessionFigures(t, s, "deleted"); len(got) != 0 {
		t.Fatalf("figures of a thread that does not exist = %+v, want none", got)
	}
}

// A fork and a transfer copy a thread's closed sessions but none of its
// usage rows, so the copies keep no figure: that spend is the source's.
func TestCopiedSessionsKeepNoFigure(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateThread(makeThread("T", "codex")); err != nil {
		t.Fatal(err)
	}
	appendTurns(t, s, "T", 0, 1)
	if _, err := s.UpdateSessionRef("T", "codex-a"); err != nil {
		t.Fatal(err)
	}
	putFigure(t, s, "T", "codex-a", 100)
	mustStartNextSession(t, s, "T", codexSession, "T-boundary-1")
	writeBoundary(t, s, "T", 1)
	appendTurns(t, s, "T", 2, 3)

	mustPointerFork(t, s, "T", "F", throughTurn(2))
	if got := len(closedSessions(t, s, "F")); got != 1 {
		t.Fatalf("the fork holds %d closed sessions, want the source's one", got)
	}
	if got := sessionFigures(t, s, "F"); len(got) != 0 {
		t.Errorf("the fork's sessions have figures %+v, want none", got)
	}

	var snapshot bytes.Buffer
	if err := s.ExportThreadHistory(context.Background(), "T", &snapshot); err != nil {
		t.Fatal(err)
	}
	thread, err := s.GetThread("T")
	if err != nil {
		t.Fatal(err)
	}
	destination := newTestStore(t)
	thread.ID = "copy"
	if err := destination.ImportThreadHistory(context.Background(), thread, bytes.NewReader(snapshot.Bytes())); err != nil {
		t.Fatal(err)
	}
	if got := len(closedSessions(t, destination, "copy")); got != 1 {
		t.Fatalf("the transfer holds %d closed sessions, want the source's one", got)
	}
	if got := sessionFigures(t, destination, "copy"); len(got) != 0 {
		t.Errorf("the transferred sessions have figures %+v, want none", got)
	}
}

// A conversation that moves away and returns keeps its local usage rows,
// so its closed sessions keep their local figures while the archive's
// session is the same one: same seq, provider and provider thread.
func TestAReturningTransferKeepsTheLocalFigures(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(string) string
		want []SessionFigure
	}{
		{"the same session", func(a string) string { return a }, []SessionFigure{{Seq: 0, Provider: "codex", CostUSDMicros: 100e6}}},
		{"another provider thread", func(a string) string {
			return strings.Replace(a, `"sessionRef":"codex-a"`, `"sessionRef":"codex-other"`, 1)
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newTestStore(t)
			thread := makeThread("T", "codex")
			if err := s.CreateThread(thread); err != nil {
				t.Fatal(err)
			}
			appendTurns(t, s, "T", 0, 1)
			if _, err := s.UpdateSessionRef("T", "codex-a"); err != nil {
				t.Fatal(err)
			}
			putFigure(t, s, "T", "codex-a", 100)
			mustStartNextSession(t, s, "T", codexSession, "T-boundary-1")
			writeBoundary(t, s, "T", 1)
			appendTurns(t, s, "T", 2, 3)
			current, err := s.GetThread("T")
			if err != nil {
				t.Fatal(err)
			}
			var archive strings.Builder
			if err := s.ExportThreadHistory(context.Background(), "T", &archive); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(archive.String(), `"sessionRef":"codex-a"`) {
				t.Fatal("the archive does not name session 0's provider thread")
			}
			out := transferRequest("T", "move", "outgoing")
			if _, err := s.CreateThreadTransfer(out); err != nil {
				t.Fatal(err)
			}
			advanceTransfer(t, s, out.ID, "prepared", "committed", "complete")
			in := transferRequest("T", "move", "incoming")
			in.OwnershipEpoch = 2
			if _, err := s.CreateThreadTransfer(in); err != nil {
				t.Fatal(err)
			}
			advanceTransfer(t, s, in.ID, "prepared")
			if _, err := s.CommitIncomingThreadTransfer(context.Background(), in.ID, strings.Repeat("b", 64), transferTestSecret(),
				current, strings.NewReader(c.edit(archive.String()))); err != nil {
				t.Fatal(err)
			}
			if got := len(closedSessions(t, s, "T")); got != 1 {
				t.Fatalf("the returned thread holds %d closed sessions, want 1", got)
			}
			if got := sessionFigures(t, s, "T"); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("figures after the return = %+v, want %+v", got, c.want)
			}
		})
	}
}

// A conversation that leaves with a figure for its live session and
// returns with that session closed keeps the figure on the closed session,
// and provider_thread_cost no longer holds it: a figure follows its usage
// rows, which a returning transfer keeps, and has one owner. The session
// is the same one only with the same seq, provider and provider thread;
// otherwise nothing is restored and the live row stays where it was, as a
// return leaves it today. A session that returns still live keeps its
// live figure.
func TestAReturningTransferKeepsTheLiveSessionsFigure(t *testing.T) {
	closedThere := func(t *testing.T, refs ...string) (Thread, string) {
		t.Helper()
		there := newTestStore(t)
		if err := there.CreateThread(makeThread("T", "codex")); err != nil {
			t.Fatal(err)
		}
		turn := 0
		for _, ref := range refs {
			appendTurns(t, there, "T", turn, turn+1)
			if _, err := there.UpdateSessionRef("T", ref); err != nil {
				t.Fatal(err)
			}
			boundary := fmt.Sprintf("T-boundary-%d", turn+1)
			mustStartNextSession(t, there, "T", codexSession, boundary)
			writeBoundary(t, there, "T", turn+1)
			turn += 2
		}
		current, err := there.GetThread("T")
		if err != nil {
			t.Fatal(err)
		}
		var archive strings.Builder
		if err := there.ExportThreadHistory(context.Background(), "T", &archive); err != nil {
			t.Fatal(err)
		}
		return current, archive.String()
	}
	stillLive := func(t *testing.T) (Thread, string) {
		t.Helper()
		there := newTestStore(t)
		if err := there.CreateThread(makeThread("T", "codex")); err != nil {
			t.Fatal(err)
		}
		appendTurns(t, there, "T", 0, 1)
		if _, err := there.UpdateSessionRef("T", "codex-a"); err != nil {
			t.Fatal(err)
		}
		current, err := there.GetThread("T")
		if err != nil {
			t.Fatal(err)
		}
		var archive strings.Builder
		if err := there.ExportThreadHistory(context.Background(), "T", &archive); err != nil {
			t.Fatal(err)
		}
		return current, archive.String()
	}
	for _, c := range []struct {
		name    string
		there   func(*testing.T) (Thread, string)
		edit    func(string) string
		want    []SessionFigure
		liveRow bool
	}{
		{"closed there", func(t *testing.T) (Thread, string) { return closedThere(t, "codex-a") }, nil,
			[]SessionFigure{{Seq: 0, Provider: "codex", CostUSDMicros: 100e6}}, false},
		{"another provider thread", func(t *testing.T) (Thread, string) { return closedThere(t, "codex-other") }, nil, nil, true},
		{"another provider", func(t *testing.T) (Thread, string) { return closedThere(t, "codex-a") }, func(a string) string {
			return strings.Replace(a, `"seq":0,"provider":"codex"`, `"seq":0,"provider":"claude"`, 1)
		}, nil, true},
		{"another seq", func(t *testing.T) (Thread, string) { return closedThere(t, "codex-other", "codex-a") }, nil, nil, true},
		{"still live", stillLive, nil, []SessionFigure{{Seq: 0, Provider: "codex", CostUSDMicros: 100e6}}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateThread(makeThread("T", "codex")); err != nil {
				t.Fatal(err)
			}
			appendTurns(t, s, "T", 0, 1)
			if _, err := s.UpdateSessionRef("T", "codex-a"); err != nil {
				t.Fatal(err)
			}
			putFigure(t, s, "T", "codex-a", 100)
			if err := s.AppendUsage([]UsageLedgerRow{{CreatedAt: 1, ThreadID: "T", TurnID: "T-turn", Session: mustUsageSession(t, s, "T", 0),
				Provider: "codex", Model: "m", OutputTokens: 1, CostUSD: 7, CostSource: "wire"}}); err != nil {
				t.Fatal(err)
			}
			current, archive := c.there(t)
			if c.edit != nil {
				archive = c.edit(archive)
			}
			out := transferRequest("T", "move", "outgoing")
			if _, err := s.CreateThreadTransfer(out); err != nil {
				t.Fatal(err)
			}
			advanceTransfer(t, s, out.ID, "prepared", "committed", "complete")
			in := transferRequest("T", "move", "incoming")
			in.OwnershipEpoch = 2
			if _, err := s.CreateThreadTransfer(in); err != nil {
				t.Fatal(err)
			}
			advanceTransfer(t, s, in.ID, "prepared")
			if _, err := s.CommitIncomingThreadTransfer(context.Background(), in.ID, strings.Repeat("b", 64), transferTestSecret(),
				current, strings.NewReader(archive)); err != nil {
				t.Fatal(err)
			}
			if got := sessionFigures(t, s, "T"); !reflect.DeepEqual(got, c.want) {
				t.Errorf("figures after the return = %+v, want %+v", got, c.want)
			}
			var liveRows int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM provider_thread_cost WHERE thread_id = 'T'`).Scan(&liveRows); err != nil {
				t.Fatal(err)
			}
			if (liveRows == 1) != c.liveRow {
				t.Errorf("provider_thread_cost holds %d rows of the thread, want a row: %v", liveRows, c.liveRow)
			}
			usage, err := s.QueryUsageDetail(UsageQuery{ThreadID: "T"})
			if err != nil {
				t.Fatal(err)
			}
			if len(usage) != 1 || usage[0].CostUSD != 7 {
				t.Errorf("the thread's usage after the return = %+v, want its local $7 row", usage)
			}
		})
	}
}
