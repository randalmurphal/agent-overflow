package trackerdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
)

// inProgress is a metric a project keeps: the tickets in progress now, by
// assignee.
var inProgress = Metric{Name: "w_1", Title: "In progress", Words: []string{"Tickets in progress now."},
	SQL:    "SELECT id AS ticket, assignee AS bucket FROM tickets WHERE status_group = 'in_progress'",
	Reduce: ReduceCount, Unit: UnitTickets, Bucket: BucketPerson}

// keeping is a board whose project keeps one dashboard of one widget and
// whose agents proposed another.
func keeping(b Board) Board {
	proposed := inProgress
	proposed.Name, proposed.Title = "w_2", "Proposed"
	b.Own = Own{
		Dashboards: []Dashboard{{ID: "d_1", Title: "Mine", Widgets: []Widget{{ID: "w_1", Metric: "w_1", Form: FormBars, Width: 6}}}},
		Proposals:  []Proposal{{Widget: Widget{ID: "w_2", Metric: "w_2", Form: FormNumber, Width: 3}, Thread: "thread-1"}},
		Metrics:    map[string]Metric{"w_1": inProgress, "w_2": proposed},
	}
	return b
}

// A kept dashboard is listed after the built-in and counted as it is; the
// proposals are listed with their threads, count beside whichever
// dashboard is shown and drill as its widgets do. The built-in of the
// other kind of board is refused.
func TestAKeptDashboardAndItsProposalsAreCounted(t *testing.T) {
	t.Parallel()
	e := evaluator()
	b := keeping(teamBoard().board())
	list, err := e.Dashboards(context.Background(), Kind{PlansSprints: true, Epics: true}, store.MirrorEstimatePoints, b.Own)
	if err != nil {
		t.Fatal(err)
	}
	ds := list.Dashboards
	if len(ds) != 2 || ds[0].ID != builtinSprintsID || ds[1].ID != "d_1" || ds[1].Widgets[0].How.SQL != inProgress.SQL {
		t.Fatalf("dashboards = %+v", ds)
	}
	if ps := list.Proposals; len(ps) != 1 || ps[0].Thread != "thread-1" || ps[0].View.Title != "Proposed" || ps[0].View.How.SQL != inProgress.SQL {
		t.Fatalf("proposals = %+v", ps)
	}
	a := mustEvaluate(t, e, b, Request{Dashboard: "d_1", TimeZone: "UTC"})
	if len(a.Widgets) != 2 || a.Widgets[0].ID != "w_1" || a.Widgets[1].ID != "w_2" || *a.Widgets[1].Value.V != 3 {
		t.Fatalf("widgets = %+v", a.Widgets)
	}
	if bars := a.Widgets[0].Buckets; len(bars) != 2 {
		t.Fatalf("in progress by person = %+v", bars)
	}
	builtin := mustEvaluate(t, e, b, Request{Dashboard: builtinSprintsID, Range: RangeSprints3, TimeZone: "UTC"})
	if last := builtin.Widgets[len(builtin.Widgets)-1]; last.ID != "w_2" || last.Value == nil {
		t.Fatalf("the built-in with the proposal: %+v", last)
	}
	drill, err := e.Drill(context.Background(), b, DrillRequest{Request: Request{Dashboard: builtinSprintsID, TimeZone: "UTC"}, Widget: "w_2"})
	if err != nil || drill.Count != 3 {
		t.Fatalf("a proposal's drill: %+v, %v", drill, err)
	}
	if _, err := e.Evaluate(context.Background(), b, Request{Dashboard: builtinWeeksID, TimeZone: "UTC"}); err == nil {
		t.Fatal("a board that plans sprints counted the weeks built-in")
	}
}

