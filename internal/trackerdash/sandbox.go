package trackerdash

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/store"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Fill fills the empty main database of conn with a board's export
// (store.ExportMirrorBoard bound to the board) of relations, the ones the
// count reads, with the viewer's logged time up to day loggedThrough
// (YYYY-MM-DD, today in the request's time zone; worklogs.go): ok is
// false for a board the mirror does not show. The export's EstimateUnit
// is the unit the board is counted in, none where its project counts
// tickets. The fill must leave conn holding its main database alone; the
// gate checks it.
type Fill func(ctx context.Context, conn *sql.Conn, relations []string, loggedThrough string) (export store.MirrorExport, ok bool, err error)

// snapshotDSN is the export's database: private and in memory, a sort or
// a materialized subquery that outgrows the 4 MiB page cache spilling to
// a temporary file.
const snapshotDSN = "file::memory:?_pragma=temp_store(1)&_pragma=cache_size(-4096)"

// The bounds of one metric's run.
const (
	maxRows        = 20_000
	maxRowBytes    = 4 << 20
	metricDeadline = time.Second
)

// maxParams is the parameters one statement on a sealed session binds: a
// metric binds :now, :since and :estimates, and the app's reads of a page's titles
// bind as many IDs a statement.
const maxParams = 8

// limits are the connection's SQLite limits once the gate closes, by
// SQLITE_LIMIT_*. The attached-database limit is the gate's own.
var limits = []struct {
	id    int
	name  string
	value int
}{
	{sqlite3.SQLITE_LIMIT_SQL_LENGTH, "query length", maxMetricSQL + 1024},
	{sqlite3.SQLITE_LIMIT_LENGTH, "value length", 64 << 10},
	{sqlite3.SQLITE_LIMIT_EXPR_DEPTH, "expression depth", 100},
	{sqlite3.SQLITE_LIMIT_COMPOUND_SELECT, "compound terms", 8},
	{sqlite3.SQLITE_LIMIT_COLUMN, "columns", 32},
	{sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, "parameters", maxParams},
	{sqlite3.SQLITE_LIMIT_VDBE_OP, "statement size", 25_000},
	{sqlite3.SQLITE_LIMIT_FUNCTION_ARG, "function arguments", 16},
	{sqlite3.SQLITE_LIMIT_WORKER_THREADS, "worker threads", 0},
	// One LIKE or GLOB call cannot be interrupted, and its cost grows with
	// its pattern times its subject: 30,000 bytes against 60,000 took
	// 1.1 s. 256 bytes bounds a call at about 10 ms.
	{sqlite3.SQLITE_LIMIT_LIKE_PATTERN_LENGTH, "LIKE and GLOB pattern length", 256},
}

// allowedFunctions are the functions a metric may call: SQLite's
// deterministic core, aggregate and window functions, and the app's
// (funcs.go) but bounded_rows, which only the wrapper calls. SQLite's
// date and time functions, random, randomblob, zeroblob, load_extension,
// the JSON functions and every function not listed are denied, trim,
// ltrim and rtrim among them: one call with a list of characters to cut
// is one step the deadline cannot interrupt, its cost the subject's
// length times the list's.
var allowedFunctions = map[string]bool{}

func init() {
	for _, name := range strings.Fields(`abs coalesce ifnull iif if nullif min max round length lower upper
		substr substring replace instr printf format typeof like glob concat concat_ws
		octet_length likely unlikely likelihood hex unicode char quote sign
		count sum total avg group_concat string_agg
		row_number rank dense_rank percent_rank cume_dist ntile lag lead first_value last_value nth_value
		ceil ceiling floor trunc ln log log10 log2 exp pow power sqrt mod pi
		days working_days day day_start`) {
		allowedFunctions[name] = true
	}
}

// exportTables is which tables of main a metric may read.
var exportTables = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range store.MirrorExportTables {
		m[t] = true
	}
	return m
}()

