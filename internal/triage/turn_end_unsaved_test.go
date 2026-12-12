package triage

import (
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// A turn's end the store refuses reaches the user as one error entry per
// turn on the unsaved-rows surface, whichever path wrote the end.

// refuseTurnEnds makes the database refuse every write of a turn's end.
func refuseTurnEnds(t *testing.T, raw *sql.DB, reason string) {
	t.Helper()
	if _, err := raw.Exec(`CREATE TRIGGER refuse_turn_end BEFORE UPDATE OF completed_at ON turns
		WHEN NEW.completed_at IS NOT NULL BEGIN SELECT RAISE(ABORT, '` + reason + `'); END`); err != nil {
		t.Fatal(err)
	}
}

// turnEndReports are the observer's reports of unsaved turn ends.
func turnEndReports(recorder *unsavedRowRecorder) []unsavedRowReport {
	var out []unsavedRowReport
	for _, report := range recorder.snapshot() {
		if strings.HasPrefix(report.row.ItemID, "turn-end:") {
			out = append(out, report)
		}
	}
	return out
}

func wantTurnEndReport(t *testing.T, recorder *unsavedRowRecorder, turnID string) {
	t.Helper()
	reports := turnEndReports(recorder)
	want := UnsavedRow{ThreadID: "t1", ItemID: "turn-end:" + turnID, Severity: UnsavedSeverityError, Summary: UnsavedTurnEndSummary}
	if len(reports) != 1 || reports[0].row != want {
		t.Fatalf("turn end reports = %+v, want one %+v", reports, want)
	}
	if reports[0].err == nil || !strings.Contains(reports[0].err.Error(), "database or disk is full") {
		t.Fatalf("turn end report error = %v, want the write failure", reports[0].err)
	}
}

func wantTurnOpen(t *testing.T, router *Router) {
	t.Helper()
	if _, active, err := router.store.GetActiveTurn("t1"); err != nil || !active {
		t.Fatalf("GetActiveTurn = active %v, err %v; want the unsaved turn still open", active, err)
	}
}

// A turn's end write that fails tells the user, whichever path wrote it,
// and the row stays open as the entry says.
func TestATurnEndTheStoreRefusesReachesTheUser(t *testing.T) {
	for _, path := range endPaths {
		t.Run(path.name, func(t *testing.T) {
			router, _, raw, recorder, _ := newUnsavedRowRouter(t)
			parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1})
			refuseTurnEnds(t, raw, "database or disk is full")

			path.end(t, router)

			wantTurnEndReport(t, recorder, "t1:1")
			wantTurnOpen(t, router)
		})
	}
}

// A turn whose end fails twice, on two paths, is one entry: both reports
// name the same row, which the app keeps once (app_unsaved_rows.go).
func TestATurnWhoseEndFailsTwiceIsOneEntry(t *testing.T) {
	router, _, raw, recorder, _ := newUnsavedRowRouter(t)
	parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1})
	refuseTurnEnds(t, raw, "database or disk is full")
	parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", TurnComplete: normalTurnCompleteMeta()})

	router.endFoldEmptiedTurn("t1", 1, time.Now().UnixMilli())

	reports := turnEndReports(recorder)
	if len(reports) != 2 || reports[0].row != reports[1].row {
		t.Fatalf("turn end reports = %+v, want the same row twice", reports)
	}
}

// endPaths writes turn t1:1's end on each path that writes a turn's end.
var endPaths = []struct {
	name string
	end  func(t *testing.T, router *Router)
}{
	{"completion", func(t *testing.T, router *Router) {
		if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", TurnComplete: normalTurnCompleteMeta(), Timestamp: time.Now()}); err != nil {
			t.Fatalf("turn complete: %v", err)
		}
	}},
	{"predecessor", func(t *testing.T, router *Router) {
		if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 2, Timestamp: time.Now()}); err != nil {
			t.Fatalf("turn 2 start: %v", err)
		}
	}},
	{"fold", func(t *testing.T, router *Router) {
		router.endFoldEmptiedTurn("t1", 1, time.Now().UnixMilli())
	}},
}