// Try counts one widget over the board's default range with its first
// rows and how many there are; a widget that cannot draw its metric, or
// a query that does not run, is refused with the sentence its widget
// would show.
func TestTryCountsOneWidgetOrRefusesIt(t *testing.T) {
	t.Parallel()
	e := evaluator()
	b := teamBoard().board()
	got, err := e.Try(context.Background(), b, Widget{Form: FormTable, Width: 6}, inProgress, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 3 || len(got.Rows) != 3 || got.Rows[0].Title == "" || got.Range.ID != RangeSprints5 || got.View.How.Counts == "" || len(got.Value.Buckets) != 2 {
		t.Fatalf("tried = %+v", got)
	}

	_, err = e.Try(context.Background(), b, Widget{Form: FormLine, Width: 6}, inProgress, "UTC")
	if r, ok := err.(*Refusal); !ok || r.Code != "dashboard_widget_refused" || !strings.Contains(r.Sentence, "draws a line") {
		t.Fatalf("a line by person: %v", err)
	}
	bad := inProgress
	bad.SQL = "SELECT id AS ticket FROM tickets WHERE severity = 'High'"
	_, err = e.Try(context.Background(), b, Widget{Form: FormNumber, Width: 3}, bad, "UTC")
	if r, ok := err.(*Refusal); !ok || r.Code != "dashboard_widget_refused" || !strings.Contains(r.Sentence, "severity") {
		t.Fatalf("a query on a column the copy lacks: %v", err)
	}
}

// runaway is a query that would run for hours: the sort of every
// eight-way pairing of the board's tickets.
const runaway = "SELECT a.id AS ticket, a.assignee AS bucket FROM tickets a, tickets b, tickets c, tickets d, tickets e, tickets f, tickets g, tickets h ORDER BY a.created_at * b.created_at * c.created_at * d.created_at * e.created_at * f.created_at * g.created_at * h.created_at LIMIT 1"

// An evaluator counts under the package's limits of time, and its limit
// for one metric is the one its widgets' queries run under: with no time
// for a metric, a query that would answer at once fails its widget with
// that limit's sentence, and the evaluation answers.
func TestAWidgetsQueryRunsUnderItsEvaluatorsLimit(t *testing.T) {
	t.Parallel()
	if e := NewEvaluator(time.Now); e.deadline != evaluationDeadline || e.metric != metricDeadline {
		t.Fatalf("a new evaluator's limits = %v an evaluation, %v a metric; want %v and %v", e.deadline, e.metric, evaluationDeadline, metricDeadline)
	}
	e := evaluator()
	e.metric = 0
	b := keeping(teamBoard().board())
	b.Own.Proposals = nil
	a := mustEvaluate(t, e, b, Request{Dashboard: "d_1", TimeZone: "UTC"})
	want := "This widget's query ran past its limit of 0s and was stopped. Pick a shorter range, or try again when this computer is less busy."
	if len(a.Widgets) != 1 || a.Widgets[0].Error != want {
		t.Fatalf("the widget = %+v; want the limit's sentence", a.Widgets)
	}
}

// boundProposals gives the evaluations e begins after b's first copy,
// the proposals', d to count in. The dashboard's own evaluation, whose
// time is the machine's, began before that copy and runs unbounded, so
// only the proposals can run out.
func boundProposals(e *Evaluator, b *Board, d time.Duration) {
	fill := b.Fill
	b.Fill = func(ctx context.Context, conn *sql.Conn, relations []string, through string) (store.MirrorExport, bool, error) {
		e.deadline = d
		return fill(ctx, conn, relations, through)
	}
}

// Proposals count after the dashboard's own widgets, in an evaluation of
// their own: a proposal the evaluation's deadline stops, and each after
// it, says so in its own place, and the dashboard's widgets keep their
// numbers. The proposal's query would run for hours, so any deadline
// stops it.
func TestProposalsPastTheDeadlineFailInTheirOwnPlace(t *testing.T) {
	t.Parallel()
	e := evaluator()
	b := keeping(teamBoard().board())
	boundProposals(e, &b, 300*time.Millisecond)
	slow := b.Own.Metrics["w_2"]
	slow.SQL = runaway
	after := b.Own.Metrics["w_2"]
	after.Name = "w_3"
	b.Own.Metrics = maps.Clone(b.Own.Metrics)
	b.Own.Metrics["w_2"], b.Own.Metrics["w_3"] = slow, after
	b.Own.Proposals = append(slices.Clone(b.Own.Proposals), Proposal{Widget: Widget{ID: "w_3", Metric: "w_3", Form: FormNumber, Width: 3}, Thread: "thread-1"})
	a := mustEvaluate(t, e, b, Request{Dashboard: "d_1", TimeZone: "UTC"})
	if len(a.Widgets) != 3 || a.Widgets[0].Error != "" || len(a.Widgets[0].Buckets) != 2 {
		t.Fatalf("the dashboard's widget = %+v", a.Widgets)
	}
	for _, w := range a.Widgets[1:] {
		if !strings.Contains(w.Error, "ran out before this widget was counted") {
			t.Errorf("proposal %s: %+v", w.ID, w)
		}
	}
}

// A count asks the copy for what the plan of its statement reads
// (plan.go): a relation by any form of its name, a ticket's type or
// priority read by name, a USING or NATURAL join's condition or a *
// SQLite reads, and nothing a comment or a * it never reads names; How
// this is counted names relations alone. The store's
// TestADashboardCountCopiesWhatItsQueryReads runs each read on a real
// copy against a copy of everything.
func TestACountAsksForWhatItsQueryReads(t *testing.T) {
	t.Parallel()
	board := newFixture(false, "none").status("3", "In progress", "in_progress").
		ticket(ticket{id: "t1", key: "WEB-1", status: "3", group: "in_progress", created: ago(3)}).board()
	var asked [][]string
	fill := board.Fill
	board.Fill = func(ctx context.Context, conn *sql.Conn, relations []string, through string) (store.MirrorExport, bool, error) {
		asked = append(asked, relations)
		return fill(ctx, conn, relations, through)
	}
	m := Metric{Name: "w_1", Title: "Bugs", Words: []string{"Bugs open now."}, Reduce: ReduceCount, Unit: UnitTickets}
	both := []string{"tickets.type", "tickets.priority"}
	for _, c := range []struct {
		sql       string
		asks, not []string
	}{
		{"SELECT id AS ticket FROM tickets WHERE type = 'Bug'", []string{"tickets.type"}, []string{"tickets.priority", "labels"}},
		{"SELECT id AS ticket FROM tickets WHERE TYPE = 'Bug'", []string{"tickets.type"}, nil},
		{`SELECT id AS ticket FROM tickets WHERE "type" = 'Bug'`, []string{"tickets.type"}, nil},
		{"SELECT id AS ticket FROM tickets WHERE [priority] = 'High'", []string{"tickets.priority"}, []string{"tickets.type"}},
		{"SELECT id AS ticket FROM tickets WHERE `priority` = 'High'", []string{"tickets.priority"}, nil},
		{"SELECT id AS ticket FROM main.tickets WHERE main.tickets.type = 'Bug'", []string{"tickets.type"}, nil},
		{"WITH w(type) AS (VALUES('Bug')) SELECT t.id AS ticket FROM tickets t JOIN w USING(type)", []string{"tickets.type"}, []string{"tickets.priority"}},
		{"WITH w(priority) AS (VALUES('High')) SELECT t.id AS ticket FROM tickets t JOIN w USING (priority)", []string{"tickets.priority"}, nil},
		{"WITH w(type) AS (VALUES('Bug')) SELECT t.id AS ticket FROM tickets t NATURAL JOIN w", []string{"tickets.type"}, []string{"tickets.priority"}},
		{"SELECT a.id AS ticket FROM tickets a NATURAL JOIN tickets b", both, nil},
		{"SELECT id AS ticket FROM (SELECT * FROM tickets)", nil, both},
		{"WITH c AS MATERIALIZED (SELECT * FROM tickets) SELECT id AS ticket FROM c", both, nil},
		{"SELECT id AS ticket FROM tickets WHERE (type, priority) = ('Bug', 'High')", both, nil},
		{"SELECT t.id AS ticket FROM tickets t JOIN labels l ON l.ticket = t.id WHERE l.name = 'bug'", []string{"labels"}, both},
		{"WITH c AS (SELECT id AS ticket FROM tickets) SELECT c.ticket FROM c JOIN labels USING(ticket)", []string{"labels"}, nil},
		{`SELECT t.id AS ticket FROM tickets t JOIN "labels" l ON l.ticket = t.id`, []string{"labels"}, nil},
		{"SELECT t.id AS ticket FROM tickets t JOIN [LABELS] l ON l.ticket = t.id", []string{"labels"}, nil},
		{"SELECT t.id AS ticket FROM tickets t JOIN main.labels l ON l.ticket = t.id", []string{"labels"}, nil},
		{"WITH a AS (WITH b AS (SELECT ticket FROM labels) SELECT ticket FROM b) SELECT ticket AS ticket FROM a", []string{"labels"}, nil},
		{"WITH c AS (SELECT id AS ticket FROM tickets) SELECT c.ticket FROM c JOIN sprint_tickets USING(ticket)", []string{"sprint_tickets"}, nil},
		{"WITH c AS (SELECT id AS ticket FROM tickets) SELECT c.ticket FROM c JOIN changes USING(ticket)", []string{"changes"}, nil},
		{"WITH c AS (SELECT id AS ticket FROM tickets) SELECT c.ticket FROM c JOIN sprint_finished USING(ticket)", []string{"sprint_finished"}, nil},
		{"SELECT id AS ticket FROM tickets WHERE open = 1 -- type, labels and * in a comment\n", nil, []string{"tickets.type", "tickets.priority", "labels"}},
		{"SELECT id AS ticket FROM tickets WHERE status_group = 'in_progress' /* NATURAL */", nil, []string{"tickets.type", "tickets.priority", "labels"}},
	} {
		asked = nil
		m.SQL = c.sql
		got, err := evaluator().Try(context.Background(), board, Widget{Form: FormNumber, Width: 3}, m, "UTC")
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if len(asked) != 1 {
			t.Fatalf("%s: %d fills", c.sql, len(asked))
		}
		for _, want := range c.asks {
			if !slices.Contains(asked[0], want) {
				t.Errorf("%s: asked %v; want %s", c.sql, asked[0], want)
			}
		}
		for _, not := range c.not {
			if slices.Contains(asked[0], not) {
				t.Errorf("%s: asked %v; want no %s", c.sql, asked[0], not)
			}
		}
		if slices.ContainsFunc(got.View.How.Reads, func(r string) bool { return strings.Contains(r, ".") }) {
			t.Errorf("%s: How this is counted reads %v; want relations alone", c.sql, got.View.How.Reads)
		}
	}
	asked = nil
	mustEvaluate(t, evaluator(), board, Request{Dashboard: builtinWeeksID, TimeZone: "UTC"})
	if slices.ContainsFunc(asked[0], func(r string) bool { return slices.Contains(store.MirrorExportColumns, r) || r == "labels" }) {
		t.Errorf("the built-in dashboard asked %v; want no type, priority or labels", asked[0])
	}
}

// The proposals count on a copy of the board of their own, after the
// dashboard's is closed: a proposal whose copy reads what the dashboard
// does not, and reaches the deadline copying it, says so in its own
// place, and the dashboard's widgets keep their numbers. On the bubble's
// clock a deadline ends only once everything waits, which is the copy.
func TestAProposalsCopyPastTheDeadlineLeavesTheDashboardWhole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := evaluator()
		e.deadline = evaluationDeadline
		b := keeping(teamBoard().board())
		history := b.Own.Metrics["w_2"]
		history.SQL, history.Bucket = "SELECT ticket AS ticket FROM changes", ""
		b.Own.Metrics = maps.Clone(b.Own.Metrics)
		b.Own.Metrics["w_2"] = history
		fill := b.Fill
		held := -1
		b.Fill = func(ctx context.Context, conn *sql.Conn, relations []string, through string) (store.MirrorExport, bool, error) {
			if slices.Contains(relations, "changes") {
				held = len(e.slots)
				<-ctx.Done()
				return store.MirrorExport{}, false, ctx.Err()
			}
			return fill(ctx, conn, relations, through)
		}
		a := mustEvaluate(t, e, b, Request{Dashboard: "d_1", TimeZone: "UTC"})
		if len(a.Widgets) != 2 || a.Widgets[0].Error != "" || len(a.Widgets[0].Buckets) != 2 {
			t.Fatalf("the dashboard's widget = %+v", a.Widgets)
		}
		if !strings.Contains(a.Widgets[1].Error, "ran out before this widget was counted") {
			t.Errorf("the proposal: %+v", a.Widgets[1])
		}
		if held != 1 {
			t.Errorf("the proposals' copy was made holding %d counting slots, not its own one", held)
		}
	})
}

