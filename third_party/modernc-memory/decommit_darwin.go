// Copyright 2026 The Memory Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Local patch on top of upstream modernc.org/memory v1.12.1.
// Upstream issue: https://gitlab.com/cznic/memory/-/work_items/6
// Remove this vendored copy and the go.mod replace directive once upstream
// adopts MADV_FREE_REUSABLE / MADV_FREE_REUSE on Darwin and bounded
// multi-class hot retention + idle trimming.

//go:build darwin

package memory // import "modernc.org/memory"

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// canDecommit gates the decommit policy: pooled regions past the hot window
// hand their pages back to the OS.
const canDecommit = true

// decommit marks the empty region's pages beyond the header OS page reusable
// without unmapping the region.
//
// On Darwin (XNU), MADV_DONTNEED does not release anonymous pages or subtract
// them from task_info(TASK_VM_INFO).phys_footprint; pages remain accounted as
// active or compressed footprint. MADV_FREE_REUSABLE marks pages reusable and
// updates kernel footprint accounting immediately, matching Go's
// runtime/mem_darwin.go sysUnusedOS.
//
// The first OS page is left alone because it carries the page header.
func decommit(p uintptr, size int) {
	if size <= osPageSize {
		return
	}

	n := size - osPageSize
	_ = unix.Madvise((*rawmem)(unsafe.Pointer(p + uintptr(osPageSize)))[:n:n], unix.MADV_FREE_REUSABLE)
}

// recommit clears the reusable mark on a cold pooled region before reuse so
// XNU updates task_info reusable and phys_footprint accounting accurately,
// matching Go's runtime/mem_darwin.go sysUsedOS.
//
// Pages stay mapped PROT_READ|PROT_WRITE regardless of madvise advice:
// UintptrMalloc does not promise zeroed bytes, UintptrCalloc zeroes every byte
// explicitly, and Allocator.mmap resets pg.brk and pg.used while the header OS
// page stays untouched.
func recommit(p uintptr, size int) error {
	if size <= osPageSize {
		return nil
	}

	n := size - osPageSize
	_ = unix.Madvise((*rawmem)(unsafe.Pointer(p + uintptr(osPageSize)))[:n:n], unix.MADV_FREE_REUSE)
	return nil
}
