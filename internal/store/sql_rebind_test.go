package store

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// A statement whose plan SQLite chose by reading a bound value recompiles
// whenever that value changes: the planner compares a bound `kind = ?`
// with the `kind = 'user_text'` of a partial index's WHERE, reads a bound
// LIMIT and the prefix of a bound LIKE pattern, and marks the parameter in
// the statement's expmask so that binding it another value expires the
// statement. The statement cache (stmt_cache.go) cannot help such a
// statement.
//
// The package's tests check every statement the cache runs, after each
// run (cachedStmtRan), for a parameter its plan read, whatever the run
// bound. Since SQLite 3.54 the planner also reads whether an integer
// bound to a `col = ?` term it estimates is 0 or 1 (smimask), and expires
// the statement when a rebind moves it between 0 or 1 and any other
// integer: a turn index, a root id and a time all do in ordinary use. The
// check rebinds each such integer to 0, 1, 2 and a larger value and asks
// SQLite whether that expired the statement. A schema change expires
// statements before a run, which recompiles them first, so it never
// shows here.
// TestMain fails the package on any statement of the package's source
// whose plan reads a bound value, named with the call that ran it; a
// statement a test writes is not checked, nor is one prepared with
// Prepare, which bypasses the cache.
func init() {
	cachedStmtRan = checkCachedStmtRun
}

// recompilingStatement is a statement of the package's source whose plan
// reads a bound value, with the call site of its first such run and what
// recompiles it.
type recompilingStatement struct {
	query, site, reason string
}

var recompiling struct {
	mu    sync.Mutex
	found []recompilingStatement
	seen  map[string]bool
}

// cachedStmtRuns counts the statement runs checkCachedStmtRun checked.
var cachedStmtRuns atomic.Int64

// storePackagePrefix prefixes the name of every function of this package.
var storePackagePrefix = strings.TrimSuffix(runtime.FuncForPC(reflect.ValueOf(textParam).Pointer()).Name(), "textParam")

func checkCachedStmtRun(stmt driver.Stmt, query string) {
	cachedStmtRuns.Add(1)
	reason, err := cachedStmtRecompiles(stmt)
	if err != nil {
		recordRecompiling(query, "", err.Error())
		return
	}
	if reason == "" {
		return
	}
	if site, own := statementCallSite(); own {
		recordRecompiling(query, site, reason)
	}
}

// cachedStmtRecompiles says why stmt, a cached statement that has just
// run, compiles again on a run that binds a parameter its plan read
// another value, or on its next run, expired already; it is empty when
// the statement compiles once.
//
// The parameter marks are read from the statement itself: the driver
// keeps an integer bound between runs, so a statement bound the same
// LIMIT twice is not expired after either run and an expiry check alone
// would pass it.
func cachedStmtRecompiles(stmt driver.Stmt) (string, error) {
	tls, pstmt, err := sqliteStmtHandles(stmt)
	if err != nil || pstmt == 0 {
		// A statement of several statements keeps no handle; the driver
		// compiles it per run.
		return "", err
	}
	var layout sqlite3.TVdbe
	vdbe := libc.GoBytes(pstmt, int(unsafe.Sizeof(layout)))
	expmask := binary.NativeEndian.Uint32(vdbe[unsafe.Offsetof(layout.Fexpmask):])
	smimask := binary.NativeEndian.Uint32(vdbe[unsafe.Offsetof(layout.Fsmimask):])
	if expmask&^smimask != 0 {
		return fmt.Sprintf("its plan reads the value of parameters %#x", expmask&^smimask), nil
	}
	if sqlite3.Xsqlite3_expired(tls, pstmt) != 0 {
		return "it expired", nil
	}
	return smallIntegerRebindExpires(tls, pstmt, vdbe, smimask)
}