// An evaluation whose deadline ends before its board is copied, while its
// read is planned or its copy opened, is refused as too slow, as one the
// deadline ends later is, for a built-in dashboard and a kept one; and
// the proposals of a dashboard that was counted, whose own evaluation the
// deadline ends there, say they ran out.
func TestADeadlineBeforeTheCopyIsToldAsTooSlow(t *testing.T) {
	t.Parallel()
	b := keeping(teamBoard().board())
	for _, dashboard := range []string{builtinSprintsID, "d_1"} {
		e := evaluator()
		e.deadline = 0
		_, err := e.Evaluate(context.Background(), b, Request{Dashboard: dashboard, TimeZone: "UTC"})
		if r, ok := errors.AsType[*Refusal](err); !ok || r.Code != "dashboard_too_slow" {
			t.Errorf("%s with no time to count: %v; want the too-slow refusal", dashboard, err)
		}
	}
	e := evaluator()
	boundProposals(e, &b, 0)
	a := mustEvaluate(t, e, b, Request{Dashboard: "d_1", TimeZone: "UTC"})
	if len(a.Widgets) != 2 || a.Widgets[0].Error != "" || a.Widgets[1].Error != outOfTime.Sentence {
		t.Fatalf("the dashboard and its proposal = %+v; want the dashboard counted and the proposal out of time", a.Widgets)
	}
}