// session is one evaluation's connection: opened, filled and gated by
// open, then run and closed by one goroutine. Its connection stays in
// this file; the rest of the package reads it through query.
type session struct {
	db   *sql.DB
	conn *sql.Conn
	sink *rowSink
	// key names the sink in the sessions registry (sessionSinks).
	key string
	// denied is what the authorizer refused last, for the sentence of the
	// error SQLite reports as "not authorized". The authorizer runs while
	// the statement prepares, on the goroutine that prepares it; mu is for
	// the race detector's sake and for a reprepare SQLite may run on a
	// step.
	mu     sync.Mutex
	denied string
	// wrapping is whether the wrapper prepares, the one statement that may
	// call bounded_rows. A metric's own text is prepared first without it,
	// so a metric that calls bounded_rows never runs.
	wrapping bool
	// layout is how an empty session stores the export, from which its
	// prepares read what each statement reads (plan.go); nil on a session
	// filled with a copy, whose prepares read asked instead.
	layout *layout
	// asked is what the copy was filled with for each metric, by name,
	// from its plan on an empty session: what a filled session's prepare
	// says it reads.
	asked map[string]asks
	// deadline is how long one metric may take from its prepare:
	// metricDeadline unless the session's evaluator sets its own.
	deadline time.Duration
}

// connector opens the snapshot on its zone's driver (driverFor).
type connector struct{ d *sqlite.Driver }

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.d.Open(snapshotDSN) }
func (c connector) Driver() driver.Driver                        { return c.d }

// open opens a private in-memory database on loc's driver, its sink
// registered under the session's key until it closes, runs setup on it
// (none when nil) and seals it (gate): no caller holds a session the gate
// has not sealed. A failure closes it; a gate whose ctx ended fails with
// that context's error, not as unsealed.
func open(ctx context.Context, loc *time.Location, setup func(*session) error) (*session, error) {
	d, err := driverFor(loc)
	if err != nil {
		return nil, err
	}
	s := &session{sink: &rowSink{}, deadline: metricDeadline}
	if s.key, err = openSink(s.sink); err != nil {
		return nil, err
	}
	s.db = sql.OpenDB(connector{d})
	s.db.SetMaxOpenConns(1)
	if s.conn, err = s.db.Conn(ctx); err != nil {
		closeSink(s.key)
		closeErr := s.db.Close()
		return nil, errors.Join(fmt.Errorf("open the dashboard's database: %w", err), closeErr)
	}
	if setup != nil {
		err = setup(s)
	}
	if err == nil {
		err = s.gate(ctx)
		switch {
		case err == nil:
		case ctx.Err() != nil:
			err = ctx.Err()
		default:
			err = refuse("dashboard_unsealed", "the dashboard was not counted, because its copy of the board could not be sealed", err)
		}
	}
	if err != nil {
		if closeErr := s.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}
	return s, nil
}

// openEmpty is a session of schema's empty relations whose layout
// readLayout read, on which a prepare reads what its statement reads
// (plan.go).
func openEmpty(ctx context.Context, schema string) (*session, error) {
	return open(ctx, time.UTC, func(s *session) error {
		if _, err := s.conn.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("create the export's relations: %w", err)
		}
		return s.readLayout(ctx)
	})
}

// openFilled is a session on loc's driver that fill filled with the
// board's export of relations, with the viewer's logged time up to
// loggedThrough, and its export. The fill is the one holder of the
// connection outside this file, and holds it before the gate.
func openFilled(ctx context.Context, loc *time.Location, fill Fill, relations []string, loggedThrough string) (*session, store.MirrorExport, error) {
	if fill == nil {
		return nil, store.MirrorExport{}, errors.New("copy the board for its dashboard: the board has no fill")
	}
	var export store.MirrorExport
	s, err := open(ctx, loc, func(s *session) error {
		var ok bool
		var err error
		export, ok, err = fill(ctx, s.conn, relations, loggedThrough)
		switch {
		case err != nil:
			return fmt.Errorf("copy the board for its dashboard: %w", err)
		case !ok:
			return refuse("dashboard_board_gone", "this board is no longer on this computer's list of boards; pick another board", nil)
		}
		return nil
	})
	return s, export, err
}