// A refusal to change history a fork shows reaches the thread as its own
// error row; the turn's end adds no second entry for it, on any path.
func TestShownHistoryRefusalOfATurnEndIsToldOnce(t *testing.T) {
	for _, path := range endPaths {
		t.Run(path.name, func(t *testing.T) {
			router, st, raw, recorder, _ := newUnsavedRowRouter(t)
			parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1})
			refuseTurnEnds(t, raw, "history another thread shows is immutable")

			path.end(t, router)

			if reports := turnEndReports(recorder); len(reports) != 0 {
				t.Fatalf("turn end reports = %+v, want none beside the refusal's own row", reports)
			}
			var refusals int
			for _, row := range findItemsByKind(t, st, "t1", ItemKindError) {
				if strings.Contains(row.Summary, "would change history a fork of this thread shows") {
					refusals++
				}
			}
			if refusals != 1 {
				t.Fatalf("refusal error rows = %d, want 1", refusals)
			}
		})
	}
}

// A shown-history refusal whose own error row cannot be placed (its
// thread's last turn cannot be read) told the user nothing, so the turn's
// end is the entry that tells them.
func TestShownHistoryRefusalThatCannotBeToldIsTheEntry(t *testing.T) {
	router, _, raw, recorder, _ := newUnsavedRowRouter(t)
	parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1})
	refuseTurnEnds(t, raw, "history another thread shows is immutable")
	if _, err := raw.Exec(`ALTER TABLE items RENAME TO items_unreadable`); err != nil {
		t.Fatal(err)
	}

	if err := router.writeTurnEnd("t1", "t1:1", time.Now().UnixMilli(), "end_turn", "", "", "", "end turn t1:1"); err == nil {
		t.Fatal("writeTurnEnd returned nil for a refused end")
	}

	reports := turnEndReports(recorder)
	if len(reports) != 1 || reports[0].row.ItemID != "turn-end:t1:1" {
		t.Fatalf("turn end reports = %+v, want the entry for t1:1", reports)
	}
	if !strings.Contains(reports[0].err.Error(), "history another thread shows is immutable") {
		t.Fatalf("turn end report error = %v, want the refusal", reports[0].err)
	}
}

// An end with no row leaves nothing open, so nothing is told; a refused
// end of a row that exists, on the same router, is.
func TestAnEndWithNoRowIsNotTold(t *testing.T) {
	router, _, raw, recorder, _ := newUnsavedRowRouter(t)
	parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1})
	refuseTurnEnds(t, raw, "database or disk is full")

	if err := router.writeTurnEnd("t1", "t1:9", time.Now().UnixMilli(), "end_turn", "", "", "", "end a missing turn"); err == nil {
		t.Fatal("writeTurnEnd of a missing row returned nil")
	}
	if reports := turnEndReports(recorder); len(reports) != 0 {
		t.Fatalf("turn end reports = %+v, want none for a missing row", reports)
	}

	if err := router.writeTurnEnd("t1", "t1:1", time.Now().UnixMilli(), "end_turn", "", "", "", "end turn t1:1"); err == nil {
		t.Fatal("writeTurnEnd of a refused row returned nil")
	}
	wantTurnEndReport(t, recorder, "t1:1")
}

// Two turns whose ends fail are two entries, one per turn.
func TestTwoTurnsWhoseEndsFailAreTwoEntries(t *testing.T) {
	router, _, raw, recorder, _ := newUnsavedRowRouter(t)
	parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1})
	parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 2})
	refuseTurnEnds(t, raw, "database or disk is full")

	for _, turnID := range []string{"t1:1", "t1:2"} {
		if err := router.writeTurnEnd("t1", turnID, time.Now().UnixMilli(), "end_turn", "", "", "", "end turn "+turnID); err == nil {
			t.Fatalf("writeTurnEnd of %s returned nil", turnID)
		}
	}

	reports := turnEndReports(recorder)
	if len(reports) != 2 || reports[0].row.ItemID != "turn-end:t1:1" || reports[1].row.ItemID != "turn-end:t1:2" {
		t.Fatalf("turn end reports = %+v, want one entry for each turn", reports)
	}
}