// A board that left the list while the deadline ended is told as gone,
// not as too slow: a refusal says its own reason.
func TestABoardGoneAtTheDeadlineIsToldAsGone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := evaluator()
		e.deadline = evaluationDeadline
		b := keeping(teamBoard().board())
		b.Fill = func(ctx context.Context, _ *sql.Conn, _ []string, _ string) (store.MirrorExport, bool, error) {
			<-ctx.Done()
			return store.MirrorExport{}, false, nil
		}
		_, err := e.Evaluate(context.Background(), b, Request{Dashboard: "d_1", TimeZone: "UTC"})
		if r, ok := errors.AsType[*Refusal](err); !ok || r.Code != "dashboard_board_gone" {
			t.Fatalf("a board gone at the deadline: %v; want the board-gone refusal", err)
		}
	})
}

// The list of dashboards and proposals counts nothing, so it answers
// while every count this computer allows is out; How this is counted
// names the board's estimates as a count does. On the bubble's clock the
// context ends only once everything waits, which a wait for a slot
// would.
func TestTheListAnswersWhileEveryCountIsOut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := evaluator()
		for range maxEvaluations {
			e.slots <- struct{}{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), busyWait/4)
		defer cancel()
		b := keeping(teamBoard().board())
		list, err := e.Dashboards(ctx, Kind{PlansSprints: true, Epics: true}, store.MirrorEstimateTime, b.Own)
		if err != nil || len(list.Dashboards) != 2 || len(list.Proposals) != 1 {
			t.Fatalf("the list with every count out: %+v, %v", list, err)
		}
		if !slices.ContainsFunc(list.Dashboards[0].Widgets, func(w WidgetView) bool { return strings.Contains(w.How.Counts, "estimated hours") }) {
			t.Errorf("a time board's built-in does not count estimated hours: %+v", list.Dashboards[0].Widgets)
		}
	})
}