// close closes the connection and its database: nothing of the
// evaluation outlives it.
func (s *session) close() error {
	closeSink(s.key)
	err := s.conn.Close()
	if closeErr := s.db.Close(); closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	if err != nil {
		return fmt.Errorf("close the dashboard's database: %w", err)
	}
	return nil
}

// errGate is a connection the gate refused to run a metric on.
var errGate = errors.New("the board's copy for the dashboard was not sealed")

// gate seals the filled connection before any metric runs: no database
// can be attached any more, the connection holds no database but main and
// temp, it writes nothing, its limits are lowered, and the authorizer
// judges every statement prepared on it from here on. The order matters:
// the authorizer refuses PRAGMA, so query_only is set before it.
func (s *session) gate(ctx context.Context) error {
	if _, err := sqlite.Limit(s.conn, sqlite3.SQLITE_LIMIT_ATTACHED, 0); err != nil {
		return fmt.Errorf("%w: limit attached databases: %w", errGate, err)
	}
	if n, err := sqlite.Limit(s.conn, sqlite3.SQLITE_LIMIT_ATTACHED, -1); err != nil || n != 0 {
		return fmt.Errorf("%w: the attached-database limit is %d, not 0 (%v)", errGate, n, err)
	}
	names, err := s.databases(ctx)
	if err != nil {
		return fmt.Errorf("%w: list its databases: %w", errGate, err)
	}
	for _, name := range names {
		if name != "main" && name != "temp" {
			return fmt.Errorf("%w: it still holds database %q after the fill", errGate, name)
		}
	}
	if _, err := s.conn.ExecContext(ctx, `PRAGMA query_only = 1`); err != nil {
		return fmt.Errorf("%w: make it read-only: %w", errGate, err)
	}
	for _, l := range limits {
		if _, err := sqlite.Limit(s.conn, l.id, l.value); err != nil {
			return fmt.Errorf("%w: limit %s: %w", errGate, l.name, err)
		}
	}
	err = s.conn.Raw(func(dc any) error {
		r, ok := dc.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("the driver connection %T has no authorizer", dc)
		}
		return r.RegisterAuthorizer(s.authorize)
	})
	if err != nil {
		return fmt.Errorf("%w: install the authorizer: %w", errGate, err)
	}
	return nil
}

// databases is the names the connection lists, in order.
func (s *session) databases(ctx context.Context) ([]string, error) {
	var names []string
	err := s.query(ctx, `SELECT name FROM pragma_database_list ORDER BY seq`, func(scan func(...any) error) error {
		var name string
		if err := scan(&name); err != nil {
			return err
		}
		names = append(names, name)
		return nil
	})
	return names, err
}

