package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// assertPlanSearches fails a plan that scans table or reads it through an
// index outside allowed: every read of table must be a SEARCH through one
// of them.
func assertPlanSearches(t *testing.T, s *Store, what, table string, allowed []string, query string, args ...any) {
	t.Helper()
	assertSearches(t, explainPlan(t, s, query, args...), what, table, allowed)
}

// assertSearches is assertPlanSearches over a plan already explained, for a
// test that checks several tables of one statement's plan.
func assertSearches(t *testing.T, plan []planRow, what, table string, allowed []string) {
	t.Helper()
	text := planText(plan)
	reads := 0
	for _, r := range plan {
		fields := strings.Fields(r.detail)
		if len(fields) < 2 || (fields[0] != "SCAN" && fields[0] != "SEARCH") || fields[1] != table {
			continue
		}
		reads++
		if fields[0] == "SCAN" {
			t.Errorf("%s scans %s:\n%s", what, table, text)
			continue
		}
		if !slices.ContainsFunc(allowed, func(index string) bool { return strings.Contains(r.detail, " INDEX "+index+" ") }) {
			t.Errorf("%s reads %s through %q, want one of %v:\n%s", what, table, r.detail, allowed, text)
		}
	}
	if reads == 0 {
		t.Errorf("%s never reads %s:\n%s", what, table, text)
	}
}