// A tried widget says the unit its numbers are in: a count's tickets, a
// time board's estimates in seconds, as the copy holds them.
func TestTrySaysTheUnitOfItsNumbers(t *testing.T) {
	t.Parallel()
	board := newFixture(false, "time").status("3", "In progress", "in_progress").
		ticket(ticket{id: "t1", key: "WEB-1", status: "3", group: "in_progress", points: "7200", created: ago(3)}).board()
	sum := Metric{Name: "w_1", Title: "Estimated", Words: []string{"Estimates of tickets open now."},
		SQL: "SELECT id AS ticket, points AS value FROM tickets WHERE open = 1", Reduce: ReduceSum, Unit: UnitEstimate}
	count := sum
	count.Title, count.Reduce = "Open", ReduceCount
	for _, c := range []struct {
		m    Metric
		unit string
		view Unit
	}{{sum, "seconds", UnitEstimate}, {count, "tickets", UnitTickets}} {
		got, err := evaluator().Try(context.Background(), board, Widget{Form: FormNumber, Width: 3}, c.m, "UTC")
		if err != nil {
			t.Fatal(err)
		}
		if got.Unit != c.unit || got.View.Unit != c.view {
			t.Errorf("%s: unit %q, the view's %q; want %q and %q", c.m.Title, got.Unit, got.View.Unit, c.unit, c.view)
		}
		// The screen draws a widget and its drill in the unit they publish.
		b := board
		b.Own = Own{Proposals: []Proposal{{Widget: Widget{ID: "w_1", Metric: "w_1", Form: FormNumber, Width: 3}}}, Metrics: map[string]Metric{"w_1": c.m}}
		drill, err := evaluator().Drill(context.Background(), b, DrillRequest{Request: Request{Dashboard: builtinWeeksID, TimeZone: "UTC"}, Widget: "w_1"})
		if err != nil {
			t.Fatal(err)
		}
		if drill.Unit != c.view {
			t.Errorf("%s: the drill's unit %q; want %q", c.m.Title, drill.Unit, c.view)
		}
	}
}

