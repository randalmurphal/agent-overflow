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
	// on Darwin, phys_footprint stays at ~64 MiB and reusableGain stays ~0.
	const maxRetainedDelta = hotBytes + 12<<20
	if afterFreeDelta > maxRetainedDelta {
		t.Fatalf("afterFree phys_footprint delta = %d MiB, want <= %d MiB (decommit failed to release Darwin phys_footprint)",
			afterFreeDelta>>20, maxRetainedDelta>>20)
	}
	const minReusableGain = 48 << 20
	if reusableGain < minReusableGain {
		t.Fatalf("afterFree reusable gain = %d MiB, want >= %d MiB (MADV_FREE_REUSABLE did not mark cold pages reusable)",
			reusableGain>>20, minReusableGain>>20)
	}

	// Reallocate all 64 regions from the pool (4 hot + 60 cold via recommit)
	// without triggering new OS mmaps, and verify MADV_FREE_REUSE updates
	// kernel reusable accounting before pages are dirtied again.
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
	reusableDrop := int64(afterFree.Reusable) - int64(afterRecommit.Reusable)
	t.Logf("after recommit (before rewrite): reusable dropped by %d MiB (afterFree=%d MiB, afterRecommit=%d MiB)",
		reusableDrop>>20, afterFree.Reusable>>20, afterRecommit.Reusable>>20)
	if reusableDrop < minReusableGain {
		t.Fatalf("reusable drop after recommit = %d MiB, want >= %d MiB (MADV_FREE_REUSE did not clear reusable mark)",
			reusableDrop>>20, minReusableGain>>20)
	}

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
	reusableGain := int64(afterFree.Reusable) - int64(peak.Reusable)
	t.Logf("64 KiB x %d carved slabs (cold=%d): peakDelta=%d MiB, afterFreeDelta=%d MiB, reusableGain=%d MiB",
		slabCount, alloc.cold[pageSize],
		peakDelta>>20, (int64(afterFree.PhysFootprint)-int64(base.PhysFootprint))>>20,
		reusableGain>>20,
	)

	// On arm64 (osPageSize=16 KiB), each 64 KiB cold slab releases 48 KiB
	// (~447 cold slabs * 48 KiB ~= 20.9 MiB). On amd64 (osPageSize=4 KiB),
	// each releases 60 KiB (~26.2 MiB). With MADV_DONTNEED this is 0 MiB.
	const minSlabReusableGain = 14 << 20
	if reusableGain < minSlabReusableGain {
		t.Fatalf("carved slab reusable gain = %d MiB, want >= %d MiB", reusableGain>>20, minSlabReusableGain>>20)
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
