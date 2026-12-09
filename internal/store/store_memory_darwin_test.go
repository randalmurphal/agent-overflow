//go:build darwin && cgo

package store

import (
	"bytes"
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"

	"agent-overflow/internal/testutil/procstate"
)

// TestStoreSQLiteBurstReleasesDarwinPhysFootprint exercises a real SQLite
// allocation burst through Store (modernc.org/sqlite -> modernc.org/libc ->
// modernc.org/memory) and verifies that Darwin phys_footprint drops once
// SQLite frees its transient slabs back to modernc.org/memory's pool.
//
// Do not mark t.Parallel: task_info(TASK_VM_INFO) measures the whole test
// process, so concurrent tests would add unrelated footprint noise.
func TestStoreSQLiteBurstReleasesDarwinPhysFootprint(t *testing.T) {
	stabilize := func() {
		runtime.GC()
		debug.FreeOSMemory()
		runtime.GC()
		debug.FreeOSMemory()
	}
	readVM := func() procstate.DarwinVMInfo {
		t.Helper()
		return procstate.ReadDarwinVMInfo(t)
	}

	// Warm the migrated template and baseline SQLite state before measuring.
	s, err := seededTestTemplate.open(t.Context(), filepath.Join(t.TempDir(), "burst.sqlite"))
	if err != nil {
		t.Fatalf("open scratch store: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			if closeErr := s.Close(); closeErr != nil {
				t.Errorf("close scratch store: %v", closeErr)
			}
		}
	})

	const (
		rowCount    = 96
		payloadSize = 512 << 10 // 512 KiB each -> 48 MiB stored payloads
	)

	mustCreateThread(t, s, "mem-burst")
	{
		payloadBuf := bytes.Repeat([]byte("abcdefgh"), payloadSize/8)
		for i := range rowCount {
			payloadData := make([]byte, payloadSize)
			copy(payloadData, payloadBuf)
			payloadData[0] = byte(i)
			payloadData[payloadSize-1] = byte(^i)

			pid := fmt.Sprintf("p-%03d", i)
			item := Item{
				ID:        fmt.Sprintf("item-%03d", i),
				ThreadID:  "mem-burst",
				TurnIndex: 0,
				ItemIndex: i,
				Kind:      "command_result",
				Role:      "assistant",
				PayloadID: pid,
				CreatedAt: int64(i + 1),
			}
			payload := Payload{
				ID:        pid,
				Data:      payloadData,
				CreatedAt: int64(i + 1),
			}
			if err := s.InsertItemWithPayload(item, payload); err != nil {
				t.Fatalf("InsertItemWithPayload #%d: %v", i, err)
			}
		}
	}

	// Configure a large cache and in-memory temp store on this scratch writer
	// connection so the ORDER BY query below holds tens of MiB of SQLite C-heap
	// buffers simultaneously, then release them via PRAGMA shrink_memory + Close.
	if _, err := s.db.ExecContext(t.Context(), `PRAGMA temp_store = MEMORY`); err != nil {
		t.Fatalf("PRAGMA temp_store: %v", err)
	}
	if _, err := s.db.ExecContext(t.Context(), `PRAGMA cache_size = -65536`); err != nil {
		t.Fatalf("PRAGMA cache_size: %v", err)
	}

	stabilize()
	base := readVM()

	// Force SQLite to read and sort all 48 MiB of payloads in memory, holding
	// active page-cache and sorter slabs while the cursor is open.
	rows, err := s.db.QueryContext(t.Context(), `
		SELECT id, data
		FROM payloads
		WHERE thread_id = ?
		ORDER BY substr(data, 1, 1) DESC, id DESC`, "mem-burst")
	if err != nil {
		t.Fatalf("burst query: %v", err)
	}
	seen := 0
	var peak procstate.DarwinVMInfo
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			_ = rows.Close()
			t.Fatalf("scan row #%d: %v", seen, err)
		}
		if len(data) != payloadSize {
			_ = rows.Close()
			t.Fatalf("row %s payload len = %d, want %d", id, len(data), payloadSize)
		}
		if seen == 0 {
			stabilize()
			peak = readVM()
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("rows.Err: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if seen != rowCount {
		t.Fatalf("scanned %d rows, want %d", seen, rowCount)
	}

	// Release SQLite's page cache and close the scratch store so SQLite returns
	// all burst allocations to modernc.org/memory's retained pool.
	if _, err := s.db.ExecContext(t.Context(), `PRAGMA shrink_memory`); err != nil {
		t.Fatalf("PRAGMA shrink_memory: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("s.Close: %v", err)
	}
	closed = true

	stabilize()
	after := readVM()

	peakGain := int64(peak.PhysFootprint) - int64(base.PhysFootprint)
	dropped := int64(peak.PhysFootprint) - int64(after.PhysFootprint)
	reusableGain := int64(after.Reusable) - int64(peak.Reusable)
	retained := int64(after.PhysFootprint) - int64(base.PhysFootprint)

	t.Logf("SQLite 48 MiB burst: base=%d MiB, peak=%d MiB (+%d MiB), after=%d MiB (dropped=%d MiB, retained=+%d MiB), reusableGain=%d MiB",
		base.PhysFootprint>>20,
		peak.PhysFootprint>>20, peakGain>>20,
		after.PhysFootprint>>20, dropped>>20, retained>>20,
		reusableGain>>20,
	)

	if peakGain < 32<<20 {
		t.Fatalf("SQLite burst did not enter phys_footprint as expected: peakGain=%d MiB, want >= 32 MiB", peakGain>>20)
	}

	// With MADV_FREE_REUSABLE, modernc.org/memory releases pooled slabs past
	// the 4 MiB hot window per size class, dropping phys_footprint by > half
	// the burst. With MADV_DONTNEED on Darwin, dropped stays near 0 MiB.
	minDrop := peakGain / 2
	if dropped < minDrop {
		t.Fatalf("phys_footprint dropped only %d MiB after SQLite burst (peak=%d MiB -> after=%d MiB), want >= %d MiB",
			dropped>>20, peak.PhysFootprint>>20, after.PhysFootprint>>20, minDrop>>20)
	}
}

// TestReleaseIdleMemoryReturnsDarwinPhysFootprint holds a 64 MiB burst of
// table pages in the writer's page cache, with the writer's statement
// cache filled, and requires ReleaseIdleMemory to return phys_footprint to
// near its level before the burst while the store stays open. The
// footprint read between the burst and the call shows the memory stays
// held without it. The writer's cache_size is raised so the page cache
// holds the whole burst: at the production size it holds fewer pages, not
// different ones. The rows fit in their pages because SQLite reads
// overflow pages from the file around the page cache. One warm-up burst and
// release establishes steady-state process baseline (SQLite schema/template
// structures) before measuring the repeated-burst cycle.
//
// Do not mark t.Parallel: phys_footprint measures the whole test process.
func TestReleaseIdleMemoryReturnsDarwinPhysFootprint(t *testing.T) {
	stabilize := func() {
		runtime.GC()
		debug.FreeOSMemory()
		runtime.GC()
		debug.FreeOSMemory()
	}
	s, err := seededTestTemplate.open(t.Context(), filepath.Join(t.TempDir(), "idle.sqlite"))
	if err != nil {
		t.Fatalf("open scratch store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close scratch store: %v", err)
		}
	})
	mustExec(t, s.db, `PRAGMA cache_size = -131072`)
	// burst writes 64 MiB of 3000-byte rows, one per 4 KiB page, to a new
	// table and fills the writer's statement cache with reads of it.
	burst := func(table string) {
		t.Helper()
		mustExec(t, s.db, `CREATE TABLE `+table+` (data BLOB NOT NULL)`)
		mustExec(t, s.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 16384)
INSERT INTO `+table+` (data) SELECT randomblob(3000) FROM n`)
		for i := range stmtCacheSize - 8 {
			var n int
			if err := s.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE rowid > %d`, table, i)).Scan(&n); err != nil {
				t.Fatal(err)
			}
		}
	}
	release := func() {
		t.Helper()
		if err := s.ReleaseIdleMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	burst("warm_burst")
	release()
	stabilize()
	base := procstate.ReadDarwinVMInfo(t)

	burst("idle_burst")
	stabilize()
	held := procstate.ReadDarwinVMInfo(t)

	release()
	if cached := s.PoolStats().Writer.CachedStatements; cached != 0 {
		t.Fatalf("the writer kept %d statements", cached)
	}
	stabilize()
	after := procstate.ReadDarwinVMInfo(t)

	heldGain := int64(held.PhysFootprint) - int64(base.PhysFootprint)
	retained := int64(after.PhysFootprint) - int64(base.PhysFootprint)
	t.Logf("64 MiB burst: base=%d MiB, held=%d MiB (+%d MiB), after ReleaseIdleMemory=%d MiB (retained %+d MiB)",
		base.PhysFootprint>>20, held.PhysFootprint>>20, heldGain>>20, after.PhysFootprint>>20, retained>>20)
	if heldGain < 48<<20 {
		t.Fatalf("the burst held only %d MiB after it ended; the test cannot show a release", heldGain>>20)
	}
	if retained > heldGain/8 {
		t.Fatalf("phys_footprint kept %d MiB of the %d MiB burst after ReleaseIdleMemory, want at most %d MiB",
			retained>>20, heldGain>>20, heldGain/8>>20)
	}
}