// The rules name every widget field, the contract's columns, and every
// relation a query reads with what its columns hold.
func TestRulesNameTheFieldsAndTheRelations(t *testing.T) {
	t.Parallel()
	rules := Rules()
	for _, want := range []string{"title;", "words", "sql;", "reduce:", "unit:", "good:", "bucket:", "series:", "form:", "width:",
		"ticket (required", "CREATE TABLE main.tickets(", "-- status_group:", "-- type:", "use labels", "no order",
		"CREATE TABLE main.labels(", "an unnamed one by its ID", "one per bucket for a ticket in several", "A count stops at 1s", "a row counts toward them only if a widget reads it", "an event's if it falls in a period shown or compared with", "in that period's sprint", "if its ticket's life meets one", "time estimates in seconds",
		"until (makes the row a state", "day (the active sprint's working days", "CREATE TABLE main.status_intervals(", "CREATE TABLE main.sprint_intervals(",
		"the status then is not known", "180 days ago", "unless done, canceled or left_out",
		"CREATE TABLE main.credit(", "share (for unit estimate", "shows on every person's page", "heading (a drill heading"} {
		if !strings.Contains(rules, want) {
			t.Errorf("the rules lack %q", want)
		}
	}
	t.Logf("rules: %d bytes", len(rules))
}

// A widget of the estimate counts each counted row as one ticket where the
// board counts tickets, whatever value its query gave the row, and a row
// it did not count stays uncounted; on a points board it adds the values.
// Of three tickets valued 2.5, 2.5 and NULL: 5 points, or 2 tickets, with
// one not counted either way.
func TestAnEstimateWidgetCountsTicketsWhereTheBoardCountsTickets(t *testing.T) {
	t.Parallel()
	m := Metric{Name: "w_1", Title: "Estimate", Words: []string{"The estimate of the tickets."}, Reduce: ReduceSum, Unit: UnitEstimate,
		SQL: "SELECT id AS ticket, iif(key = 'WEB-3', NULL, 2.5) AS value FROM tickets"}
	for estimates, want := range map[string]string{"points": "5, 1 not counted", "none": "2, 1 not counted"} {
		f := newFixture(false, estimates).status("3", "In progress", "in_progress")
		for i := 1; i <= 3; i++ {
			f.ticket(ticket{id: fmt.Sprintf("t%d", i), key: fmt.Sprintf("WEB-%d", i), status: "3", group: "in_progress", created: ago(3)})
		}
		got, err := evaluator().Try(context.Background(), f.board(), Widget{Form: FormNumber, Width: 3}, m, "UTC")
		if err != nil {
			t.Fatal(err)
		}
		if num(got.Value.Value) != want {
			t.Errorf("on a board whose estimates are %s: %s; want %s", estimates, num(got.Value.Value), want)
		}
	}
}

// A board's summary row counts the widgets it names, the built-in's and
// the project's own, in its order, each once, without one the board no
// longer has and without the proposals; only the built-in names it. A
// drill of a pinned widget answers every ticket of its rows when asked
// for their IDs, and no page.
func TestARowCountsTheWidgetsItNames(t *testing.T) {
	t.Parallel()
	e := evaluator()
	b := keeping(teamBoard().board())
	// A metric that counts each ticket in progress twice, once a row.
	twice := inProgress
	twice.Name, twice.Bucket = "w_3", ""
	twice.SQL = "SELECT id AS ticket FROM tickets WHERE status_group = 'in_progress' UNION ALL SELECT id FROM tickets WHERE status_group = 'in_progress'"
	b.Own.Metrics["w_3"] = twice
	b.Own.Dashboards = append(b.Own.Dashboards, Dashboard{ID: "d_2", Title: "Twice", Widgets: []Widget{{ID: "w_3", Metric: "w_3", Form: FormNumber, Width: 3}}})
	row := Request{Dashboard: builtinSprintsID, TimeZone: "UTC", Widgets: []string{"w_1", "stuck", "gone", "stuck"}}
	a := mustEvaluate(t, e, b, row)
	if len(a.Widgets) != 2 || a.Widgets[0].ID != "w_1" || a.Widgets[1].ID != "stuck" {
		t.Fatalf("row widgets = %+v", a.Widgets)
	}
	whole := mustEvaluate(t, e, b, Request{Dashboard: builtinSprintsID, TimeZone: "UTC"})
	if got, want := num(a.Widgets[1].Value), num(widgetOf(t, whole, "stuck").Value); got != want {
		t.Fatalf("stuck on the row = %s, on the dashboard %s", got, want)
	}
	if _, err := e.Evaluate(context.Background(), b, Request{Dashboard: "d_1", TimeZone: "UTC", Widgets: []string{"w_1"}}); func() bool { r, ok := err.(*Refusal); return !ok || r.Code != "dashboard_request_invalid" }() {
		t.Fatalf("a row on an own dashboard = %v; want dashboard_request_invalid", err)
	}

	for _, c := range []struct {
		widget string
		want   int
	}{{"w_1", 3}, {"stuck", 2}, {"w_3", 3}} {
		tile := row
		tile.Widgets = []string{c.widget}
		d, err := e.Drill(context.Background(), b, DrillRequest{Request: tile, Widget: c.widget, IDs: true})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := e.Drill(context.Background(), b, DrillRequest{Request: tile, Widget: c.widget})
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, r := range rows.Rows {
			if !slices.Contains(want, r.ID) {
				want = append(want, r.ID)
			}
		}
		if len(d.Rows) != 0 || !slices.Equal(d.IDs, want) || len(d.IDs) != c.want || d.Tickets != c.want {
			t.Fatalf("%s's IDs = %v with %d rows; want %v, no rows", c.widget, d.IDs, len(d.Rows), want)
		}
	}
}

