package sessionimport

import (
	"context"
	"testing"
	"time"
)

// An idle release drops a scan past its TTL, which no caller can be served
// any more, and keeps a fresh one.
func TestScanCachePruneExpiredDropsOnlyAnExpiredScan(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	scans := 0
	cache := NewScanCache(time.Minute, func() time.Time { return now }, func(context.Context) (ScanResult, error) {
		scans++
		return ScanResult{Rows: []Row{{ID: "r1"}}}, nil
	})
	cache.PruneExpired() // nothing scanned: nothing to do
	if _, err := cache.Get(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	cache.PruneExpired()
	if _, ok := cache.Lookup("r1"); !ok {
		t.Fatal("pruning dropped a fresh scan")
	}

	now = now.Add(time.Minute)
	cache.PruneExpired()
	cache.mu.Lock()
	held := cache.entry != nil
	cache.mu.Unlock()
	if held {
		t.Fatal("pruning kept a scan past its TTL")
	}
	if _, err := cache.Get(t.Context(), false); err != nil || scans != 2 {
		t.Fatalf("after pruning, Get = %v with %d scans, want a second scan", err, scans)
	}
}
