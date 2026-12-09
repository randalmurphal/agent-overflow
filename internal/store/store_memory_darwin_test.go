//go:build darwin && cgo

package store

import (
	"bytes"
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"

	"agent-overflow/internal/procrss"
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
	readVM := func() procrss.DarwinVMInfo {
		t.Helper()
		info, err := procrss.SelfVMInfo()
		if err != nil {
			t.Fatalf("SelfVMInfo: %v", err)
		}
		return info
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
	var peak procrss.DarwinVMInfo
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