// smallIntegerRebindExpires rebinds each integer bound to a parameter in
// smimask to 0, 1, 2 and 1<<20, says which rebind expired the statement,
// and binds the integer back. The statement has run and been
// reset, so it takes bindings. A text bound to such a parameter expires it
// only when the value it replaces is 0 or 1, which a parameter that always
// binds text never holds.
func smallIntegerRebindExpires(tls *libc.TLS, pstmt uintptr, vdbe []byte, smimask uint32) (string, error) {
	if smimask == 0 {
		return "", nil
	}
	var layout sqlite3.TVdbe
	var mem sqlite3.TMem
	vars := uintptr(binary.NativeEndian.Uint64(vdbe[unsafe.Offsetof(layout.FaVar):]))
	size := int(unsafe.Sizeof(mem))
	for i := range int(sqlite3.Xsqlite3_bind_parameter_count(tls, pstmt)) {
		bit := uint32(0x80000000)
		if i < 31 {
			bit = 1 << i
		}
		if smimask&bit == 0 {
			continue
		}
		value := libc.GoBytes(vars+uintptr(i*size), size)
		if binary.NativeEndian.Uint16(value[unsafe.Offsetof(mem.Fflags):])&memInt == 0 {
			continue
		}
		bound := int64(binary.NativeEndian.Uint64(value[unsafe.Offsetof(mem.Fu):]))
		reason := ""
		from := bound
		for _, probe := range []int64{0, 1, 2, 1 << 20} {
			if rc := sqlite3.Xsqlite3_bind_int64(tls, pstmt, int32(i+1), probe); rc != sqlite3.SQLITE_OK {
				return "", fmt.Errorf("rebind parameter %d to %d: rc %d", i+1, probe, rc)
			}
			if sqlite3.Xsqlite3_expired(tls, pstmt) != 0 {
				reason = fmt.Sprintf("rebinding parameter %d from %d to %d expires it", i+1, from, probe)
				if i >= 31 {
					// SQLite keeps one mark for parameters 32 and up, so
					// the parameter it read is any of them.
					reason += "; SQLite marks parameters from the 32nd on together, so the one its plan read is any of them"
				}
				break
			}
			from = probe
		}
		if rc := sqlite3.Xsqlite3_bind_int64(tls, pstmt, int32(i+1), bound); rc != sqlite3.SQLITE_OK {
			return "", fmt.Errorf("bind parameter %d back to %d: rc %d", i+1, bound, rc)
		}
		if reason != "" {
			return reason, nil
		}
	}
	return "", nil
}

// memInt is SQLite's MEM_Int flag: the value is an integer.
const memInt = 0x0004

func recordRecompiling(query, site, reason string) {
	recompiling.mu.Lock()
	defer recompiling.mu.Unlock()
	if recompiling.seen == nil {
		recompiling.seen = map[string]bool{}
	}
	if recompiling.seen[query] {
		return
	}
	recompiling.seen[query] = true
	recompiling.found = append(recompiling.found, recompilingStatement{query: query, site: site, reason: reason})
}

// recompilingStatements returns the statements recorded so far.
func recompilingStatements() []recompilingStatement {
	recompiling.mu.Lock()
	defer recompiling.mu.Unlock()
	return slices.Clone(recompiling.found)
}

// recompilingReport describes found, or is empty.
func recompilingReport(found []recompilingStatement) string {
	if len(found) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("statements recompile because a bound value decides their plan; " +
		"write a LIMIT or a code constant as a literal (sqlTextLiteral), bind a LIKE pattern " +
		"or a value compared with a column a partial index pins through textParam, " +
		"and an integer compared with a column through intParam:\n")
	for _, stmt := range found {
		fmt.Fprintf(&b, "%s: %s:\n%s\n\n", stmt.site, stmt.reason, strings.TrimSpace(stmt.query))
	}
	return b.String()
}

