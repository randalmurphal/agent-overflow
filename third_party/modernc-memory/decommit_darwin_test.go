// Copyright 2026 The Memory Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin && cgo

package memory // import "modernc.org/memory"

import (
	"runtime"
	"runtime/debug"
	"testing"
	"unsafe"

	"modernc.org/memory/internal/darwinvm"
)

func readDarwinVMStats(t *testing.T) darwinvm.Stats {
	t.Helper()
	st, err := darwinvm.Read()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func stabilizeGoHeap() {
	runtime.GC()
	debug.FreeOSMemory()
	runtime.GC()
	debug.FreeOSMemory()
}

func touchAllPages(p uintptr, size int, fill byte) {
	b := (*rawmem)(unsafe.Pointer(p))[:size:size]
	for off := 0; off < size; off += osPageSize {
		b[off] = fill
	}
	b[size-1] = fill
}

func TestDarwinDecommitReleasesPhysFootprint(t *testing.T) {
	const (
		regionSize = 1 << 20 // 1 MiB size class
		burstCount = 64      // 64 MiB total burst
	)
	reqSize := regionSize - int(headerSize)
	wantHot := hotBytes / regionSize // 4 regions = 4 MiB
	wantCold := burstCount - wantHot // 60 regions = 60 MiB

	var alloc Allocator
	defer func() {
		if err := alloc.Close(); err != nil {
			t.Errorf("alloc.Close: %v", err)
		}
	}()

	stabilizeGoHeap()
	base := readDarwinVMStats(t)

	ptrs := make([]uintptr, 0, burstCount)
	addrSet := make(map[uintptr]struct{}, burstCount)
	for i := range burstCount {
		p, err := alloc.UintptrMalloc(reqSize)
		if err != nil {
			t.Fatalf("UintptrMalloc(%d) #%d: %v", reqSize, i, err)
		}
		touchAllPages(p, reqSize, byte(0xA0+i%16))
		ptrs = append(ptrs, p)
		addrSet[p] = struct{}{}
	}

	stabilizeGoHeap()
	peak := readDarwinVMStats(t)
	peakDelta := int64(peak.PhysFootprint) - int64(base.PhysFootprint)
	if peakDelta < 56<<20 {
		t.Fatalf("peak phys_footprint delta = %d MiB, want >= 56 MiB (base=%d MiB peak=%d MiB)",
			peakDelta>>20, base.PhysFootprint>>20, peak.PhysFootprint>>20)
	}

	for _, p := range ptrs {
		if err := alloc.UintptrFree(p); err != nil {
			t.Fatalf("UintptrFree(%#x): %v", p, err)
		}
	}

	if got := len(alloc.freed[regionSize]); got != burstCount {
		t.Fatalf("retained pooled regions = %d, want %d", got, burstCount)
	}
	if got := alloc.cold[regionSize]; got != wantCold {
		t.Fatalf("cold decommitted regions = %d, want %d", got, wantCold)
	}

	stabilizeGoHeap()
	afterFree := readDarwinVMStats(t)
	afterFreeDelta := int64(afterFree.PhysFootprint) - int64(base.PhysFootprint)
	reusableGain := int64(afterFree.Reusable) - int64(peak.Reusable)

	t.Logf("1 MiB x %d burst: base=%d MiB, peak=%d MiB (+%d MiB), afterFree=%d MiB (+%d MiB), reusableGain=%d MiB",
		burstCount,
		base.PhysFootprint>>20,
		peak.PhysFootprint>>20, peakDelta>>20,
		afterFree.PhysFootprint>>20, afterFreeDelta>>20,
		reusableGain>>20,
	)

	// Hot window is 4 MiB plus 60 * osPageSize header pages (~1 MiB on arm64),
	// so post-free delta must drop far below the 64 MiB burst. With MADV_DONTNEED
	// on Darwin, phys_footprint stays at ~64 MiB. Do not assert on reusable:
	// under memory pressure XNU may immediately evict reusable pages, dropping
	// reusable while keeping phys_footprint low.
	const maxRetainedDelta = hotBytes + 12<<20
	if afterFreeDelta > maxRetainedDelta {
		t.Fatalf("afterFree phys_footprint delta = %d MiB, want <= %d MiB (decommit failed to release Darwin phys_footprint)",
			afterFreeDelta>>20, maxRetainedDelta>>20)
	}

	// Reallocate all 64 regions from the pool (4 hot + 60 cold via recommit)
	// without triggering new OS mmaps.
	reused := make([]uintptr, 0, burstCount)
	regsBefore := len(alloc.regs)
	for i := range burstCount {
		p, err := alloc.UintptrMalloc(reqSize)
		if err != nil {
			t.Fatalf("reuse UintptrMalloc #%d: %v", i, err)
		}
		if _, ok := addrSet[p]; !ok {
			t.Fatalf("reuse #%d returned fresh addr %#x instead of pooled region", i, p)
		}
		reused = append(reused, p)
	}
	if len(alloc.regs) != regsBefore {
		t.Fatalf("regs grew from %d to %d during pooled reuse", regsBefore, len(alloc.regs))
	}
	if alloc.cold[regionSize] != 0 {
		t.Fatalf("cold count after popping all pooled regions = %d, want 0", alloc.cold[regionSize])
	}

	afterRecommit := readDarwinVMStats(t)
	t.Logf("after recommit (before rewrite): reusable %d MiB -> %d MiB",
		afterFree.Reusable>>20, afterRecommit.Reusable>>20)

	// Verify recommitted regions accept fresh reads/writes cleanly without corruption.
	for i, p := range reused {
		fill := byte(0x30 + i%37)
		b := (*rawmem)(unsafe.Pointer(p))[:reqSize:reqSize]
		for off := 0; off < reqSize; off += osPageSize {
			b[off] = fill
			b[off+63] = ^fill
		}
		b[reqSize-1] = fill ^ 0x5A
	}
	for i, p := range reused {
		fill := byte(0x30 + i%37)
		b := (*rawmem)(unsafe.Pointer(p))[:reqSize:reqSize]
		for off := 0; off < reqSize; off += osPageSize {
			if b[off] != fill || b[off+63] != ^fill {
				t.Fatalf("region #%d corrupted at offset %d: got (%#02x, %#02x), want (%#02x, %#02x)",
					i, off, b[off], b[off+63], fill, ^fill)
			}
		}
		if b[reqSize-1] != fill^0x5A {
			t.Fatalf("region #%d tail corrupted: got %#02x, want %#02x", i, b[reqSize-1], fill^0x5A)
		}
	}

	// Verify recommit (MADV_FREE_REUSE) restored Darwin phys_footprint
	// accounting after rewriting the recommitted pages. Without
	// MADV_FREE_REUSE, XNU leaves reusable pages uncharged even after
	// rewriting them, so phys_footprint stays far below 56 MiB.
	stabilizeGoHeap()
	afterRewrite := readDarwinVMStats(t)
	afterRewriteDelta := int64(afterRewrite.PhysFootprint) - int64(base.PhysFootprint)
	t.Logf("after recommit + rewrite: phys_footprint=%d MiB (+%d MiB), reusable=%d MiB",
		afterRewrite.PhysFootprint>>20, afterRewriteDelta>>20, afterRewrite.Reusable>>20)
	if afterRewriteDelta < 56<<20 {
		t.Fatalf("afterRewrite phys_footprint delta = %d MiB, want >= 56 MiB (recommit failed to clear MADV_FREE_REUSABLE accounting)",
			afterRewriteDelta>>20)
	}

	// Free all again (pushing 60 back into cold/decommitted), then pop all with
	// UintptrCalloc to verify zeroing holds on recommitted dirty/reusable pages.
	for _, p := range reused {
		if err := alloc.UintptrFree(p); err != nil {
			t.Fatalf("second UintptrFree(%#x): %v", p, err)
		}
	}
	callocs := make([]uintptr, 0, burstCount)
	for i := range burstCount {
		p, err := alloc.UintptrCalloc(reqSize)
		if err != nil {
			t.Fatalf("UintptrCalloc #%d: %v", i, err)
		}
		b := (*rawmem)(unsafe.Pointer(p))[:reqSize:reqSize]
		for off := 0; off < reqSize; off += osPageSize {
			if b[off] != 0 || b[off+63] != 0 {
				t.Fatalf("UintptrCalloc #%d not zeroed at offset %d: got (%#02x, %#02x)", i, off, b[off], b[off+63])
			}
		}
		if b[reqSize-1] != 0 {
			t.Fatalf("UintptrCalloc #%d tail not zeroed: got %#02x", i, b[reqSize-1])
		}
		callocs = append(callocs, p)
	}
	for _, p := range callocs {
		if err := alloc.UintptrFree(p); err != nil {
			t.Fatalf("calloc UintptrFree(%#x): %v", p, err)
		}
	}
	if err := alloc.Trim(); err != nil {
		t.Fatalf("alloc.Trim: %v", err)
	}
}

func TestDarwinDecommitCarvedSlabs(t *testing.T) {
	// Exercise the 64 KiB carved slab class (maxSlotSize = 16 KiB -> 3 slots per
	// 64 KiB shared page, so 1536 allocations fill 512 x 64 KiB = 32 MiB of slabs).
	const (
		slabCount = 512 // 32 MiB of 64 KiB slabs
		slotsPer  = int(pageAvail) / maxSlotSize
		total     = slabCount * slotsPer
	)

	var alloc Allocator
	defer func() {
		if err := alloc.Close(); err != nil {
			t.Errorf("alloc.Close: %v", err)
		}
	}()

	stabilizeGoHeap()
	base := readDarwinVMStats(t)

	ptrs := make([]uintptr, 0, total)
	for i := range total {
		p, err := alloc.UintptrMalloc(maxSlotSize)
		if err != nil {
			t.Fatalf("UintptrMalloc(%d) #%d: %v", maxSlotSize, i, err)
		}
		touchAllPages(p, maxSlotSize, byte(0x55+i%17))
		ptrs = append(ptrs, p)
	}

	stabilizeGoHeap()
	peak := readDarwinVMStats(t)
	peakDelta := int64(peak.PhysFootprint) - int64(base.PhysFootprint)
	if peakDelta < 24<<20 {
		t.Fatalf("slab peak phys_footprint delta = %d MiB, want >= 24 MiB", peakDelta>>20)
	}

	for _, p := range ptrs {
		if err := alloc.UintptrFree(p); err != nil {
			t.Fatalf("UintptrFree(%#x): %v", p, err)
		}
	}

	if alloc.cold[pageSize] == 0 {
		t.Fatalf("expected cold carved 64 KiB slabs > 0, got 0 (freed=%d)", len(alloc.freed[pageSize]))
	}

	stabilizeGoHeap()
	afterFree := readDarwinVMStats(t)
	dropped := int64(peak.PhysFootprint) - int64(afterFree.PhysFootprint)
	reusableGain := int64(afterFree.Reusable) - int64(peak.Reusable)
	t.Logf("64 KiB x %d carved slabs (cold=%d): peakDelta=%d MiB, afterFreeDelta=%d MiB, dropped=%d MiB, reusableGain=%d MiB",
		slabCount, alloc.cold[pageSize],
		peakDelta>>20, (int64(afterFree.PhysFootprint)-int64(base.PhysFootprint))>>20,
		dropped>>20, reusableGain>>20,
	)

	// On arm64 (osPageSize=16 KiB), each 64 KiB cold slab releases 48 KiB
	// (~447 cold slabs * 48 KiB ~= 20.9 MiB). On amd64 (osPageSize=4 KiB),
	// each releases 60 KiB (~26.2 MiB). With MADV_DONTNEED dropped is ~0 MiB.
	const minSlabDrop = 14 << 20
	if dropped < minSlabDrop {
		t.Fatalf("carved slab phys_footprint drop = %d MiB, want >= %d MiB", dropped>>20, minSlabDrop>>20)
	}

	// Reallocate through Calloc to exercise recommit on carved 64 KiB slabs.
	reused := make([]uintptr, 0, total)
	for i := range total {
		p, err := alloc.UintptrCalloc(maxSlotSize)
		if err != nil {
			t.Fatalf("slab UintptrCalloc #%d: %v", i, err)
		}
		b := (*rawmem)(unsafe.Pointer(p))[:maxSlotSize:maxSlotSize]
		if b[0] != 0 || b[maxSlotSize-1] != 0 {
			t.Fatalf("slab UintptrCalloc #%d not zeroed: head=%#02x tail=%#02x", i, b[0], b[maxSlotSize-1])
		}
		b[0] = byte(i)
		b[maxSlotSize-1] = byte(^i)
		reused = append(reused, p)
	}
	for i, p := range reused {
		b := (*rawmem)(unsafe.Pointer(p))[:maxSlotSize:maxSlotSize]
		if b[0] != byte(i) || b[maxSlotSize-1] != byte(^i) {
			t.Fatalf("slab #%d corrupted after recommit", i)
		}
		if err := alloc.UintptrFree(p); err != nil {
			t.Fatalf("slab second UintptrFree #%d: %v", i, err)
		}
	}
	if err := alloc.Trim(); err != nil {
		t.Fatalf("alloc.Trim: %v", err)
	}
}

func TestDarwinDecommitMultiSizeClassAndIdleTrim(t *testing.T) {
	// Allocate across 9 size classes (64 KiB through 16 MiB = 52 MiB total).
	// Per-class 4 MiB + hot>=1 would leave all 52 MiB resident; the global
	// hotBytes cap must drop phys_footprint to <= hotBytes + header overhead,
	// and RequestIdleTrim must drop residual footprint to near zero.
	classes := []struct {
		size  int
		count int
	}{
		{64 << 10, 64},
		{128 << 10, 32},
		{256 << 10, 16},
		{512 << 10, 8},
		{1 << 20, 4},
		{2 << 20, 2},
		{4 << 20, 1},
		{8 << 20, 1},
		{16 << 20, 1},
	}

	var alloc Allocator
	defer func() {
		if err := alloc.Close(); err != nil {
			t.Errorf("alloc.Close: %v", err)
		}
	}()

	stabilizeGoHeap()
	base := readDarwinVMStats(t)

	var ptrs []uintptr
	for _, c := range classes {
		req := c.size - int(headerSize)
		if c.size == pageSize {
			req = maxSlotSize + 1
		}
		for range c.count {
			p, err := alloc.UintptrMalloc(req)
			if err != nil {
				t.Fatalf("UintptrMalloc(%d): %v", req, err)
			}
			touchAllPages(p, req, 0xCC)
			ptrs = append(ptrs, p)
		}
	}

	stabilizeGoHeap()
	peak := readDarwinVMStats(t)
	peakDelta := int64(peak.PhysFootprint) - int64(base.PhysFootprint)
	if peakDelta < 44<<20 {
		t.Fatalf("multi-class peak phys_footprint delta = %d MiB, want >= 44 MiB", peakDelta>>20)
	}

	for _, p := range ptrs {
		if err := alloc.UintptrFree(p); err != nil {
			t.Fatalf("UintptrFree(%#x): %v", p, err)
		}
	}

	stabilizeGoHeap()
	afterFree := readDarwinVMStats(t)
	afterFreeDelta := int64(afterFree.PhysFootprint) - int64(base.PhysFootprint)

	// 4 MiB global hot budget + ~128 header OS pages (~2 MiB on arm64) -> <= 12 MiB.
	// Per-class 4 MiB + hot>=1 retained ~52 MiB.
	const maxAfterFreeDelta = hotBytes + 8<<20
	if afterFreeDelta > maxAfterFreeDelta {
		t.Fatalf("multi-class afterFree phys_footprint delta = %d MiB, want <= %d MiB (hotSize=%d MiB)",
			afterFreeDelta>>20, maxAfterFreeDelta>>20, alloc.hotSize>>20)
	}

	// Trigger RequestIdleTrim via a dedicated-page free and verify residual
	// footprint returns near base (unmapping both hot regions and cold headers).
	probe, err := alloc.UintptrMalloc(maxSlotSize + 1)
	if err != nil {
		t.Fatalf("probe UintptrMalloc: %v", err)
	}
	RequestIdleTrim()
	if err := alloc.UintptrFree(probe); err != nil {
		t.Fatalf("probe UintptrFree: %v", err)
	}

	stabilizeGoHeap()
	afterTrim := readDarwinVMStats(t)
	afterTrimDelta := int64(afterTrim.PhysFootprint) - int64(base.PhysFootprint)
	t.Logf("multi-class 52 MiB burst: base=%d MiB, peak=%d MiB (+%d MiB), afterFree=%d MiB (+%d MiB), afterIdleTrim=%d MiB (%+d MiB)",
		base.PhysFootprint>>20,
		peak.PhysFootprint>>20, peakDelta>>20,
		afterFree.PhysFootprint>>20, afterFreeDelta>>20,
		afterTrim.PhysFootprint>>20, afterTrimDelta>>20,
	)
	if afterTrimDelta > 4<<20 {
		t.Fatalf("after RequestIdleTrim phys_footprint delta = %d MiB, want <= 4 MiB", afterTrimDelta>>20)
	}
}
