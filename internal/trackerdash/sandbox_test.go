package trackerdash

import (
	"context"
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/store"

	sqlite "modernc.org/sqlite"
)

// sealed is a session filled with teamBoard and 3,000 changes, gated,
// closed when the test ends.
func sealed(t *testing.T) *session {
	t.Helper()
	s := sealedOpen(t)
	t.Cleanup(func() {
		if err := s.close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

// sealedOpen is sealed's session, which the caller closes.
func sealedOpen(t *testing.T) *session {
	t.Helper()
	f := teamBoard().exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000)
		INSERT INTO changes SELECT 't1', 'status', i, i, NULL, '1', '3', NULL, NULL FROM n`)
	s, _, err := openFilled(context.Background(), time.UTC, f.fill(), nil, "2026-11-25")
	if err != nil {
		t.Fatal(err)
	}
	// The copy holds every relation; what metricOf's metric reads of it is
	// read from its plan on an empty session, which these tests do not do.
	s.asked = map[string]asks{"probe": {}}
	return s
}

func metricOf(sql string) Metric {
	return Metric{Name: "probe", Title: "Probe", Words: []string{"A probe."}, SQL: sql, Reduce: ReduceCount, Unit: UnitTickets}
}

func runSQL(s *session, m Metric) ([]contribution, error) {
	p, err := s.prepare(context.Background(), m)
	if err != nil {
		return nil, err
	}
	return s.run(context.Background(), p, ms(testNow), 0, "points", kept{})
}

// A metric's SQL reads the board's relations and calls the allowed
// functions, and nothing else: each hostile query fails with the sentence
// of what it tried, and the connection still answers afterwards.
func TestHostileQueriesAreRefused(t *testing.T) {
	t.Parallel()
	s := sealed(t)
	for _, c := range []struct{ sql, want string }{
		{`ATTACH 'file::memory:' AS x`, "attaches or detaches a database"},
		{`SELECT name AS ticket FROM sqlite_schema`, "reads sqlite_master, which is not one of the board's relations"},
		{`SELECT name AS ticket FROM temp.sqlite_master`, "reads temp.sqlite_temp_master, outside the board's relations"},
		{`SELECT name AS ticket FROM pragma_table_info('tickets')`, "which a metric may not do"},
		{`PRAGMA query_only = 0`, "runs PRAGMA query_only"},
		{`SELECT name AS ticket FROM pragma_database_list`, "which a metric may not do"},
		{`WITH RECURSIVE x(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM x) SELECT n AS ticket FROM x`, "is recursive"},
		{`SELECT random() AS ticket`, "calls random()"},
		{`SELECT randomblob(8) AS ticket`, "calls randomblob()"},
		{`SELECT date('now') AS ticket`, "calls date()"},
		{`SELECT load_extension('x') AS ticket`, "calls load_extension()"},
		{`SELECT json('{}') AS ticket`, "calls json()"},
		{`SELECT bounded_rows(1) AS ticket`, "calls bounded_rows()"},
		{`SELECT trim(key, 'W') AS ticket FROM tickets`, "calls trim()"},
		{`SELECT ltrim(key) AS ticket FROM tickets`, "calls ltrim()"},
		{`SELECT rtrim(key, '0') AS ticket FROM tickets`, "calls rtrim()"},
		{`INSERT INTO people VALUES ('x', 'y')`, "writes people"},
		{`DELETE FROM tickets`, "writes tickets"},
		{`BEGIN`, "opens or ends a transaction"},
		{`SELECT 1 AS ticket; DELETE FROM tickets`, "holds more than one statement"},
		{`SELECT 1 AS ticket) SELECT 1 --`, "closes a parenthesis it never opened"},
		{`SELECT (1 AS ticket`, "leaves a parenthesis open"},
		{`SELECT 1 AS ticket /*`, "has a comment that is never closed"},
		{`SELECT 'x AS ticket`, "is never closed"},
		{`SELECT id FROM tickets`, `returns a column named "id"`},
		{`SELECT key AS note FROM tickets`, "returns no ticket column"},
		{`SELECT printf('%.*c', 100000, 'x') AS ticket`, "passed one of the limits on a metric"},
		{`SELECT id AS ticket, key AS value FROM tickets`, "column value holds text"},
		{`SELECT a.ticket AS ticket FROM changes a, changes b LIMIT 30000`, "more than 20000 rows, its limit"},
		{`SELECT a.ticket AS ticket, printf('%.*c', 60000, 'x') AS person FROM changes a`, "passed 4 MiB"},
		{`SELECT ?4 AS ticket`, "failed"},
		{`SELECT 'WEB-999' AS ticket`, `returned ticket "WEB-999", which is not one of this board's tickets`},
		{`SELECT id AS ticket, 'Doing' AS series FROM tickets`, "names no series, so its query returns no series column"},
		{`SELECT id AS ticket, 1e308 * 10 AS value FROM tickets`, `ticket "t1"'s value is +Inf, past 1e+12 either way`},
		{`SELECT id AS ticket, -2e12 AS value FROM tickets`, `ticket "t1"'s value is -2e+12, past 1e+12 either way`},
		{`SELECT id AS ticket, -1 AS at FROM tickets`, `ticket "t1"'s at is -1, not an instant in milliseconds from 1970 to 2286`},
	} {
		_, err := runSQL(s, metricOf(c.sql))
		var me *MetricError
		if !errors.As(err, &me) || !strings.Contains(me.Sentence, c.want) {
			t.Errorf("%s: %v; want a sentence with %q", c.sql, err, c.want)
		}
	}
	rows, err := runSQL(s, metricOf(`SELECT id AS ticket FROM tickets`))
	if err != nil || len(rows) != 10 {
		t.Fatalf("after the refusals: %d rows, %v", len(rows), err)
	}
}

// A row's series is one the metric declares, and the sentence says which
// it returned and which the metric names.
func TestRowsNameDeclaredSeries(t *testing.T) {
	t.Parallel()
	s := sealed(t)
	m := Metric{Name: "probe", Title: "Probe", Words: []string{"A probe."}, Reduce: ReduceCount, Unit: UnitTickets,
		Series: []string{"To do", "Doing"}, SQL: `SELECT id AS ticket, iif(id = 't1', 'Doing', 'Blocked') AS series FROM tickets`}
	_, err := runSQL(s, m)
	var me *MetricError
	if !errors.As(err, &me) || !strings.Contains(me.Sentence, `returned series "Blocked", which its metric does not name (it names To do, Doing)`) {
		t.Fatalf("an undeclared series: %v", err)
	}
	m.SQL = `SELECT id AS ticket, iif(id = 't1', 'Doing', 'To do') AS series FROM tickets`
	if rows, err := runSQL(s, m); err != nil || len(rows) != 10 {
		t.Fatalf("declared series: %d rows, %v", len(rows), err)
	}
}

// A query that runs past its deadline is interrupted inside SQLite's
// first step and fails with the limit's sentence: the sort of 27 billion
// rows would otherwise run for hours, so the deadline's error is the
// proof, and the test takes no reading of the clock.
func TestRunawayQueryStopsAtItsDeadline(t *testing.T) {
	t.Parallel()
	s := sealed(t)
	_, err := runSQL(s, metricOf(`SELECT a.ticket AS ticket FROM changes a, changes b, changes c ORDER BY a.at * b.at * c.at LIMIT 1`))
	var me *MetricError
	if !errors.As(err, &me) || !me.Limit || !strings.Contains(me.Sentence, "ran past its limit of 1s") {
		t.Fatalf("runaway query: %v", err)
	}
}

// A metric's deadline began at its prepare: the prepare records the time
// it took (within the call's), and a prepare that took the whole deadline
// leaves the run none, so a query that answers at once fails with the
// limit's sentence.
func TestTheDeadlineCountsThePrepare(t *testing.T) {
	t.Parallel()
	s := sealed(t)
	start := time.Now()
	p, err := s.prepare(context.Background(), metricOf(`SELECT id AS ticket FROM tickets`))
	call := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if p.took <= 0 || p.took > call {
		t.Fatalf("the prepare recorded %v of a call of %v; want the time it took", p.took, call)
	}
	if rows, err := s.run(context.Background(), p, ms(testNow), 0, "points", kept{}); err != nil || len(rows) != 10 {
		t.Fatalf("the query after its own prepare: %d rows, %v", len(rows), err)
	}
	p.took = metricDeadline
	_, err = s.run(context.Background(), p, ms(testNow), 0, "points", kept{})
	var me *MetricError
	if !errors.As(err, &me) || !me.Limit {
		t.Fatalf("the query after a prepare that took the whole deadline: %v; want the limit's sentence", err)
	}
}

// A LIKE or GLOB pattern past 256 bytes is refused, so one call, which
// SQLite cannot interrupt, stays short: 256 bytes against a 60,000-byte
// subject finishes inside the deadline, which a call past it would meet
// as the deadline's error at the statement's next step.
func TestLikePatternsAreBounded(t *testing.T) {
	t.Parallel()
	s := sealed(t)
	for _, op := range []string{"LIKE '%' || printf('%.*c', 30000, 'a') || 'b'", "GLOB '*' || printf('%.*c', 30000, 'a') || 'b'"} {
		_, err := runSQL(s, metricOf(`SELECT 't1' AS ticket WHERE printf('%.*c', 60000, 'a') `+op))
		var me *MetricError
		if !errors.As(err, &me) || !me.Limit || !strings.Contains(me.Sentence, "passed one of the limits") {
			t.Errorf("a 30,000-byte pattern (%.4s): %v; want the limits sentence", op, err)
		}
	}
	rows, err := runSQL(s, metricOf(`SELECT 't1' AS ticket WHERE printf('%.*c', 60000, 'a') LIKE '%' || printf('%.*c', 250, 'a') || 'b'`))
	if err != nil || len(rows) != 0 {
		t.Fatalf("a 252-byte pattern: %d rows, %v", len(rows), err)
	}
}

// The gate fails closed: a fill that leaves another database attached
// fails the evaluation with the gate's refusal and no answer, its session
// closed and its slot given back; a fill whose detach failed fails with
// that error.
func TestGateRefusesAConnectionHoldingAnotherDatabase(t *testing.T) {
	t.Parallel()
	f := teamBoard()
	leaky := func(ctx context.Context, conn *sql.Conn, _ []string, _ string) (store.MirrorExport, bool, error) {
		export, ok, err := f.fill()(ctx, conn, nil, "2026-11-25")
		if err != nil {
			return export, ok, err
		}
		if _, err := conn.ExecContext(ctx, `ATTACH 'file::memory:' AS mirror_file`); err != nil {
			return export, ok, err
		}
		_, err = conn.ExecContext(ctx, `CREATE TABLE mirror_file.leak(x); INSERT INTO mirror_file.leak VALUES (1)`)
		return export, ok, err
	}
	e := evaluator()
	_, err := e.Evaluate(context.Background(), Board{Fill: leaky, Epics: true}, utcSprints3)
	var r *Refusal
	if !errors.As(err, &r) || r.Code != "dashboard_unsealed" || !strings.Contains(err.Error(), `still holds database "mirror_file"`) {
		t.Fatalf("evaluate with a database left attached = %v; want the gate's refusal", err)
	}
	failing := func(context.Context, *sql.Conn, []string, string) (store.MirrorExport, bool, error) {
		return store.MirrorExport{}, false, errors.New("store: detach the database after exporting board 10: busy")
	}
	if _, err := e.Evaluate(context.Background(), Board{Fill: failing}, utcSprints3); err == nil || !strings.Contains(err.Error(), "detach") {
		t.Fatalf("evaluate after a failed detach = %v; want its error", err)
	}
	// Both sessions closed: the slots are free for two evaluations at once.
	if len(e.slots) != 0 {
		t.Fatalf("%d slots held after the refusals", len(e.slots))
	}
}

// The gate's seals hold beneath the authorizer on a filled session and
// an empty one alike: with it taken off, an ATTACH passes the
// attached-database limit of 0, a write meets query_only, and every
// lowered limit reads back as set.
func TestGateSealsHoldWithoutTheAuthorizer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	empty, err := openEmpty(ctx, store.MirrorExportSchema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := empty.close(); err != nil {
			t.Error(err)
		}
	})
	for name, s := range map[string]*session{"filled": sealed(t), "empty": empty} {
		err := s.conn.Raw(func(dc any) error {
			return dc.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.conn.ExecContext(ctx, `ATTACH 'file::memory:' AS x`); err == nil || !strings.Contains(err.Error(), "too many attached databases") {
			t.Errorf("%s: ATTACH without the authorizer = %v; want the attached-database limit's refusal", name, err)
		}
		if _, err := s.conn.ExecContext(ctx, `INSERT INTO people VALUES ('x', 'y')`); err == nil || !strings.Contains(err.Error(), "readonly") {
			t.Errorf("%s: INSERT without the authorizer = %v; want query_only's refusal", name, err)
		}
		for _, l := range limits {
			if n, err := sqlite.Limit(s.conn, l.id, -1); err != nil || n != l.value {
				t.Errorf("%s: limit %s = %d, %v; want %d", name, l.name, n, err, l.value)
			}
		}
	}
}

// oneStatement cuts a trailing semicolon and keeps semicolons, quotes and
// parentheses inside strings, quoted names and comments.
func TestOneStatementReadsStringsAndComments(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"SELECT 1 AS ticket;":                       "SELECT 1 AS ticket",
		"SELECT 1 AS ticket; -- done\n":             "SELECT 1 AS ticket",
		"SELECT ');(' AS ticket":                    "SELECT ');(' AS ticket",
		`SELECT 1 AS "ti)ck;et"`:                    `SELECT 1 AS "ti)ck;et"`,
		"SELECT 1 AS [a;)] -- ) ;\n":                "SELECT 1 AS [a;)] -- ) ;\n",
		"SELECT /* ) ; */ 1 AS ticket":              "SELECT /* ) ; */ 1 AS ticket",
		"SELECT 'it''s' AS ticket":                  "SELECT 'it''s' AS ticket",
		"SELECT (SELECT 1) AS ticket /* end */ ;  ": "SELECT (SELECT 1) AS ticket /* end */ ",
	} {
		got, err := oneStatement(in)
		if err != nil || got != want {
			t.Errorf("oneStatement(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// The functions a session uses are registered once per zone and outlive
// no session's state: across opens, counts, failed fills, refused gates
// and closes in two zones, each zone's driver registered its five
// functions once and no session's sink is left in the registry. A key
// that names no open session fails the statement that uses it. Not
// parallel: it reads the registry, which parallel tests' sessions fill.
func TestSessionsLeaveNoRegistrationBehind(t *testing.T) {
	ctx := context.Background()
	york, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	e := evaluator()
	failing := func(context.Context, *sql.Conn, []string, string) (store.MirrorExport, bool, error) {
		return store.MirrorExport{}, false, errors.New("the fill failed")
	}
	unsealed := func(ctx context.Context, conn *sql.Conn, _ []string, _ string) (store.MirrorExport, bool, error) {
		export, ok, err := teamBoard().fill()(ctx, conn, nil, "2026-11-25")
		if err == nil {
			_, err = conn.ExecContext(ctx, `ATTACH 'file::memory:' AS left_open`)
		}
		return export, ok, err
	}
	for i := range 50 {
		zone := []string{"UTC", "America/New_York"}[i%2]
		if _, err := e.Evaluate(ctx, teamBoard().board(), Request{Dashboard: builtinSprintsID, Range: RangeSprints3, TimeZone: zone}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Evaluate(ctx, Board{Fill: failing}, utcSprints3); err == nil {
			t.Fatal("an evaluation whose fill failed answered")
		}
		if _, err := e.Evaluate(ctx, Board{Fill: unsealed}, utcSprints3); err == nil {
			t.Fatal("an evaluation whose gate refused answered")
		}
		if _, err := e.Drill(ctx, teamBoard().board(), DrillRequest{Request: utcSprints3, Widget: "stuck_list"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Dashboards(ctx, Kind{PlansSprints: true}, store.MirrorEstimatePoints, Own{}); err != nil {
			t.Fatal(err)
		}
	}
	s, err := open(ctx, york, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	zoneDrivers.mu.Lock()
	zones, registrations := len(zoneDrivers.m), zoneDrivers.registrations
	_, hasUTC := zoneDrivers.m["UTC"]
	_, hasYork := zoneDrivers.m["America/New_York"]
	zoneDrivers.mu.Unlock()
	if !hasUTC || !hasYork || registrations != 5*zones {
		t.Errorf("%d registrations over %d zone drivers (UTC %v, New York %v); want 5 a zone", registrations, zones, hasUTC, hasYork)
	}
	if left := sinksHeld(); left != 0 {
		t.Errorf("%d session sinks left in the registry after every session closed", left)
	}
	// A statement naming a key no open session holds fails, even as the
	// wrapper, the one statement the authorizer lets call bounded_rows.
	s, err = open(ctx, time.UTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.close(); err != nil {
			t.Error(err)
		}
	}()
	s.setWrapping(true)
	var n int64
	err = s.query(ctx, `SELECT bounded_rows('0123456789abcdef0123456789abcdef', 't1')`, func(scan func(...any) error) error { return scan(&n) })
	s.setWrapping(false)
	if err == nil || !strings.Contains(err.Error(), "names no open dashboard session") {
		t.Errorf("bounded_rows under a key no session holds = %d, %v", n, err)
	}
}

// A process holds at most maxZoneDrivers zones' drivers, one a zone name
// as the count spells it: Europe/Paris, Europe/./Paris and Europe//Paris
// are three. A count that names one more is refused, saying that
// restarting the app clears it, and a name already held still counts.
// Not parallel: it fills the registry, and takes out what it added.
func TestZoneDriversStopAtTheirBound(t *testing.T) {
	ctx := context.Background()
	zoneDrivers.mu.Lock()
	before, registered := map[string]bool{}, zoneDrivers.registrations
	for name := range zoneDrivers.m {
		before[name] = true
	}
	zoneDrivers.mu.Unlock()
	t.Cleanup(func() {
		zoneDrivers.mu.Lock()
		defer zoneDrivers.mu.Unlock()
		for name := range zoneDrivers.m {
			if !before[name] {
				delete(zoneDrivers.m, name)
			}
		}
		zoneDrivers.registrations = registered
	})
	held := func() int {
		zoneDrivers.mu.Lock()
		defer zoneDrivers.mu.Unlock()
		return len(zoneDrivers.m)
	}
	e := evaluator()
	count := func(zone string) error {
		_, err := e.Evaluate(ctx, teamBoard().board(), Request{Dashboard: builtinSprintsID, Range: RangeSprints3, TimeZone: zone})
		return err
	}
	// A kind's first count prepares its metrics on a session in UTC.
	if err := count("UTC"); err != nil {
		t.Fatal(err)
	}
	n := held()
	for _, zone := range []string{"Europe/Paris", "Europe/./Paris", "Europe//Paris"} {
		if err := count(zone); err != nil {
			t.Fatalf("%s: %v", zone, err)
		}
	}
	if got := held() - n; got != 3 {
		t.Fatalf("three spellings of Paris made %d drivers; each spelling is its own", got)
	}
	for i := 1; held() < maxZoneDrivers; i++ {
		if err := count("Europe/" + strings.Repeat("./", i+1) + "Paris"); err != nil {
			t.Fatalf("zone %d of %d: %v", held()+1, maxZoneDrivers, err)
		}
	}
	err := count("Europe/Berlin")
	var r *Refusal
	if !errors.As(err, &r) || r.Code != "dashboard_too_many_zones" || !strings.Contains(r.Error(), "32 time zones") || !strings.Contains(r.Error(), "restart") {
		t.Fatalf("a 33rd zone = %v; want the bound's refusal, which says restarting the app clears it", err)
	}
	if held() != maxZoneDrivers {
		t.Fatalf("%d drivers after the refusal; want %d", held(), maxZoneDrivers)
	}
	if err := count("Europe//Paris"); err != nil {
		t.Fatalf("a zone already held, after the bound: %v", err)
	}
}

// A session whose connection cannot be had leaves nothing behind: its
// sink's key is taken back and its database closed, so neither the
// registry nor the database's connection opener outlives the failure.
// Not parallel: it reads the registry, which parallel tests' sessions
// fill. In a bubble, so the opener's exit is waited for, not polled.
func TestASessionThatCannotConnectLeavesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := open(ctx, time.UTC, nil); err == nil || !strings.Contains(err.Error(), "open the dashboard's database") {
			t.Fatalf("a session opened under a canceled context = %v; want its connection's failure", err)
		}
		if left := sinksHeld(); left != 0 {
			t.Errorf("%d session sinks left in the registry after the session failed to open", left)
		}
		synctest.Wait()
		// The bubble's own goroutines: an earlier test's closed database
		// can still be ending its opener outside it.
		buf := make([]byte, 1<<20)
		n := 0
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, "synctest bubble") && strings.Contains(g, "database/sql.(*DB).connectionOpener") {
				n++
			}
		}
		if n != 0 {
			t.Errorf("%d database connection openers run after the session failed to open; its database was not closed", n)
		}
	})
}

// A session whose context ends after its copy is filled, before the gate
// seals it, fails with that context's error, not as unsealed: a caller
// that left gets context.Canceled, and an evaluation whose deadline ended
// there is refused as too slow. In a bubble, so the fill that waits out
// the deadline waits on the bubble's clock.
func TestAGateWhoseContextEndedIsNotUnsealed(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	_, err := open(ctx, time.UTC, func(*session) error {
		cancel()
		return nil
	})
	if _, refused := errors.AsType[*Refusal](err); refused || !errors.Is(err, context.Canceled) {
		t.Errorf("a session whose caller left before its gate = %v; want context.Canceled", err)
	}
	synctest.Test(t, func(t *testing.T) {
		e := evaluator()
		e.deadline = time.Minute
		b := teamBoard().board()
		fill := b.Fill
		b.Fill = func(ctx context.Context, conn *sql.Conn, relations []string, through string) (store.MirrorExport, bool, error) {
			export, ok, err := fill(ctx, conn, relations, through)
			<-ctx.Done()
			return export, ok, err
		}
		_, err := e.Evaluate(context.Background(), b, utcSprints3)
		if r, ok := errors.AsType[*Refusal](err); !ok || r.Code != "dashboard_too_slow" {
			t.Errorf("an evaluation whose deadline ended before its gate = %v; want the too-slow refusal", err)
		}
	})
}

// emptyFor runs f on an empty session of schema's relations (openEmpty).
func emptyFor(t *testing.T, schema string, f func(*session) error) error {
	t.Helper()
	s, err := openEmpty(context.Background(), schema)
	if err != nil {
		return err
	}
	defer func() {
		if err := s.close(); err != nil {
			t.Error(err)
		}
	}()
	return f(s)
}

// The plan reader fails loudly where its reading would ask for less: a
// relation stored in a second b-tree, whose index could hold a column
// outside the table's own cursor, fails the layout; a cursor on a b-tree
// the layout does not know and a column past a relation's records refuse
// the widget, saying so.
func TestThePlanReaderRefusesWhatItCannotAttribute(t *testing.T) {
	t.Parallel()
	if err := emptyFor(t, store.MirrorExportSchema+`CREATE INDEX main.by_type ON tickets(type);`, func(*session) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "relation tickets is stored in 2 b-trees") {
		t.Errorf("a layout with an index on tickets: %v; want its refusal", err)
	}
	err := emptyFor(t, store.MirrorExportSchema, func(s *session) error {
		for root, table := range s.layout.roots {
			if table == "labels" {
				delete(s.layout.roots, root)
			}
		}
		_, err := s.prepare(context.Background(), metricOf(`SELECT ticket FROM labels`))
		if err == nil || !strings.Contains(err.Error(), "could not tell what it reads of the board (OpenRead opens b-tree") {
			t.Errorf("a cursor on a b-tree the layout does not know: %v; want the refusal naming OpenRead", err)
		}
		s.layout.columns["tickets"] = s.layout.columns["tickets"][:1]
		_, err = s.prepare(context.Background(), metricOf(`SELECT id AS ticket FROM tickets WHERE type = 'Bug'`))
		if err == nil || !strings.Contains(err.Error(), "could not tell what it reads of the board (Column 21 of tickets, which has 1)") {
			t.Errorf("a column past the layout's: %v; want the refusal naming it", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A WITHOUT ROWID relation stores its key's columns first: the layout reads
// a column at its place in the stored row, so a key not declared first
// still names the column a Column reads, and a card column in the key,
// which a key comparison reads without a Column, fails the layout.
func TestTheLayoutReadsAKeyNotDeclaredFirst(t *testing.T) {
	t.Parallel()
	tickets := func(key string) string {
		schema := strings.Replace(store.MirrorExportSchema, "tickets(id TEXT PRIMARY KEY,", "tickets(id TEXT NOT NULL,", 1)
		return strings.Replace(schema, "type TEXT, priority TEXT) WITHOUT ROWID;", "type TEXT, priority TEXT, extra TEXT, PRIMARY KEY ("+key+")) WITHOUT ROWID;", 1)
	}
	err := emptyFor(t, tickets("id, extra"), func(s *session) error {
		p, err := s.prepare(context.Background(), metricOf(`SELECT id AS ticket FROM tickets WHERE type = 'Bug'`))
		if err != nil {
			return err
		}
		if !slices.Equal(p.asks.columns, []string{"tickets.type"}) {
			t.Errorf("a type read with the key (id, extra) asks for %v; want tickets.type", p.asks.columns)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := emptyFor(t, tickets("priority, id"), func(*session) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "column tickets.priority is part of its relation's key") {
		t.Errorf("a layout whose key holds priority: %v; want its refusal", err)
	}
}

// The connection is sandbox.go's: no other file of the package imports
// database/sql or reaches a session's conn or db, so every statement
// outside it goes through session.query on a session open sealed, and
// the fill is the one holder of the connection before the gate.
func TestMirrorConnBoundary(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if name == "sandbox.go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if imp.Path.Value == `"database/sql"` {
				t.Errorf("%s imports database/sql; only sandbox.go holds the connection", fset.Position(imp.Pos()))
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "conn" || sel.Sel.Name == "db") {
				t.Errorf("%s reaches .%s; use session.query", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
}

// A caller that leaves ends planning and preparing with its context's
// error, never a widget's: a plan of the wrapped statement, a prepare on
// a filled session, whose driver prepare watches no context, a view of a
// dashboard and an own metric's reads each answer context.Canceled once
// ctx is canceled.
func TestPlanningEndsWithItsContext(t *testing.T) {
	t.Parallel()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	notTheWidgets := func(what string, err error) {
		t.Helper()
		if _, isMetric := errors.AsType[*MetricError](err); isMetric || !errors.Is(err, context.Canceled) {
			t.Errorf("%s under a canceled context = %v; want context.Canceled", what, err)
		}
	}
	err := emptyFor(t, store.MirrorExportSchema, func(s *session) error {
		p, err := s.prepare(context.Background(), metricOf(`SELECT id AS ticket FROM tickets`))
		if err != nil {
			return err
		}
		_, err = s.planAsks(canceled, s.wrapped(p))
		notTheWidgets("a plan", err)
		d, metrics := builtin(Kind{PlansSprints: true})
		_, _, err = s.view(canceled, d, metrics, planning{sprints: true}, "points")
		notTheWidgets("a view", err)
		_, err = s.ownReads(canceled, []Metric{metricOf(`SELECT id AS ticket FROM tickets`)})
		notTheWidgets("an own metric's reads", err)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = sealed(t).prepare(canceled, metricOf(`SELECT id AS ticket FROM tickets`))
	notTheWidgets("a prepare on a filled session", err)
}

// A caller that leaves while its metric runs ends the run with its
// context's error, not the widget's, and the session answers the next
// run: keep cancels the caller's context inside SQLite's first step,
// which the cancel interrupts.
func TestARunEndsWithItsCaller(t *testing.T) {
	t.Parallel()
	s := sealed(t)
	p, err := s.prepare(context.Background(), metricOf(`SELECT a.ticket AS ticket FROM changes a, changes b`))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = s.run(ctx, p, ms(testNow), 0, "points", kept{keep: func(contribution) bool {
		cancel()
		return false
	}})
	if _, isMetric := errors.AsType[*MetricError](err); isMetric || !errors.Is(err, context.Canceled) {
		t.Fatalf("a run whose caller left = %v; want context.Canceled", err)
	}
	if rows, err := runSQL(s, metricOf(`SELECT id AS ticket FROM tickets`)); err != nil || len(rows) != 10 {
		t.Fatalf("the run after: %d rows, %v", len(rows), err)
	}
}

// A board with no fill is an error where its copy would be filled, and
// the evaluation gives back its turn.
func TestABoardWithNoFillIsAnError(t *testing.T) {
	t.Parallel()
	e := evaluator()
	if _, err := e.Evaluate(context.Background(), Board{Epics: true}, utcSprints3); err == nil || !strings.Contains(err.Error(), "the board has no fill") {
		t.Fatalf("a board with no fill = %v; want its error", err)
	}
	if len(e.slots) != 0 {
		t.Fatalf("%d turns held after a board with no fill", len(e.slots))
	}
}

// sinksHeld is how many sessions' sinks the registry holds.
func sinksHeld() int {
	sessionSinks.mu.Lock()
	defer sessionSinks.mu.Unlock()
	return len(sessionSinks.m)
}