// A count past maxEvaluations waits busyWait for a turn and is refused as
// busy, its board never copied; one whose caller leaves while it waits
// ends with its context's error at once; and a turn given back is taken.
// On the bubble's clock, busyWait passes only while the count waits.
func TestACountPastTheLimitWaitsThenIsRefusedAsBusy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := evaluator()
		for range maxEvaluations {
			e.slots <- struct{}{}
		}
		b := teamBoard().board()
		fill, copies := b.Fill, 0
		b.Fill = func(ctx context.Context, conn *sql.Conn, relations []string, through string) (store.MirrorExport, bool, error) {
			copies++
			return fill(ctx, conn, relations, through)
		}
		start := time.Now()
		_, err := e.Evaluate(context.Background(), b, utcSprints3)
		if r, ok := errors.AsType[*Refusal](err); !ok || r.Code != "dashboard_busy" || time.Since(start) != busyWait || copies != 0 {
			t.Fatalf("a count with every turn out = %v after %v, %d copies; want the busy refusal after %v and none", err, time.Since(start), copies, busyWait)
		}
		ctx, cancel := context.WithCancel(context.Background())
		left := make(chan error)
		go func() {
			_, err := e.Evaluate(ctx, b, utcSprints3)
			left <- err
		}()
		synctest.Wait()
		start = time.Now()
		cancel()
		if err := <-left; !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
			t.Fatalf("a waiting count whose caller left = %v after %v; want context.Canceled at once", err, time.Since(start))
		}
		<-e.slots
		mustEvaluate(t, e, b, utcSprints3)
		if copies != 1 || len(e.slots) != maxEvaluations-1 {
			t.Fatalf("a count after a turn was given back: %d copies, %d turns held; want 1 and %d", copies, len(e.slots), maxEvaluations-1)
		}
	})
}