// Every read of the Agents segment's tree, the listing's and a read of
// named rows, is a SEARCH through an index that leaves the caller's
// settled history out, each arm through its own, before and after ANALYZE
// has seen a history of 5,000 settled answers, 2,000 settled spawns and
// 2,000 open requests: no read takes a settled_at range below the window,
// which is the history. idx_thread_requests_caller, which orders a
// caller's whole history, is not among them.
func TestThreadAgentTreeSearchesItsArms(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	chief, since := agentTreeSpawnHistory(t, s, agentTreeShape{history: 5_000, open: 2_000, spawns: 2_000})
	seedAgentRequest(t, s, "remote-open", chief, ThreadRequestSpawn, "", false, 1)
	mustExec(t, s.db, `UPDATE thread_requests SET target_computer_id = 'pc', target_thread_id = 'far' WHERE token = 'remote-open'`)
	settleAgentRequest(t, s, "remote-open", 1)
	if _, err := s.SetThreadRequestNestedOpen("remote-open", true); err != nil {
		t.Fatal(err)
	}
	arms := []string{
		"SEARCH a USING INDEX idx_thread_requests_open_created (caller_thread_id=?)",
		"SEARCH a USING INDEX idx_thread_requests_caller_settled (caller_thread_id=? AND settled_at>?)",
		"SEARCH a USING INDEX idx_thread_requests_open_below (caller_thread_id=?)",
		"SEARCH a USING INDEX sqlite_autoindex_thread_requests_1 (token=?)",
		"SEARCH a USING INDEX idx_thread_requests_nested_caller (caller_thread_id=?)",
		"SEARCH a USING INDEX idx_thread_requests_run_open (caller_thread_id=?)",
	}
	under := []string{
		"SEARCH c USING INDEX idx_thread_requests_caller_settled (caller_thread_id=? AND settled_at>?)",
		"SEARCH c USING INDEX idx_thread_requests_open_below (caller_thread_id=?)",
		"SEARCH c USING INDEX sqlite_autoindex_thread_requests_1 (token=?)",
		"SEARCH c USING INDEX idx_thread_requests_nested_caller (caller_thread_id=?)",
		"SEARCH c USING INDEX idx_thread_requests_run_open (caller_thread_id=?)",
		"SEARCH ps USING INDEX idx_thread_requests_spawn_link (target_thread_id=?)",
	}
	named := []string{
		"SEARCH r USING INDEX sqlite_autoindex_thread_requests_1 (token=?)",
		"SEARCH sp USING INDEX idx_thread_requests_spawn_link (target_thread_id=?)",
	}
	const openSendGroup = "SEARCH og USING INDEX idx_thread_requests_open_send (caller_thread_id=? AND target_computer_id=? AND target_thread_id=?"
	const openSendSearch = openSendGroup + " AND created_at<?)"
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			mustExec(t, s.db, `ANALYZE`)
		}
		for _, read := range []struct {
			name  string
			query string
			args  []any
			want  []string
		}{
			{"threadAgentTreeSQL", threadAgentTreeSQL(129), []any{chief, "[]", since, 4, 160}, append(arms, under...)},
			{"threadAgentNamedRowsSQL", threadAgentNamedRowsSQL, []any{chief, "[]", since, 4, 160, `["recent-000050"]`}, append(named, under...)},
		} {
			name := fmt.Sprintf("%s (analyzed %v)", read.name, analyzed)
			arm := []string{"idx_thread_requests_open_created", "idx_thread_requests_caller_settled",
				"idx_thread_requests_open_below", "sqlite_autoindex_thread_requests_1", "idx_thread_requests_nested_caller",
				"idx_thread_requests_run_open"}
			// One plan per read: explaining compiles the whole statement.
			plan := explainPlan(t, s, read.query, read.args...)
			text := planText(plan)
			assertSearches(t, plan, name, "r", []string{"sqlite_autoindex_thread_requests_1"})
			assertSearches(t, plan, name, "c", arm)
			// The held work's spawns, a parked request's and a live
			// thread's alike, are each a search of the spawn link.
			assertSearches(t, plan, name, "ps", []string{"idx_thread_requests_spawn_link"})
			// A row's run, its worker's newest run and a send's spawn are
			// each a search by key: one request per run (ru, rs), the
			// request a row shows (h, su, ss, sh) and the row a send falls
			// in (nl, nr). A spawn's open sends that track no run are read
			// among its caller's open requests (uo, and lm in the named
			// read beside its run's members).
			keyed := map[string][]string{
				"ru": {"idx_thread_requests_run_token"}, "rs": {"idx_thread_requests_run_token"},
				"su": {"idx_thread_requests_run_token"}, "ss": {"idx_thread_requests_run_token"},
				"h": {"idx_thread_requests_run_heads"}, "sh": {"sqlite_autoindex_thread_requests_1"},
				"nl": {"idx_thread_requests_spawn_link"}, "nr": {"idx_thread_requests_remote_spawn_target"},
				"uo": {"idx_thread_requests_open_created"},
				// The older open send to the same thread that hides one.
				"og": {"idx_thread_requests_open_send"},
				// The running one a queued row reads its state from.
				"gr": {"idx_thread_requests_open_send"},
			}
			if read.name == "threadAgentTreeSQL" {
				keyed["x"], keyed["nd"] = []string{"sqlite_autoindex_thread_requests_1"}, []string{"sqlite_autoindex_thread_requests_1"}
			} else {
				keyed["nm"], keyed["n"] = []string{"sqlite_autoindex_thread_requests_1"}, []string{"sqlite_autoindex_thread_requests_1"}
				keyed["lm"] = []string{"idx_thread_requests_run_token", "idx_thread_requests_open_created"}
			}
			for alias, indexes := range keyed {
				assertSearches(t, plan, name, alias, indexes)
			}
			if !strings.Contains(text, "SEARCH uo USING INDEX idx_thread_requests_open_created (caller_thread_id=?)") {
				t.Errorf("%s does not read a spawn's untracked open sends among its caller's open requests:\n%s", name, text)
			}
			if read.name == "threadAgentTreeSQL" {
				assertSearches(t, plan, name, "a", arm)
			} else {
				assertSearches(t, plan, name, "sp", []string{"idx_thread_requests_spawn_link"})
			}
			if want := strings.Replace(openSendGroup, "SEARCH og", "SEARCH gr", 1) + ")"; !strings.Contains(text, want) {
				t.Errorf("%s does not read a row's running send by caller and target:\n%s", name, text)
			}
			if !strings.Contains(text, openSendSearch) {
				t.Errorf("%s does not read an older open send by caller, target and time:\n%s", name, text)
			}
			if strings.Contains(text, "settled_at<?") {
				t.Errorf("%s reads the settled history:\n%s", name, text)
			}
			for _, line := range read.want {
				if !strings.Contains(text, line) {
					t.Errorf("%s does not read %q:\n%s", name, line, text)
				}
			}
		}
		// A thread's own state searches the indexes that hold its open work
		// and those of its rows' arms, and climbs the held work by the
		// spawn link.
		name := fmt.Sprintf("threadAgentStateSQL (analyzed %v)", analyzed)
		state := explainPlan(t, s, threadAgentStateSQL, chief, "[]", since)
		assertSearches(t, state, name, "o", []string{"idx_thread_requests_open_created", "idx_thread_requests_nested_caller",
			"idx_thread_requests_open_below"})
		assertSearches(t, state, name, "c", []string{"idx_thread_requests_open_created", "idx_thread_requests_caller_settled",
			"idx_thread_requests_open_below", "sqlite_autoindex_thread_requests_1", "idx_thread_requests_nested_caller",
			"idx_thread_requests_run_open"})
		assertSearches(t, state, name, "ps", []string{"idx_thread_requests_spawn_link"})
		assertSearches(t, state, name, "og", []string{"idx_thread_requests_open_send"})
		if text := planText(state); strings.Contains(text, "settled_at<?") {
			t.Errorf("%s reads the settled history:\n%s", name, text)
		}
		// What a Stop of an open send's row stops, for one row and for each
		// row of a page, and the older send a frame is left out for are each
		// one range of the index.
		for name, plan := range map[string][]planRow{
			fmt.Sprintf("openSendGroupOfSQL (analyzed %v)", analyzed): explainPlan(t, s, openSendGroupOfSQL, "open-000050"),
			fmt.Sprintf("threadAgentStopRowsSQL (analyzed %v)", analyzed): explainPlan(t, s, threadAgentStopRowsSQL(128),
				chief, "[]", since, nil, 0, int64(100), "recent-000050"),
			fmt.Sprintf("threadAgentRowFramesSQL (analyzed %v)", analyzed): explainPlan(t, s, threadAgentRowFramesSQL, "[]", `["child"]`, "local", "[]", 4),
		} {
			assertSearches(t, plan, name, "og", []string{"idx_thread_requests_open_send"})
			if text := planText(plan); !strings.Contains(text, openSendGroup) {
				t.Errorf("%s does not read the open sends by caller and target:\n%s", name, text)
			}
		}
	}
	// A Stop All's page reads each arm through its index from its cursor,
	// with the same parameters, once the planner has statistics.
	stopArms := []string{"idx_thread_requests_open_created", "idx_thread_requests_caller_settled",
		"idx_thread_requests_open_below", "sqlite_autoindex_thread_requests_1", "idx_thread_requests_nested_caller",
		"idx_thread_requests_run_open"}
	stopRows := threadAgentStopRowsSQL(128)
	stop := explainPlan(t, s, stopRows, chief, "[]", since, nil, 0, int64(100), "recent-000050")
	assertSearches(t, stop, "threadAgentStopRowsSQL", "a", stopArms)
	assertSearches(t, stop, "threadAgentStopRowsSQL", "r", []string{"sqlite_autoindex_thread_requests_1"})
	assertSearches(t, stop, "threadAgentStopRowsSQL", "ps", []string{"idx_thread_requests_spawn_link"})
	stopText := planText(stop)
	if strings.Contains(stopText, "settled_at<?") {
		t.Errorf("threadAgentStopRowsSQL reads the settled history:\n%s", stopText)
	}
	for _, line := range append(arms, "SEARCH ps USING INDEX idx_thread_requests_spawn_link (target_thread_id=?)") {
		if !strings.Contains(stopText, strings.TrimSuffix(line, ")")) {
			t.Errorf("threadAgentStopRowsSQL does not read %q:\n%s", line, stopText)
		}
	}
	assertPlanSearches(t, s, "HasOpenThreadRequests", "thread_requests", []string{"idx_thread_requests_caller_settled"},
		hasOpenThreadRequestsSQL, "lead")
	// A live worker's link costs one search, and a frame names each
	// target's link through the same index.
	assertPlanSearches(t, s, "SpawnLinkOf", "link", []string{"idx_thread_requests_spawn_link"}, spawnLinkOfSQL, "child")
	assertPlanSearches(t, s, "threadAgentRowFramesSQL", "link", []string{"idx_thread_requests_spawn_link"},
		threadAgentRowFramesSQL, "[]", `["child"]`, "local", "[]", 4)
}

