// Copyright 2026 The Memory Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin && cgo

// Package darwinvm exposes Darwin task_info(TASK_VM_INFO) counters for tests.
package darwinvm

/*
#include <mach/mach.h>
#include <stdint.h>

static kern_return_t memory_darwin_task_vm_info(uint64_t *phys_footprint, uint64_t *reusable, uint64_t *internal) {
	task_vm_info_data_t info;
	mach_msg_type_number_t count = TASK_VM_INFO_COUNT;
	kern_return_t kr = task_info(mach_task_self(), TASK_VM_INFO, (task_info_t)&info, &count);
	if (kr != KERN_SUCCESS) {
		return kr;
	}
	*phys_footprint = info.phys_footprint;
	*reusable = info.reusable;
	*internal = info.internal;
	return KERN_SUCCESS;
}
*/
import "C"

import "fmt"

// Stats holds the current process's Darwin TASK_VM_INFO memory counters.
type Stats struct {
	PhysFootprint uint64
	Reusable      uint64
	Internal      uint64
}

// Read returns the current process's TASK_VM_INFO counters.
func Read() (Stats, error) {
	var phys, reusable, internal C.uint64_t
	if kr := C.memory_darwin_task_vm_info(&phys, &reusable, &internal); kr != C.KERN_SUCCESS {
		return Stats{}, fmt.Errorf("task_info(TASK_VM_INFO) failed: kern_return_t=%d", int(kr))
	}
	return Stats{
		PhysFootprint: uint64(phys),
		Reusable:      uint64(reusable),
		Internal:      uint64(internal),
	}, nil
}
