package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// releaseUnused finalizes the statements that have not run since the
// previous call and keeps the rest, a busy one included, with the pool's
// statement count following each change exactly.
func TestReleaseUnusedFinalizesStatementsUnusedSinceThePreviousCall(t *testing.T) {
	stmts := new(stmtCacheStats)
	db, err := openPool(poolDSN(newTestStorePath(t), readerConnPragmas), &connGate{}, nil, nil, nil, stmts)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	cache := cacheOf(t, conn)
	run := func(i int) {
		t.Helper()
		var v int
		if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT %d", i)).Scan(&v); err != nil || v != i {
			t.Fatalf("SELECT %d = %d, %v", i, v, err)
		}
	}
	held := func() []string {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		var queries []string
		for el := cache.order.Front(); el != nil; el = el.Next() {
			queries = append(queries, el.Value.(*cachedStmt).query)
		}
		if int64(len(queries)) != stmts.entries.Load() {
			t.Fatalf("the pool counts %d statements, the cache holds %d", stmts.entries.Load(), len(queries))
		}
		return queries
	}
	release := func(want int, wantHeld ...int) {
		t.Helper()
		var released int
		if err := conn.Raw(func(dc any) error {
			var err error
			released, err = dc.(*stmtCacheConn).releaseUnused()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		got := held()
		var wantQueries []string
		for _, i := range wantHeld {
			wantQueries = append(wantQueries, fmt.Sprintf("SELECT %d", i))
		}
		if released != want || fmt.Sprint(got) != fmt.Sprint(wantQueries) {
			t.Fatalf("released %d, holds %q; want %d, %q", released, got, want, wantQueries)
		}
	}

	for i := range 10 {
		run(9 - i)
	}
	// Every statement ran since it was compiled.
	release(0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	for i := range 5 {
		run(4 - i)
	}
	busy, err := conn.QueryContext(ctx, "SELECT 9")
	if err != nil {
		t.Fatal(err)
	}
	// Runs before the connection's cleanup, which waits for open rows.
	t.Cleanup(func() {
		if err := busy.Close(); err != nil {
			t.Error(err)
		}
	})
	release(4, 9, 0, 1, 2, 3, 4)
	if err := busy.Close(); err != nil {
		t.Fatal(err)
	}
	// 0-4 last ran before the previous call; 9 was running during it.
	release(5, 9)
	release(1)
	misses := stmts.misses.Load()
	run(3)
	if got := stmts.misses.Load() - misses; got != 1 {
		t.Fatalf("a finalized statement ran with %d compiles, want 1", got)
	}
	held()
}

// ReleaseIdleMemory trims the writer and the idle read connections in place:
// the first call keeps what ran since the store opened, a statement that
// runs between two calls survives the second, and the rest is finalized.
// The connections stay open and serve the next reads and writes.
func TestReleaseIdleMemoryTrimsEveryConnectionInPlace(t *testing.T) {
	s := newTestStore(t)
	ids := localHistoryFixture(t, s, "idle", 30)
	for range 3 {
		runReadFanOut(t, s, "idle", ids[3])
	}
	// The checkpointer holds a read connection while it runs; with it
	// stopped, every read connection is idle at each call.
	s.stopCheckpointer()
	before := s.PoolStats()
	if before.Writer.CachedStatements == 0 || before.Reader.CachedStatements == 0 || before.Reader.OpenConns < 2 {
		t.Fatalf("the workload cached nothing: %+v", before)
	}
	release := func() PoolStats {
		t.Helper()
		if err := s.ReleaseIdleMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s.PoolStats()
	}
	if got := release(); got.Writer.CachedStatements != before.Writer.CachedStatements || got.Reader.CachedStatements != before.Reader.CachedStatements {
		t.Fatalf("the first call finalized statements that ran since the store opened: %+v, before %+v", got, before)
	}
	write := func() {
		t.Helper()
		if _, err := s.UpdateItemFields("idle", ids[7], ItemPartialUpdate{Summary: new(fmt.Sprint("summary ", s.WriteCount()))}); err != nil {
			t.Fatal(err)
		}
	}
	write()
	kept := release()
	if kept.Writer.CachedStatements == 0 || kept.Writer.CachedStatements >= before.Writer.CachedStatements {
		t.Fatalf("the second call kept %d of %d writer statements; want the update's alone", kept.Writer.CachedStatements, before.Writer.CachedStatements)
	}
	if kept.Reader.CachedStatements != 0 {
		t.Fatalf("read connections kept %d statements no read ran since the previous call", kept.Reader.CachedStatements)
	}
	if kept.Writer.OpenConns != 1 || kept.Reader.OpenConns != before.Reader.OpenConns {
		t.Fatalf("a connection closed: %+v, before %+v", kept, before)
	}
	write()
	if after := s.PoolStats(); after.Writer.StatementMisses != kept.Writer.StatementMisses {
		t.Fatalf("the update compiled %d statements again after the trim kept them", after.Writer.StatementMisses-kept.Writer.StatementMisses)
	}
	if got := release(); got.Writer.CachedStatements != kept.Writer.CachedStatements {
		t.Fatalf("writer statements %d, want the update's %d", got.Writer.CachedStatements, kept.Writer.CachedStatements)
	}
	if got := release(); got.Writer.CachedStatements != 0 {
		t.Fatalf("the writer kept %d statements unused since the previous call", got.Writer.CachedStatements)
	}
	runReadFanOut(t, s, "idle", ids[3])
	write()
}

// A store without a read pool trims its one connection.
func TestReleaseIdleMemoryOnAMemoryStore(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := s.SetUIState("client:test", map[string]string{"k": "v"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ReleaseIdleMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.PoolStats(); got.Writer.CachedStatements != 0 || got.Writer.OpenConns != 1 || got.Reader != (ConnPoolStats{}) {
		t.Fatalf("pool stats after two calls: %+v", got)
	}
	if got, err := s.GetUIState("client:test"); err != nil || got["k"] != "v" {
		t.Fatalf("read after the trim: %v, %v", got, err)
	}
}

// ReleaseIdleMemory running alongside reads and writes leaves the pools'
// statement counts exact: each pool's count returns to zero when its
// connections close. Run it with -race.
func TestReleaseIdleMemoryKeepsStatementCountsExactUnderLoad(t *testing.T) {
	s, err := NewWithOptions(newTestStorePath(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	ids := localHistoryFixture(t, s, "load", 30)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	stop := make(chan struct{})
	for g := range 3 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				summary := fmt.Sprintf("load %d %d", g, i)
				if _, err := s.UpdateItemFields("load", ids[g], ItemPartialUpdate{Summary: &summary}); err != nil {
					errs <- err
					return
				}
				if _, _, err := s.GetThreadItem("load", ids[i%len(ids)]); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	for range 200 {
		if err := s.ReleaseIdleMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	writer, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cache := cacheOf(t, writer)
	cache.mu.Lock()
	held := cache.order.Len()
	cache.mu.Unlock()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.PoolStats().Writer.CachedStatements; got != int64(held) {
		t.Fatalf("the writer pool counts %d statements, its cache holds %d", got, held)
	}
	closed = true
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.PoolStats(); got.Writer.CachedStatements != 0 || got.Reader.CachedStatements != 0 {
		t.Fatalf("statement counts drifted: %+v after every connection closed", got)
	}
}

// An active workload with an idle trim between its rounds runs its
// statements from the cache: the writer serves at least 99% of runs
// without compiling.
func TestActiveWorkloadKeepsTheStatementCacheHot(t *testing.T) {
	s := newTestStore(t)
	round := func(i int) {
		t.Helper()
		thread := fmt.Sprintf("active-%d", i)
		mustCreateThread(t, s, thread)
		var batch ThreadHistoryBatch
		for j := range 1 + i%23 {
			batch.Rows = append(batch.Rows, HistoryRow{Item: Item{ID: fmt.Sprintf("r-%d", j), ItemIndex: j,
				Kind: "assistant_text", Role: "assistant", Status: "completed", Summary: "active words", CreatedAt: 1}})
		}
		if err := s.InsertThreadHistory(thread, batch); err != nil {
			t.Fatal(err)
		}
		summary := fmt.Sprint("edited ", i)
		if _, err := s.UpdateItemFields(thread, "r-0", ItemPartialUpdate{Summary: &summary}); err != nil {
			t.Fatal(err)
		}
		runReadFanOut(t, s, thread, "r-0")
		if _, err := s.SearchThreads("active", ThreadSearchFilter{ThreadIDs: []string{thread}}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReleaseIdleMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	round(0)
	before := s.PoolStats().Writer
	for i := 1; i <= 40; i++ {
		round(i)
	}
	after := s.PoolStats().Writer
	hits, misses := after.StatementHits-before.StatementHits, after.StatementMisses-before.StatementMisses
	if rate := float64(hits) / float64(hits+misses); rate < 0.99 {
		t.Fatalf("writer hit rate %.4f (%d hits, %d misses), want at least 0.99", rate, hits, misses)
	}
}

// A store whose file a restore or the conversion owns is not idle:
// ReleaseIdleMemory trims nothing and returns at once.
func TestReleaseIdleMemorySkipsAStoreWhoseFileIsOwned(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "owned")
	for range 2 {
		if err := s.ReleaseIdleMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	mustCreateThread(t, s, "owned-2")
	before := s.PoolStats().Writer.CachedStatements
	s.fileMu.Lock()
	done := make(chan error, 1)
	go func() { done <- s.ReleaseIdleMemory(t.Context()) }()
	select {
	case err := <-done:
		s.fileMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		s.fileMu.Unlock()
		t.Fatal("ReleaseIdleMemory waited for the file a restore or conversion owns")
	}
	// The skipped call cleared no mark: the next call keeps every
	// statement and the one after finalizes them.
	for _, want := range []int64{before, 0} {
		if err := s.ReleaseIdleMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := s.PoolStats().Writer.CachedStatements; before == 0 || got != want {
			t.Fatalf("writer statements %d, want %d of %d", got, want, before)
		}
	}
}

// A call whose context has no deadline stops waiting for a connection
// after releaseIdleMemoryWait, so it cannot hold the connections it took.
func TestReleaseIdleMemoryBoundsItsWaitWithoutADeadline(t *testing.T) {
	s, err := NewWithOptions(newTestStorePath(t), Options{idleTrimWait: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	writer, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.ReleaseIdleMemory(context.Background()) }()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
	}
	if closeErr := writer.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReleaseIdleMemory with the writer held = %v, want the bounded wait's deadline", err)
	}
}

// PRAGMA shrink_memory on the writer frees every connection's unpinned
// pages: the page caches share one budget.
func TestReleaseIdleMemoryEmptiesEveryPageCache(t *testing.T) {
	s := newTestStore(t)
	s.stopCheckpointer()
	ctx := t.Context()
	mustExec(t, s.db, `CREATE TABLE zz_idle_pages (b BLOB)`)
	// About 400 KB, within each connection's share of the budget.
	mustExec(t, s.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100)
		INSERT INTO zz_idle_pages (b) SELECT randomblob(3000) FROM n`)
	takeAll := func() []*sql.Conn {
		t.Helper()
		writer, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns := []*sql.Conn{writer}
		for range readPoolConns {
			conn, err := s.read.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, conn)
		}
		return conns
	}
	cacheUsed := func(conns []*sql.Conn) []int {
		t.Helper()
		used := make([]int, len(conns))
		for i, conn := range conns {
			var err error
			if used[i], err = connCacheUsed(conn); err != nil {
				t.Fatal(err)
			}
		}
		return used
	}
	returnAll := func(conns []*sql.Conn) {
		t.Helper()
		for _, conn := range conns {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	conns := takeAll()
	for _, conn := range conns {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT sum(length(b)) FROM zz_idle_pages`).Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	before := cacheUsed(conns)
	returnAll(conns)
	if err := s.ReleaseIdleMemory(ctx); err != nil {
		t.Fatal(err)
	}
	conns = takeAll()
	after := cacheUsed(conns)
	returnAll(conns)
	for i := range conns {
		if before[i] < 256<<10 || after[i] > 32<<10 {
			t.Fatalf("connection %d (0 is the writer) held %d KiB of pages, %d KiB after ReleaseIdleMemory", i, before[i]>>10, after[i]>>10)
		}
	}
}