// Neither tree statement compiles again on a rebind once ANALYZE has
// written statistics: each is compiled after ANALYZE, before and after the
// other on one connection, and run with a new window each time. With
// statistics the planner reads a bound value it compares with an indexed
// column, and a plan that read one expires at every rebind.
func TestThreadAgentTreeCompilesOnceWithStatistics(t *testing.T) {
	t.Parallel()
	for _, namedFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("named first %v", namedFirst), func(t *testing.T) {
			t.Parallel()
			compilesOnceWithStatistics(t, agentTreeEveryKind, namedFirst)
		})
	}
}

func compilesOnceWithStatistics(t *testing.T, shape agentTreeShape, namedFirst bool) {
	s := newTestStore(t)
	chief, since := agentTreeSpawnHistory(t, s, shape)
	mustExec(t, s.db, `ANALYZE`)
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
	reads := []struct {
		name, query string
		args        []any
	}{
		{"the listing", threadAgentTreeSQL(129), []any{chief, "[]", since, 4, 160}},
		{"the named read", threadAgentNamedRowsSQL, []any{chief, "[]", since, 4, 160, `["recent-000050","deep-000100"]`}},
	}
	if namedFirst {
		slices.Reverse(reads)
	}
	for _, read := range reads {
		for shift := range int64(3) {
			args := slices.Clone(read.args)
			args[2] = since + shift
			rows, err := conn.QueryContext(ctx, read.query, args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				t.Fatal(err)
			}
			cache := cacheOf(t, conn)
			cache.mu.Lock()
			el, ok := cache.entries[read.query]
			cache.mu.Unlock()
			if !ok {
				t.Fatalf("%s is not cached", read.name)
			}
			reason, err := cachedStmtRecompiles(el.Value.(*cachedStmt).stmt)
			if err != nil {
				t.Fatal(err)
			}
			if reason != "" {
				t.Fatalf("%s compiles again on its rebind %d after ANALYZE: %s", read.name, shift+1, reason)
			}
		}
	}
}

