//go:build darwin && cgo

package memtrim

/*
#include <malloc/malloc.h>
*/
import "C"

// ReleaseFreedMemory returns free pages in every malloc zone to the OS.
func ReleaseFreedMemory() {
	C.malloc_zone_pressure_relief(nil, 0)
}