// statementCallSite is the innermost function of this package on the
// stack of a run, as file:line, and whether it is package source rather
// than a test.
func statementCallSite() (string, bool) {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		frame, more := frames.Next()
		// A test hook that wraps cachedStmtRan is an init closure of the
		// package, not the call that ran the statement.
		hook := strings.HasPrefix(frame.Function, storePackagePrefix+"init.")
		if strings.HasPrefix(frame.Function, storePackagePrefix) && !hook && !strings.HasSuffix(frame.File, "/stmt_cache.go") {
			return fmt.Sprintf("%s:%d", frame.File, frame.Line), !strings.HasSuffix(frame.File, "_test.go")
		}
		if !more {
			return "no function of the package on the stack", true
		}
	}
}

// sqliteStmtHandles reads the thread state and the SQLite statement handle
// of a modernc statement, or of the test wrapper around one, which modernc
// keeps unexported.
func sqliteStmtHandles(stmt driver.Stmt) (*libc.TLS, uintptr, error) {
	if observed, ok := stmt.(*observedStmt); ok {
		stmt = observed.Stmt
	}
	v := reflect.ValueOf(stmt)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return nil, 0, fmt.Errorf("statement %T is not a modernc statement", stmt)
	}
	pstmt, err := unexportedField(v.Elem(), "pstmt")
	if err != nil {
		return nil, 0, err
	}
	conn, err := unexportedField(v.Elem(), "c")
	if err != nil {
		return nil, 0, err
	}
	if conn.Kind() != reflect.Pointer || conn.IsNil() {
		return nil, 0, fmt.Errorf("statement %T has no connection", stmt)
	}
	tls, err := unexportedField(conn.Elem(), "tls")
	if err != nil {
		return nil, 0, err
	}
	handle, handleOK := pstmt.Interface().(uintptr)
	state, stateOK := tls.Interface().(*libc.TLS)
	if !handleOK || !stateOK {
		return nil, 0, fmt.Errorf("statement %T holds %s and %s, not a handle and a thread state", stmt, pstmt.Type(), tls.Type())
	}
	return state, handle, nil
}

func unexportedField(v reflect.Value, name string) (reflect.Value, error) {
	f := v.FieldByName(name)
	if !f.IsValid() {
		return reflect.Value{}, fmt.Errorf("%s has no field %s", v.Type(), name)
	}
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem(), nil
}