// A turn's end that saves after an earlier end of it failed withdraws the
// entry: the provider re-initialises the turn and completes it again once
// the fault cleared.
func TestASavedTurnEndWithdrawsTheEntry(t *testing.T) {
	router, _, raw, recorder, _ := newUnsavedRowRouter(t)
	start := provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1}
	complete := provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", TurnComplete: normalTurnCompleteMeta()}
	parkHandle(t, router, start)
	refuseTurnEnds(t, raw, "database or disk is full")
	parkHandle(t, router, complete)
	wantTurnEndReport(t, recorder, "t1:1")
	if _, err := raw.Exec(`DROP TRIGGER refuse_turn_end`); err != nil {
		t.Fatal(err)
	}

	parkHandle(t, router, start)
	parkHandle(t, router, complete)

	want := unsavedTurnEndRow("t1", "t1:1")
	var saved int
	for _, row := range recorder.savedRows() {
		if row == want {
			saved++
		}
	}
	if saved == 0 {
		t.Fatalf("saved = %+v, want the entry for t1:1 withdrawn", recorder.savedRows())
	}
	turn, found, err := router.store.GetTurn("t1:1")
	if err != nil || !found || turn.CompletedAt == nil {
		t.Fatalf("turn t1:1 = %+v, found %v, err %v; want it saved complete", turn, found, err)
	}
}

// heldTurnEndObserver records the outcomes of turn-end writes in the order
// they reach it, and holds the first saved report until released.
type heldTurnEndObserver struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu       sync.Mutex
	outcomes []string
}

func (o *heldTurnEndObserver) record(outcome string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.outcomes = append(o.outcomes, outcome)
}

func (o *heldTurnEndObserver) RowRefused(row UnsavedRow, _ error) {
	if strings.HasPrefix(row.ItemID, "turn-end:") {
		o.record("refused")
	}
}

func (o *heldTurnEndObserver) RowSaved(row UnsavedRow) {
	if !strings.HasPrefix(row.ItemID, "turn-end:") {
		return
	}
	o.once.Do(func() {
		close(o.entered)
		<-o.release
	})
	o.record("saved")
}

// Two writers can end one turn: the thread's event worker, and a stop or
// replacement that ends the turn itself. The entry the user is left with is
// the outcome of the write that landed last, so an earlier save whose
// report is delivered late does not withdraw a later failure's entry.
func TestALateSavedReportDoesNotWithdrawANewerUnsavedEnd(t *testing.T) {
	observer := &heldTurnEndObserver{entered: make(chan struct{}), release: make(chan struct{})}
	router, _, raw, _, _ := newUnsavedRowRouterObserved(t, func(*unsavedRowRecorder, *sql.DB) UnsavedRowObserver { return observer })
	parkHandle(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 1})
	releaseOnce := sync.OnceFunc(func() { close(observer.release) })
	t.Cleanup(releaseOnce)

	now := time.Now().UnixMilli()
	saved := make(chan error, 1)
	go func() { saved <- router.writeTurnEnd("t1", "t1:1", now, "interrupted", "", "", "", "the first end") }()
	select {
	case <-observer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first end's saved report never reached the observer")
	}
	refuseTurnEnds(t, raw, "database or disk is full")
	refused := make(chan error, 1)
	go func() { refused <- router.writeTurnEnd("t1", "t1:1", now+1, "end_turn", "", "", "", "the second end") }()
	// The second write waits for the first one's report. A write that did
	// not wait gets the time to finish before that report is released.
	select {
	case err := <-refused:
		refused <- err
	case <-time.After(200 * time.Millisecond):
	}
	releaseOnce()

	if err := <-saved; err != nil {
		t.Fatalf("the first end = %v, want it saved", err)
	}
	if err := <-refused; err == nil {
		t.Fatal("the second end saved, want it refused")
	}
	observer.mu.Lock()
	outcomes := append([]string(nil), observer.outcomes...)
	observer.mu.Unlock()
	if len(outcomes) != 2 || outcomes[0] != "saved" || outcomes[1] != "refused" {
		t.Fatalf("turn end outcomes reached the observer as %q, want the save and then the refusal that followed it", outcomes)
	}
}