// The arms list what one predicate would: an open row, one settled
// inside the window, a settled spawn with open work under it locally or on
// another computer. A long settled history adds nothing.
func TestThreadAgentRequestsArmsAgainstAHistory(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, id := range []string{"lead", "child", "grand", "done", "peer"} {
		mustCreateThread(t, s, id)
	}
	seedAgentRequest(t, s, "to-child", "lead", ThreadRequestSpawn, "child", false, 100)
	settleAgentRequest(t, s, "to-child", 200)
	seedAgentRequest(t, s, "to-grand", "child", ThreadRequestSpawn, "grand", false, 110)
	settleAgentRequest(t, s, "to-grand", 210)
	seedAgentRequest(t, s, "grand-open", "grand", ThreadRequestSend, "peer", true, 120)
	seedAgentRequest(t, s, "to-done", "lead", ThreadRequestSpawn, "done", false, 130)
	settleAgentRequest(t, s, "to-done", 230)
	seedAgentRequest(t, s, "remote-open", "lead", ThreadRequestSpawn, "", false, 140)
	mustExec(t, s.db, `UPDATE thread_requests SET target_computer_id = 'pc', target_thread_id = 'far' WHERE token = 'remote-open'`)
	settleAgentRequest(t, s, "remote-open", 240)
	if _, err := s.SetThreadRequestNestedOpen("remote-open", true); err != nil {
		t.Fatal(err)
	}
	seedAgentRequest(t, s, "recent", "lead", ThreadRequestSend, "peer", true, 150)
	settleAgentRequest(t, s, "recent", 5_000)
	seedAgentRequest(t, s, "open-send", "lead", ThreadRequestSend, "peer", true, 160)
	for i := range 300 {
		token := fmt.Sprintf("old-%d", i)
		seedAgentRequest(t, s, token, "lead", ThreadRequestSend, "peer", true, int64(1_000+i))
		settleAgentRequest(t, s, token, int64(2_000+i))
	}
	rows, more, err := s.ListThreadAgentTree(ThreadAgentTreeRead{Root: "lead", SettledSince: 4_000, Depth: 4, Limit: 64, AnswerHead: 1})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range rows {
		got = append(got, row.Token)
	}
	want := []string{"to-child", "to-grand", "grand-open", "remote-open", "recent", "open-send"}
	if !slices.Equal(got, want) || more {
		t.Fatalf("listed %v more=%v; want %v", got, more, want)
	}
}