// A caller that leaves while a metric counts, the dashboard's or a
// proposal's, ends the call with its context's error, not an answer or a
// widget's failure; the evaluator gives back its turn and the session's
// sink, and answers the next call. The metric never ends by itself, so
// the cancel lands in its run, which the test waits to see on the
// goroutines' stacks. Not parallel: it reads the sink registry and the
// stacks, which parallel tests' sessions fill.
func TestACallerLeavingMidCountEndsTheCall(t *testing.T) {
	// Twelve copies of the board's ten tickets joined: 10^12 rows to read.
	endless, never := "SELECT t0.id AS ticket, t0.assignee AS bucket FROM tickets t0", "t0.id"
	for i := 1; i < 12; i++ {
		endless += fmt.Sprintf(", tickets t%d", i)
		never += fmt.Sprintf(" || t%d.id", i)
	}
	endless += " WHERE " + never + " = ''"
	for _, c := range []struct {
		name, metric string
		// fills is the copies filled before the endless count's.
		fills int
	}{{"the dashboard's", "w_1", 0}, {"a proposal's", "w_2", 1}} {
		t.Run(c.name, func(t *testing.T) {
			e := evaluator()
			b := keeping(teamBoard().board())
			m := b.Own.Metrics[c.metric]
			m.SQL = endless
			b.Own.Metrics = maps.Clone(b.Own.Metrics)
			b.Own.Metrics[c.metric] = m
			fill := b.Fill
			filled := make(chan struct{}, 2)
			b.Fill = func(ctx context.Context, conn *sql.Conn, relations []string, through string) (store.MirrorExport, bool, error) {
				filled <- struct{}{}
				return fill(ctx, conn, relations, through)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := e.Evaluate(ctx, b, Request{Dashboard: "d_1", TimeZone: "UTC"})
				done <- err
			}()
			for range c.fills + 1 {
				<-filled
			}
			waitfor.Until(t, "the endless metric to run", func() bool {
				buf := make([]byte, 1<<20)
				return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "trackerdash.(*session).run(")
			})
			cancel()
			err := <-done
			_, isMetric := errors.AsType[*MetricError](err)
			if _, refused := errors.AsType[*Refusal](err); refused || isMetric || !errors.Is(err, context.Canceled) {
				t.Fatalf("a call whose caller left mid-count = %v; want context.Canceled", err)
			}
			if len(e.slots) != 0 || sinksHeld() != 0 {
				t.Fatalf("%d turns and %d sinks held after the caller left", len(e.slots), sinksHeld())
			}
			a := mustEvaluate(t, e, keeping(teamBoard().board()), Request{Dashboard: "d_1", TimeZone: "UTC"})
			if len(a.Widgets) != 2 || a.Widgets[0].Error != "" || a.Widgets[1].Error != "" {
				t.Fatalf("the call after: %+v", a.Widgets)
			}
		})
	}
}

// One evaluator answers many callers at once from its first call:
// counts of two kinds of board in two zones, drills, tries and lists,
// each as another evaluator answers it alone, and callers that left with
// their context's error; every turn and session is given back and each
// kind's reads are kept. In a bubble,
// so a call waiting for a turn waits on the bubble's clock, which moves
// only once every call waits. Not parallel: it reads the sink registry,
// which parallel tests' sessions fill.
func TestOneEvaluatorCountsConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		epics := keeping(teamBoard().board())
		plain := epics
		plain.Epics = false
		york := utcSprints3
		york.TimeZone = "America/New_York"
		calls := []func(context.Context, *Evaluator) (any, error){
			func(ctx context.Context, e *Evaluator) (any, error) { return e.Evaluate(ctx, epics, utcSprints3) },
			func(ctx context.Context, e *Evaluator) (any, error) { return e.Evaluate(ctx, plain, york) },
			func(ctx context.Context, e *Evaluator) (any, error) {
				return e.Drill(ctx, epics, DrillRequest{Request: york, Widget: "stuck_list"})
			},
			func(ctx context.Context, e *Evaluator) (any, error) {
				return e.Try(ctx, plain, Widget{Form: FormTable, Width: 6}, inProgress, "UTC")
			},
			func(ctx context.Context, e *Evaluator) (any, error) {
				return e.Dashboards(ctx, Kind{PlansSprints: true, Epics: true}, store.MirrorEstimatePoints, epics.Own)
			},
		}
		alone, e := make([]any, len(calls)), evaluator()
		for i, call := range calls {
			var err error
			if alone[i], err = call(context.Background(), evaluator()); err != nil {
				t.Fatalf("call %d alone: %v", i, err)
			}
		}
		left, leave := context.WithCancel(context.Background())
		leave()
		var wg sync.WaitGroup
		for i := range 4 * len(calls) {
			wg.Go(func() {
				call := i % len(calls)
				if i%4 == 3 {
					if _, err := calls[call](left, e); !errors.Is(err, context.Canceled) {
						t.Errorf("call %d (%d) whose caller left = %v; want context.Canceled", i, call, err)
					}
					return
				}
				got, err := calls[call](context.Background(), e)
				if err != nil || !reflect.DeepEqual(got, alone[call]) {
					t.Errorf("call %d (%d) at once = %v; want its answer alone", i, call, err)
				}
			})
		}
		wg.Wait()
		sinks := sinksHeld()
		e.readsMu.Lock()
		kinds := len(e.reads)
		e.readsMu.Unlock()
		if len(e.slots) != 0 || sinks != 0 || kinds != 2 {
			t.Fatalf("%d turns and %d sinks held, reads kept for %d kinds; want none, none and 2", len(e.slots), sinks, kinds)
		}
	})
}