// A posts turn whose earlier rows the store refuses to fold into its
// activity tells the person on the unsaved-rows surface, once per turn;
// an ordinary turn folds nothing and reports nothing.
func TestAPostsTurnWhoseRowsCannotFoldReachesTheUser(t *testing.T) {
	for name, posts := range map[string]bool{"a posts turn": true, "an ordinary turn": false} {
		t.Run(name, func(t *testing.T) {
			router, st, raw, recorder, _ := newUnsavedRowRouter(t)
			if err := st.InsertItem(store.Item{ID: "ask", ThreadID: "t1", TurnIndex: 1, Kind: "user_text", Role: "user",
				Summary: "fix it", Status: "completed", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(`CREATE TRIGGER refuse_posts BEFORE UPDATE OF posts ON items BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`); err != nil {
				t.Fatal(err)
			}
			router.MarkThreadActive("t1", "s")
			if posts {
				router.AdmitPostsSession("t1", "s")
			}
			err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", SessionToken: "s", TurnIndex: 1, Timestamp: time.Now()})
			var reports []unsavedRowReport
			for _, report := range recorder.snapshot() {
				if strings.HasPrefix(report.row.ItemID, "posts-turn:") {
					reports = append(reports, report)
				}
			}
			if !posts {
				if err != nil || len(reports) != 0 || len(recorder.savedRows()) != 0 {
					t.Fatalf("an ordinary turn's start: %v, reports %+v, saved %+v; want none", err, reports, recorder.savedRows())
				}
				return
			}
			want := UnsavedRow{ThreadID: "t1", ItemID: "posts-turn:t1:1", Severity: UnsavedSeverityWarning, Summary: UnsavedPostsTurnSummary}
			if len(reports) != 1 || reports[0].row != want || reports[0].err == nil || !strings.Contains(reports[0].err.Error(), "database or disk is full") {
				t.Fatalf("reports %+v, want one %+v with the write failure", reports, want)
			}
			if err == nil {
				t.Fatal("the turn start returned no error for the failed fold")
			}
		})
	}
}

// A raise a queued echo's turn opening could not write is reported, and
// the same turn's start whose raise succeeds withdraws the entry by the
// same identity, whether it raised the rows or found none left to raise.
func TestAPostsTurnsFailedFoldIsWithdrawnWhenItsRaiseSucceeds(t *testing.T) {
	for name, rowLeft := range map[string]bool{"rows to raise": true, "nothing to raise": false} {
		t.Run(name, func(t *testing.T) {
			router, st, raw, recorder, _ := newUnsavedRowRouter(t)
			if err := st.InsertItem(store.Item{ID: "ask", ThreadID: "t1", TurnIndex: 1, Kind: "user_text", Role: "user",
				Summary: "fix it", Status: "completed", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(`CREATE TRIGGER refuse_posts BEFORE UPDATE OF posts ON items BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`); err != nil {
				t.Fatal(err)
			}
			router.MarkThreadActive("t1", "s")
			router.AdmitPostsSession("t1", "s")
			router.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
			want := unsavedPostsTurnRow("t1", 1)
			if reports := recorder.snapshot(); len(reports) != 1 || reports[0].row != want {
				t.Fatalf("the echo's failed raise reported %+v, want %+v", reports, want)
			}
			if saved := recorder.savedRows(); len(saved) != 0 {
				t.Fatalf("a failed raise reported saved: %+v", saved)
			}

			if _, err := raw.Exec(`DROP TRIGGER refuse_posts`); err != nil {
				t.Fatal(err)
			}
			if !rowLeft {
				if _, err := raw.Exec(`DELETE FROM items WHERE thread_id = 't1' AND id = 'ask'`); err != nil {
					t.Fatal(err)
				}
			}
			startTurnOf(t, router, "t1", "s", 1)
			if saved := recorder.savedRows(); len(saved) != 1 || saved[0] != want {
				t.Fatalf("the raise that succeeded reported saved %+v, want %+v", saved, want)
			}
			row, found, err := st.GetThreadItem("t1", "ask")
			if err != nil || found != rowLeft || (rowLeft && row.Posts != store.PostsTurn) {
				t.Fatalf("the turn's row = %+v, %v, %v; want it raised when it is there", row, found, err)
			}
		})
	}
}