// query runs q with args on s's connection and calls row for each row.
func (s *session) query(ctx context.Context, q string, row func(scan func(...any) error) error, args ...any) error {
	rows, err := s.conn.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	scan := rows.Scan
	for rows.Next() {
		if err := row(scan); err != nil {
			return errors.Join(err, rows.Close())
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

// authorize allows a SELECT, reads of the export's tables in main and the
// allowed functions, and denies every other action.
func (s *session) authorize(action sqlite.AuthorizerActionCode, arg1, arg2, database, _ string) sqlite.AuthorizerReturnCode {
	s.mu.Lock()
	defer s.mu.Unlock()
	if action == sqlite.AuthSelect {
		return sqlite.AuthorizerOK
	}
	// A table a statement names but reads no column of comes with no
	// column and no database. The gate leaves main the only database that
	// can hold an export table's name.
	if action == sqlite.AuthRead && exportTables[arg1] && (database == "main" || (database == "" && arg2 == "")) {
		return sqlite.AuthorizerOK
	}
	if action == sqlite.AuthFunction {
		name := strings.ToLower(arg2)
		if allowedFunctions[name] || (s.wrapping && name == "bounded_rows") {
			return sqlite.AuthorizerOK
		}
	}
	s.denied = denial(action, arg1, arg2, database)
	return sqlite.AuthorizerDeny
}

// denial says what a refused action would have done.
func denial(action sqlite.AuthorizerActionCode, arg1, arg2, database string) string {
	switch {
	case action == sqlite.AuthRead && database != "main":
		return fmt.Sprintf("reads %s.%s, outside the board's relations", truncate(database, 32), truncate(arg1, 64))
	case action == sqlite.AuthRead:
		return fmt.Sprintf("reads %s, which is not one of the board's relations (%s)", truncate(arg1, 64), strings.Join(store.MirrorExportTables, ", "))
	case action == sqlite.AuthFunction:
		return fmt.Sprintf("calls %s(), which a metric may not call", truncate(arg2, 64))
	case action == sqlite.AuthPragma:
		return fmt.Sprintf("runs PRAGMA %s", truncate(arg1, 64))
	case action == sqlite.AuthAttach || action == sqlite.AuthDetach:
		return "attaches or detaches a database"
	case action == sqlite.AuthRecursive:
		return "is recursive (WITH RECURSIVE)"
	case action == sqlite.AuthTransaction || action == sqlite.AuthSavepoint:
		return "opens or ends a transaction"
	case action == sqlite.AuthInsert || action == sqlite.AuthUpdate || action == sqlite.AuthDelete:
		return fmt.Sprintf("writes %s", truncate(arg1, 64))
	default:
		return "creates, drops or changes a database object"
	}
}

func (s *session) setWrapping(on bool) {
	s.mu.Lock()
	s.wrapping = on
	s.mu.Unlock()
}

// take clears and returns what the authorizer denied last.
func (s *session) take() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	denied := s.denied
	s.denied = ""
	return denied
}

// prepared is a metric's statement checked against the contract.
type prepared struct {
	sql   string
	names []string
	cols  columns
	// asks is what it reads of the copy, from its plan (plan.go).
	asks asks
	// series is the metric's declared series (Metric.Series).
	series []string
	// took is how long the prepare took, which the metric's deadline
	// counts: the driver's prepare watches no context, so it is timed,
	// not interrupted. The limits bound it (0.65 ms for the slowest
	// statement measured under them).
	took time.Duration
}

// prepare checks a metric's SQL is one statement the authorizer allows,
// and its columns against the contract. Once ctx ends it prepares
// nothing and answers ctx's error: the driver's prepare watches no
// context.
func (s *session) prepare(ctx context.Context, m Metric) (prepared, error) {
	if err := ctx.Err(); err != nil {
		return prepared{}, err
	}
	start := time.Now()
	text, err := oneStatement(m.SQL)
	if err != nil {
		return prepared{}, &MetricError{Sentence: "This widget's query " + err.Error() + ". A metric is one SELECT; change its query."}
	}
	s.take()
	var info []sqlite.ColumnInfo
	err = s.conn.Raw(func(dc any) error {
		ci, ok := dc.(interface {
			ColumnInfo(query string) ([]sqlite.ColumnInfo, error)
		})
		if !ok {
			return fmt.Errorf("the driver connection %T cannot describe a statement", dc)
		}
		var err error
		info, err = ci.ColumnInfo(text)
		return err
	})
	if denied := s.take(); err != nil {
		return prepared{}, sqlError(err, denied)
	}
	if len(info) == 0 {
		return prepared{}, &MetricError{Sentence: "This widget's query is empty. A metric is one SELECT; change its query."}
	}
	names := make([]string, len(info))
	for i, c := range info {
		names[i] = strings.ToLower(c.Name)
	}
	cols, err := metricColumnsOf(m, names)
	if err != nil {
		return prepared{}, &MetricError{Sentence: "This widget's query " + strings.TrimPrefix(err.Error(), "the query ") + "; change its query."}
	}
	p := prepared{sql: text, names: names, cols: cols, series: m.Series}
	if p.asks, err = s.asksOf(ctx, m, p); err != nil {
		return prepared{}, err
	}
	p.took = time.Since(start)
	return p, nil
}

// asksOf is what metric m, prepared as p, reads of the copy: on an empty
// session what the plan of the statement a count runs reads, on a filled
// session what the copy was filled with for it, or why its plan could not
// be read there.
func (s *session) asksOf(ctx context.Context, m Metric, p prepared) (asks, error) {
	if s.layout != nil {
		return s.planAsks(ctx, s.wrapped(p))
	}
	a, ok := s.asked[m.Name]
	if !ok {
		return asks{}, fmt.Errorf("metric %s was not planned before its count", m.Name)
	}
	return a, a.failed
}

// hostParams is what the host binds to the wrapped statement: :now, the
// evaluation's instant, :since, where the range's periods begin, and
// :estimates, what the board's counts of unit estimate count (points,
// time or none: tickets; evaluation.estimates).
func hostParams(now, since int64, estimates string) []any {
	return []any{sql.Named("now", now), sql.Named("since", since), sql.Named("estimates", estimates)}
}

// wrapped is the statement a count of p runs: p's own between
// parentheses, each row with whether its ticket is on the board, into
// the session's sink through bounded_rows, which keeps and caps them
// (rowSink.add).
func (s *session) wrapped(p prepared) string {
	var b strings.Builder
	b.WriteString("WITH r AS (\n")
	b.WriteString(p.sql)
	b.WriteString("\n) SELECT bounded_rows('" + s.key + "', EXISTS (SELECT 1 FROM main.tickets WHERE id = r.\"ticket\")")
	for _, name := range p.names {
		b.WriteString(`, r."` + name + `"`)
	}
	b.WriteString(") FROM r")
	return b.String()
}

// run runs a prepared metric under its deadline, which began when its
// prepare did, wrapped so SQLite
// produces the whole result in its first step and the rows go straight
// to the sink, and answers its rows. The host binds :now, the
// evaluation's instant, :since, where the range's periods begin
// (span.since), so a metric of the range reads only the rows it can
// place, and :estimates (hostParams). It answers the rows k keeps. A run
// whose caller's ctx ends is that context's error, not the widget's.
func (s *session) run(ctx context.Context, p prepared, now, since int64, estimates string, k kept) ([]contribution, error) {
	runCtx, cancel := context.WithTimeout(ctx, s.deadline-p.took)
	defer cancel()
	s.sink.reset(p.cols, p.series, k)
	defer s.sink.reset(columns{}, nil, kept{})
	s.take()
	s.setWrapping(true)
	defer s.setWrapping(false)
	var n int64
	err := s.conn.QueryRowContext(runCtx, s.wrapped(p), hostParams(now, since, estimates)...).Scan(&n)
	denied := s.take()
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case s.sink.err != nil:
		return nil, s.sink.err
	case runCtx.Err() != nil && errors.Is(context.Cause(runCtx), context.DeadlineExceeded):
		return nil, &MetricError{Sentence: fmt.Sprintf("This widget's query ran past its limit of %v and was stopped. Pick a shorter range, or try again when this computer is less busy.", s.deadline), Limit: true}
	case err != nil:
		return nil, sqlError(err, denied)
	}
	return s.sink.take(), nil
}

// MetricError is a widget's failure, its Sentence what the person reads:
// what happened and what they can do.
type MetricError struct {
	Sentence string
	// Limit is whether a bound stopped it (the deadline, the rows or the
	// bytes) rather than the query itself.
	Limit bool
}

func (e *MetricError) Error() string { return e.Sentence }

// sqlError is the sentence of a statement SQLite refused or failed.
func sqlError(err error, denied string) error {
	msg := err.Error()
	if denied != "" {
		return &MetricError{Sentence: "This widget's query " + denied + ", which a metric may not do. Change its query."}
	}
	for _, sign := range []string{"too big", "too many", "too large", "too complex", "too deep"} {
		if strings.Contains(msg, sign) {
			return &MetricError{Sentence: "This widget's query passed one of the limits on a metric (" + sqliteMessage(msg) + "). Make the query smaller.", Limit: true}
		}
	}
	return &MetricError{Sentence: "This widget's query failed: " + sqliteMessage(msg) + ". Change its query."}
}

// sqliteMessage is the message of a modernc error without its code.
func sqliteMessage(msg string) string {
	if i := strings.LastIndex(msg, " ("); i > 0 && strings.HasSuffix(msg, ")") {
		msg = msg[:i]
	}
	if i := strings.Index(msg, ": "); i > 0 && strings.HasPrefix(msg, "SQL logic error") {
		msg = msg[i+2:]
	}
	return truncate(msg, 200)
}