// GetThreadRequests binds its tokens as one JSON array: a list of any
// length runs the statement the first list compiled.
func TestGetThreadRequestsSharesOneStatement(t *testing.T) {
	s, counts := openObservedStore(t)
	mustCreateThread(t, s, "lead")
	for i := range 4 {
		seedThreadRequest(t, s, fmt.Sprintf("tok-%d", i), "lead", ThreadRequestSend, int64(i))
	}
	compiled := func() map[string]bool {
		texts := map[string]bool{}
		for key := range counts.snapshot() {
			if key.use == sqlPrepared && strings.Contains(key.query, "FROM thread_requests") {
				texts[key.query] = true
			}
		}
		return texts
	}
	got, err := s.GetThreadRequests([]string{"tok-0"})
	if err != nil || len(got) != 1 {
		t.Fatalf("one token: %d rows, %v", len(got), err)
	}
	first := compiled()
	for n := 2; n <= 4; n++ {
		tokens := []string{"missing"}
		for i := range n {
			tokens = append(tokens, fmt.Sprintf("tok-%d", i))
		}
		got, err := s.GetThreadRequests(tokens)
		if err != nil || len(got) != n {
			t.Fatalf("%d tokens: %d rows, %v", n, len(got), err)
		}
	}
	for text := range compiled() {
		if !first[text] {
			t.Errorf("a longer token list compiled a statement the first did not:\n%s", text)
		}
	}
}

// With nothing past the floor the sweep reads the oldest ages through
// their indexes and writes nothing: no statement, no transaction.
func TestThreadRequestSweepSkipsWithNothingPastTheFloor(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustCreateThread(t, s, "lead")
	for i := range 50 {
		token := fmt.Sprintf("tok-%d", i)
		seedAgentRequest(t, s, token, "lead", ThreadRequestSend, "peer", false, 1_000+int64(i))
		settleAgentRequest(t, s, token, 2_000+int64(i))
	}
	writes, commits := s.WriteCount(), s.CommitCount()
	swept, _, err := s.DeleteThreadRequestsBefore(1_500, everySpawnRests(t, s, 1_500))
	if err != nil || swept != 0 {
		t.Fatalf("sweep = %d, %v", swept, err)
	}
	if w, c := s.WriteCount()-writes, s.CommitCount()-commits; w != 0 || c != 0 {
		t.Fatalf("a sweep with nothing due wrote %d statements in %d transactions", w, c)
	}
	rested := `[]`
	probe := `SELECT EXISTS (SELECT 1 FROM thread_requests WHERE ` + requestPastFloorSQL + `)`
	assertPlanSearches(t, s, "the request floor probe", "thread_requests", []string{"idx_thread_requests_age"}, probe, int64(1), rested)
	probe = `SELECT EXISTS (SELECT 1 FROM thread_request_receipts WHERE ` + receiptPastFloorSQL + `)`
	assertPlanSearches(t, s, "the receipt floor probe", "thread_request_receipts", []string{"idx_thread_request_receipts_age"}, probe, int64(1), rested)
	// The lineage probe walks the lineage rows alone, one per spawned
	// thread that outlived the floor, in their own index.
	probe = `SELECT EXISTS (SELECT 1 FROM thread_requests WHERE ` + orphanLineageSQL + `)`
	for _, r := range explainPlan(t, s, probe) {
		if strings.Contains(r.detail, " thread_requests") && r.detail != "SCAN thread_requests USING COVERING INDEX idx_thread_requests_lineage" {
			t.Errorf("the lineage probe reads %q, want only idx_thread_requests_lineage", r.detail)
		}
	}
	assertPlanSearches(t, s, "the request delete", "thread_requests", []string{"idx_thread_requests_age"},
		`DELETE FROM thread_requests WHERE `+requestPastFloorSQL+` AND NOT (`+spawnLineageSQL+`)`, int64(1), rested)
}

