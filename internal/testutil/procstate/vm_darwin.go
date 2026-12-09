//go:build darwin && cgo

package procstate

/*
#include <mach/mach.h>
#include <stdint.h>

static kern_return_t ao_self_task_vm_info(uint64_t *phys_footprint, uint64_t *reusable, uint64_t *internal) {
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

import "testing"

// DarwinVMInfo holds the current test process's Darwin TASK_VM_INFO counters.
type DarwinVMInfo struct {
	PhysFootprint uint64
	Reusable      uint64
	Internal      uint64
}

// ReadDarwinVMInfo reads task_info(TASK_VM_INFO) for the current test process.
func ReadDarwinVMInfo(tb testing.TB) DarwinVMInfo {
	tb.Helper()
	var phys, reusable, internal C.uint64_t
	if kr := C.ao_self_task_vm_info(&phys, &reusable, &internal); kr != C.KERN_SUCCESS {
		tb.Fatalf("procstate: task_info(TASK_VM_INFO): kern_return_t=%d", int(kr))
	}
	return DarwinVMInfo{
		PhysFootprint: uint64(phys),
		Reusable:      uint64(reusable),
		Internal:      uint64(internal),
	}
}