// TestReleaseIdleMemoryTrimsSQLiteAllocatorPoolOnDarwin verifies that
// ReleaseIdleMemory trims modernc.org/memory's retained SQLite allocator
// pools (both hot windows and cold header pages) even on the first burst
// without needing a warm-up cycle.
//
// Do not mark t.Parallel: phys_footprint measures the whole test process.
func TestReleaseIdleMemoryTrimsSQLiteAllocatorPoolOnDarwin(t *testing.T) {
	stabilize := func() {
		runtime.GC()
		debug.FreeOSMemory()
		runtime.GC()
		debug.FreeOSMemory()
	}
	s, err := seededTestTemplate.open(t.Context(), filepath.Join(t.TempDir(), "alloc-trim.sqlite"))
	if err != nil {
		t.Fatalf("open scratch store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close scratch store: %v", err)
		}
	})
	mustExec(t, s.db, `PRAGMA cache_size = -131072`)

	// Trim any pools left by earlier tests in the process so base reflects a
	// clean idle baseline before the burst.
	if err := s.ReleaseIdleMemory(t.Context()); err != nil {
		t.Fatal(err)
	}
	stabilize()
	base := procstate.ReadDarwinVMInfo(t)

	mustExec(t, s.db, `CREATE TABLE first_burst (data BLOB NOT NULL)`)
	mustExec(t, s.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 16384)