// Past the floor the sweep still does all it did: a settled request and
// its receipt go, a spawn whose thread exists is kept as lineage, an open
// request stays, and a lineage row whose thread is gone goes.
func TestThreadRequestSweepAfterTheSkip(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, id := range []string{"lead", "child", "gone"} {
		mustCreateThread(t, s, id)
	}
	seedAgentRequest(t, s, "old-send", "lead", ThreadRequestSend, "child", false, 10)
	settleAgentRequest(t, s, "old-send", 20)
	if _, _, err := s.AcceptThreadRequestReceipt(ThreadRequestReceipt{Token: "old-send", OwnerDeviceID: "local", Kind: ThreadRequestSend, TargetThreadID: "child", CreatedAt: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleLocalThreadRequest("old-send", ThreadReceiptOpenStates(), ThreadRequestSettlement{State: ThreadReceiptFinished, SettledAt: 20}, ThreadRequestFinished); err != nil {
		t.Fatal(err)
	}
	seedAgentRequest(t, s, "old-spawn", "lead", ThreadRequestSpawn, "child", false, 10)
	settleAgentRequest(t, s, "old-spawn", 20)
	seedAgentRequest(t, s, "orphan-spawn", "lead", ThreadRequestSpawn, "gone", false, 10)
	settleAgentRequest(t, s, "orphan-spawn", 20)
	seedAgentRequest(t, s, "open", "lead", ThreadRequestSend, "child", false, 10)

	swept, _, err := s.DeleteThreadRequestsBefore(1_000, everySpawnRests(t, s, 1_000))
	if err != nil {
		t.Fatal(err)
	}
	// old-send, its receipt and orphan-spawn (its thread exists yet, so
	// it is kept as lineage first) plus old-spawn kept.
	if swept != 4 {
		t.Errorf("swept = %d, want old-send, its receipt and the two spawns kept as lineage", swept)
	}
	if err := s.DeleteThread("gone"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DeleteThreadRequestsBefore(1_000, everySpawnRests(t, s, 1_000)); err != nil {
		t.Fatal(err)
	}
	var tokens []string
	rows, err := s.db.Query(`SELECT token || ':' || lineage_only FROM thread_requests ORDER BY token`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"old-spawn:1", "open:0"}; !slices.Equal(tokens, want) {
		t.Errorf("rows left = %v, want %v", tokens, want)
	}
	if _, found, err := s.GetThreadRequestReceipt("old-send"); err != nil || found {
		t.Errorf("the receipt past the floor stayed: %v %v", found, err)
	}
}

// Every per-thread read and write of agent_wakes goes through
// idx_agent_wakes_thread.
func TestAgentWakesSearchByThread(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for what, query := range map[string]string{
		"the live count":     `SELECT count(*) FROM agent_wakes WHERE thread_id = ? AND state <> 'cancelled'`,
		"the label lookup":   `SELECT id FROM agent_wakes WHERE thread_id = ? AND label = 'x' ORDER BY created_at LIMIT 1`,
		"the listing":        `SELECT id FROM agent_wakes WHERE thread_id = ? AND state IN ('armed','running') ORDER BY label`,
		"the thread cancel":  `UPDATE agent_wakes SET state = 'cancelled' WHERE thread_id = ? AND state IN ('armed','running')`,
		"the cancelled cap":  `DELETE FROM agent_wakes WHERE thread_id = ? AND state = 'cancelled' AND id NOT IN (SELECT id FROM agent_wakes WHERE thread_id = ? AND state = 'cancelled' ORDER BY created_at DESC, id DESC LIMIT 16)`,
		"the thread cascade": `DELETE FROM agent_wakes WHERE thread_id = ?`,
	} {
		args := []any{"t"}
		if strings.Count(query, "?") == 2 {
			args = append(args, "t")
		}
		assertPlanSearches(t, s, what, "agent_wakes", []string{"idx_agent_wakes_thread"}, query, args...)
	}
}

// The boot's seed of the threads not at rest reads each durable source once,
// each through an index that holds only its live rows: a search of the
// live states, or the whole of a partial index whose predicate is the live
// rows, so no read walks a source's history.
func TestTheLiveWorkerSeedReadsOnlyLiveRows(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	assertPlanSearches(t, s, "the live wakes", "agent_wakes", []string{"idx_agent_wakes_due"}, threadsWithLiveAgentWakesSQL)
	for _, read := range []struct{ what, table, index, query string }{
		{"the open reminders", "thread_requests", "idx_thread_requests_due", threadsWithOpenRemindersSQL},
		{"the pending remote jobs", "remote_watches", "idx_remote_watches_pending", remoteWatchThreadIDsSQL},
	} {
		plan := explainPlan(t, s, read.query)
		reads := 0
		for _, r := range plan {
			fields := strings.Fields(r.detail)
			if len(fields) < 2 || (fields[0] != "SCAN" && fields[0] != "SEARCH") || fields[1] != read.table {
				continue
			}
			reads++
			if !strings.Contains(r.detail, " INDEX "+read.index) {
				t.Errorf("%s reads %s through %q, want the partial index %s:\n%s", read.what, read.table, r.detail, read.index, planText(plan))
			}
		}
		if reads == 0 {
			t.Errorf("%s never reads %s:\n%s", read.what, read.table, planText(plan))
		}
	}
}

// A cancel keeps none of what its wakes carried, and a thread keeps its
// newest MaxCancelledAgentWakesPerThread cancelled rows, by label or all at
// once.
func TestCancelledAgentWakesAreBoundedAndEmpty(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustCreateThread(t, s, "t")
	register := func(label string, at int64) AgentWake {
		t.Helper()
		row, err := s.RegisterAgentWake(AgentWake{ID: "w-" + label, ThreadID: "t", Kind: AgentWakeWatch, Label: label,
			Command: "true", IntervalSeconds: 60, NextAt: 1, CreatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.NoteAgentWakeUndelivered(row.ID, "not delivered", strings.Repeat("o", 1024)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.NoteAgentWakeStderr(row.ID, "err"); err != nil {
			t.Fatal(err)
		}
		return row
	}
	for i := range MaxCancelledAgentWakesPerThread + 4 {
		label := fmt.Sprintf("l%02d", i)
		register(label, int64(i+1))
		if _, cancelled, err := s.CancelAgentWake("t", label, "", "cancelled"); err != nil || !cancelled {
			t.Fatalf("cancel %s: %v %v", label, cancelled, err)
		}
	}
	cancelledRows := func() int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM agent_wakes WHERE thread_id = 't' AND state = 'cancelled'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Each cancel by label prunes on its own.
	if n := cancelledRows(); n != MaxCancelledAgentWakesPerThread {
		t.Fatalf("after cancels by label the thread keeps %d cancelled rows, want %d", n, MaxCancelledAgentWakesPerThread)
	}
	for i := range 3 {
		register(fmt.Sprintf("bulk%d", i), int64(100+i))
	}
	if ids, err := s.CancelAgentWakesForThread("t", "", "archived"); err != nil || len(ids) != 3 {
		t.Fatalf("thread cancel = %v, %v", ids, err)
	}
	var count, kept int
	if err := s.db.QueryRow(`SELECT count(*), coalesce(sum(length(last_output) + length(last_stderr)), 0) FROM agent_wakes WHERE thread_id = 't'`).Scan(&count, &kept); err != nil {
		t.Fatal(err)
	}
	if count != MaxCancelledAgentWakesPerThread || kept != 0 {
		t.Fatalf("thread keeps %d cancelled rows with %d bytes of output, want %d and none", count, kept, MaxCancelledAgentWakesPerThread)
	}
	// The newest stay: the three cancelled together and the latest by label.
	if _, found, err := s.GetAgentWake("w-bulk2"); err != nil || !found {
		t.Fatalf("the newest cancelled row went: %v %v", found, err)
	}
	if _, found, err := s.GetAgentWake("w-l00"); err != nil || found {
		t.Fatalf("the oldest cancelled row stayed: %v %v", found, err)
	}
	// A kept label still revives with its id.
	if row, err := s.RegisterAgentWake(AgentWake{ID: "fresh", ThreadID: "t", Kind: AgentWakeLoop, Label: "l19", IntervalSeconds: 60, NextAt: 1}); err != nil || row.ID != "w-l19" {
		t.Fatalf("revive = %+v, %v", row, err)
	}
}

// A watch goes with the thread that receives its completion, so a deleted
// thread's pending watch is not in the watcher's due list.
func TestRemoteWatchesGoWithTheirThread(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	threadID := uuid.NewString()
	mustCreateThread(t, s, threadID)
	w := RemoteWatch{ComputerID: uuid.NewString(), RequestID: uuid.NewString(), ThreadID: threadID, Fingerprint: strings.Repeat("a", 64), Label: "job"}
	if _, err := s.RegisterRemoteWatch(w); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteThread(threadID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRemoteWatch(w.ComputerID, w.RequestID); err != sql.ErrNoRows {
		t.Fatalf("the watch outlived its thread: %v", err)
	}
	due, err := s.ListRemoteWatches("", 1<<62, 32)
	if err != nil || len(due) != 0 {
		t.Fatalf("due = %+v, %v", due, err)
	}
	if _, err := s.RegisterRemoteWatch(RemoteWatch{ComputerID: uuid.NewString(), RequestID: uuid.NewString(), ThreadID: uuid.NewString(), Fingerprint: strings.Repeat("a", 64)}); err == nil {
		t.Fatal("a watch was registered for a thread that does not exist")
	}
}

// The sweep deletes a watch with nothing left to deliver once it is past
// the floor; a pending watch or an unconfirmed completion stays. With
// nothing past it, it writes nothing.
func TestRemoteWatchRetention(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	threadID := uuid.NewString()
	mustCreateThread(t, s, threadID)
	watch := func(notification string, confirmed any, created int64) string {
		t.Helper()
		id := uuid.NewString()
		mustExec(t, s.db, `INSERT INTO remote_watches (computer_id, request_id, thread_id, launched_in_thread_id, fingerprint, label, notification, confirmed_at, created_at)
			VALUES ('pc', ?, ?, ?, ?, 'job', ?, ?, ?)`, id, threadID, threadID, strings.Repeat("a", 64), notification, confirmed, created)
		return id
	}
	old := []string{watch("dismissed", nil, 10), watch("queued", int64(20), 10)}
	kept := []string{watch("pending", nil, 10), watch("queued", nil, 10), watch("dismissed", nil, 5_000)}
	writes, commits := s.WriteCount(), s.CommitCount()
	if swept, err := s.DeleteRemoteWatchesBefore(5); err != nil || swept != 0 {
		t.Fatalf("early sweep = %d, %v", swept, err)
	}
	if w, c := s.WriteCount()-writes, s.CommitCount()-commits; w != 0 || c != 0 {
		t.Fatalf("a sweep with nothing due wrote %d statements in %d transactions", w, c)
	}
	if swept, err := s.DeleteRemoteWatchesBefore(1_000); err != nil || swept != int64(len(old)) {
		t.Fatalf("sweep = %d, %v; want %d", swept, err, len(old))
	}
	for _, id := range old {
		if _, err := s.GetRemoteWatch("pc", id); err != sql.ErrNoRows {
			t.Errorf("finished watch %s stayed: %v", id, err)
		}
	}
	for _, id := range kept {
		if _, err := s.GetRemoteWatch("pc", id); err != nil {
			t.Errorf("watch %s went: %v", id, err)
		}
	}
	assertPlanSearches(t, s, "the watch sweep", "remote_watches", []string{"idx_remote_watches_done"},
		`DELETE FROM remote_watches WHERE `+remoteWatchDoneSQL+` AND created_at < ?`, int64(1))
}

func TestThreadsWithActiveSummaryAndExtrasUseIndexes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	threadID := uuid.NewString()
	mustCreateThread(t, s, threadID)

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			mustExec(t, s.db, `ANALYZE`)
		}
		summaryPlan := explainPlan(t, s, threadsWithActiveSummarySQL(129), "", "[]", `["mem-thread"]`)
		assertSearches(t, summaryPlan, "ThreadsWithActiveSummary", "items", []string{"idx_items_running_bg_tool_calls"})
		assertSearches(t, summaryPlan, "ThreadsWithActiveSummary", "rw", []string{"idx_remote_watches_thread"})
		assertSearches(t, summaryPlan, "ThreadsWithActiveSummary", "aw", []string{"idx_agent_wakes_thread"})
		assertSearches(t, summaryPlan, "ThreadsWithActiveSummary", "rem", []string{"idx_thread_requests_open_created"})
		assertSearches(t, summaryPlan, "ThreadsWithActiveSummary", "w", []string{"idx_work_items_origin_thread"})

		extrasPlan := explainPlan(t, s, countThreadBackgroundTrayExtrasSQL, threadID)
		assertSearches(t, extrasPlan, "CountThreadBackgroundTrayExtras", "rw", []string{"idx_remote_watches_thread"})
		assertSearches(t, extrasPlan, "CountThreadBackgroundTrayExtras", "aw", []string{"idx_agent_wakes_thread"})
		assertSearches(t, extrasPlan, "CountThreadBackgroundTrayExtras", "rem", []string{"idx_thread_requests_open_created"})
		assertSearches(t, extrasPlan, "CountThreadBackgroundTrayExtras", "w", []string{"idx_work_items_origin_thread"})

		assertPlanSearches(t, s, "HasTurnNonUserItems", "items", []string{"idx_items_thread_turn_item_unique"}, hasTurnNonUserItemsSQL, threadID, 0)
	}
}