// The check finds a statement whose plan reads a bound value, a bound
// LIMIT, a LIKE pattern or a bare parameter compared with a column a
// partial index pins, after its first run and after a later one, and
// passes the same statements written with a literal LIMIT and textParam.
func TestCachedStatementCheckFindsBoundPlans(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, tc := range []struct {
		query      string
		args       []any
		recompiles bool
	}{
		{`SELECT id FROM items WHERE thread_id = ? AND kind = ? AND parent_id = ''`, []any{"t", "user_text"}, true},
		{`SELECT id FROM items WHERE thread_id = ? AND kind = ` + boundText + ` AND parent_id = ''`, []any{"t", "user_text"}, false},
		{`SELECT id FROM items WHERE thread_id = ? LIMIT ?`, []any{"t", 5}, true},
		{`SELECT id FROM items WHERE thread_id = ? LIMIT 5`, []any{"t"}, false},
		{`SELECT id FROM items WHERE thread_id = ? AND LOWER(summary) LIKE ?`, []any{"t", "%a%"}, true},
		{`SELECT id FROM items WHERE thread_id = ? AND LOWER(summary) LIKE ` + boundText, []any{"t", "%a%"}, false},
		{`SELECT id FROM items WHERE thread_id = ? AND turn_index = ? ORDER BY created_at`, []any{"t", 5}, true},
		{`SELECT id FROM items WHERE thread_id = ? AND turn_index = ` + boundInt + ` ORDER BY created_at`, []any{"t", 5}, false},
	} {
		for run := range 2 {
			rows, err := conn.QueryContext(ctx, tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			var entry *cachedStmt
			cache := cacheOf(t, conn)
			cache.mu.Lock()
			if el, ok := cache.entries[tc.query]; ok {
				entry = el.Value.(*cachedStmt)
			}
			cache.mu.Unlock()
			if entry == nil {
				t.Fatalf("%s is not cached", tc.query)
			}
			reason, err := cachedStmtRecompiles(entry.stmt)
			if err != nil {
				t.Fatal(err)
			}
			if got := reason != ""; got != tc.recompiles {
				t.Errorf("run %d of %s: recompiles = %v (%s), want %v", run+1, tc.query, got, reason, tc.recompiles)
			}
		}
	}
}

// The keyed lookups, the writes a running turn makes, on a thread and on a
// pointer fork of it, the searches and the workflow run lookup compile
// once.
func TestStatementsCompileOnce(t *testing.T) {
	s := newTestStore(t)
	seedKeyedLookupThread(t, s)
	if err := s.CreatePointerFork(makeThread(keyedForkID, "claude"), mustLiveSession(t, s, keyedThreadID), ForkCut{}, testInterruptedSummary, 1); err != nil {
		t.Fatal(err)
	}
	before, runs := len(recompilingStatements()), cachedStmtRuns.Load()
	for _, lookup := range append(keyedLookups(keyedThreadID), forkLookups(keyedForkID)...) {
		lookup.run(t, s)
	}
	runTurnWrites(t, s, keyedThreadID)
	if _, err := s.resolveTimelineScope(s.reader(), keyedThreadID, TimelineSelection{ScopeRootID: "launch-1", DigestItemID: "done-1"}); err != nil {
		t.Errorf("digest scope: %v", err)
	}
	if _, err := s.SearchThreads("answer", ThreadSearchFilter{SpawnedBy: keyedThreadID}); err != nil {
		t.Errorf("search spawned threads: %v", err)
	}
	if _, err := s.SearchThreadMessages("answer", 10); err != nil {
		t.Errorf("search messages: %v", err)
	}
	if _, err := s.SearchThreadItems(context.Background(), keyedThreadID, "answer", TimelineSelection{}, 10, nil); err != nil {
		t.Errorf("search thread items: %v", err)
	}
	if _, _, err := s.GetWorkItemBySourceRef("agent", "phase-ref"); err != nil {
		t.Errorf("work item by source ref: %v", err)
	}
	// The store has no owner; the read's statement runs all the same.
	_, _ = s.ownerUser()
	if checked := cachedStmtRuns.Load() - runs; checked < 20 {
		t.Fatalf("checked %d statement runs; the check proved nothing", checked)
	}
	if report := recompilingReport(recompilingStatements()[before:]); report != "" {
		t.Error(report)
	}
}

// The reads and writes a running turn makes compile once as the turn
// index moves across 0 and 1: SQLite's own count of the times it compiled
// each cached statement again (SQLITE_STMTSTATUS_REPREPARE) stays at 0
// over turns 0, 1, 2, 5 and 0 again, on a thread and on a pointer fork.
// The test only reads the count: the package's check (checkCachedStmtRun)
// rebinds a statement's integers, and a rebind that expires it would add
// a recompile of its own.
func TestTurnReadsCompileOnceAcrossTurns(t *testing.T) {
	s := newTestStore(t)
	seedKeyedLookupThread(t, s)
	if err := s.CreatePointerFork(makeThread(keyedForkID, "claude"), mustLiveSession(t, s, keyedThreadID), ForkCut{}, testInterruptedSummary, 1); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	counts := map[uintptr]int32{}
	reprepared := map[string]int32{}
	prev := cachedStmtRan
	cachedStmtRan = func(stmt driver.Stmt, query string) {
		tls, pstmt, err := sqliteStmtHandles(stmt)
		if err != nil || pstmt == 0 {
			return
		}
		n := sqlite3.Xsqlite3_stmt_status(tls, pstmt, sqlite3.SQLITE_STMTSTATUS_REPREPARE, 0)
		mu.Lock()
		defer mu.Unlock()
		if last, ok := counts[pstmt]; ok && n > last {
			reprepared[query] += n - last
		}
		counts[pstmt] = n
	}
	t.Cleanup(func() { cachedStmtRan = prev })

	for _, threadID := range []string{keyedThreadID, keyedForkID} {
		for _, turn := range []int{0, 1, 2, 5, 0} {
			if _, err := s.ListTurnItems(threadID, turn); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ListUnsettledTurnItems(threadID, turn); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.FindTurnItem(threadID, turn, "user_text"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.FindStreamItemByProviderItemID(threadID, turn, "thinking", "", "no-such-item"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.MaxItemIndexForTurn(threadID, turn); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, turn := range []int{0, 1, 2, 5, 0} {
		at := int64(1_700_000_100_000 + i)
		item := Item{ID: fmt.Sprintf("across-%d", i), ThreadID: keyedThreadID, TurnIndex: turn, Kind: "assistant_text",
			Role: "assistant", Status: "completed", Summary: "row", Meta: "{}", CreatedAt: at, UpdatedAt: at}
		if _, err := s.AppendItem(item); err != nil {
			t.Fatalf("append at turn %d: %v", turn, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counts) < 5 {
		t.Fatalf("saw %d statements; the check proved nothing", len(counts))
	}
	for query, n := range reprepared {
		t.Errorf("compiled %d more times across turns:\n%s", n, strings.TrimSpace(query))
	}
}

// runTurnWrites makes the writes of a turn with a background agent at
// turn 5 of threadID: the launch, the agent's rows as they start, stream
// and settle, a top-level streaming answer, and the agent's completion.
func runTurnWrites(t *testing.T, s *Store, threadID string) {
	t.Helper()
	const at = int64(1_700_000_005_000)
	if err := s.InsertTurn(Turn{TurnID: threadID + ":5", ThreadID: threadID, TurnIndex: 5, StartedAt: at}); err != nil {
		t.Fatal(err)
	}
	row := func(id, kind, status, parent string) Item {
		return Item{ID: id, ThreadID: threadID, TurnIndex: 5, Kind: kind, Role: "assistant", Status: status, ParentID: parent, Meta: "{}", CreatedAt: at, UpdatedAt: at}
	}
	launch := row("w-launch", "tool_call", "running", "")
	launch.ToolName, launch.IsBackground, launch.Meta = "Agent", true, `{"task_id":"w-task"}`
	for _, item := range []Item{
		launch,
		row("w-thought", "thinking", "completed", launch.ID),
		row("w-call", "tool_call", "running", launch.ID),
		row("w-answer", "assistant_text", "streaming", ""),
	} {
		if item.ID == "w-thought" {
			item.Meta = `{"provider_item_id":"w-prov"}`
		}
		if _, err := upsertCarded(s, item, nil); err != nil {
			t.Fatalf("upsert %s: %v", item.ID, err)
		}
	}
	if _, found, err := s.FindStreamItemByProviderItemID(threadID, 5, "thinking", launch.ID, "w-prov"); err != nil || !found {
		t.Errorf("find settled thought: %v %v", found, err)
	}
	done := row("w-call", "tool_call", "completed", launch.ID)
	done.ToolName, done.Summary = "Bash", "ran"
	if _, err := upsertCarded(s, done, nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.AppendItemSummary(threadID, "w-answer", "more ", at+1); err != nil {
			t.Fatal(err)
		}
	}
	summary := "settled"
	if _, err := s.UpdateItemFields(threadID, "w-answer", ItemPartialUpdate{Summary: &summary}); err != nil {
		t.Fatal(err)
	}
	completion := row("w-done", "tool_completion", "completed", "")
	completion.ToolName, completion.CompletionOf, completion.IsBackground = "Agent", launch.ID, true
	if _, err := s.AppendCompletionItem(launch, completion, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NextTurnIndex(threadID); err != nil {
		t.Fatal(err)
	}
}