INSERT INTO first_burst (data) SELECT randomblob(3000) FROM n`)
	stabilize()
	held := procstate.ReadDarwinVMInfo(t)

	if err := s.ReleaseIdleMemory(t.Context()); err != nil {
		t.Fatal(err)
	}
	if cached := s.PoolStats().Writer.CachedStatements; cached != 0 {
		t.Fatalf("the writer kept %d statements after a single ReleaseIdleMemory", cached)
	}
	stabilize()
	after := procstate.ReadDarwinVMInfo(t)

	heldGain := int64(held.PhysFootprint) - int64(base.PhysFootprint)
	retained := int64(after.PhysFootprint) - int64(base.PhysFootprint)
	t.Logf("first-burst allocator trim: base=%d MiB, held=%d MiB (+%d MiB), after=%d MiB (retained=%+d MiB)",
		base.PhysFootprint>>20, held.PhysFootprint>>20, heldGain>>20, after.PhysFootprint>>20, retained>>20)
	if heldGain < 48<<20 {
		t.Fatalf("burst held only %d MiB; cannot verify release", heldGain>>20)
	}
	// Without trimSQLiteAllocator(), the first burst retains ~25-35 MiB in
	// modernc.org/memory's hot windows + cold 64 KiB header pages on arm64.
	const maxRetained = 12 << 20
	if retained > maxRetained {
		t.Fatalf("phys_footprint retained %d MiB after ReleaseIdleMemory, want <= %d MiB",
			retained>>20, maxRetained>>20)
	}
}
