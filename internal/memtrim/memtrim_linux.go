//go:build linux && cgo

package memtrim

/*
#include <malloc.h>
*/
import "C"

// ReleaseFreedMemory returns free pages in every glibc arena to the OS,
// including pages between live blocks that ordinary top-of-heap trimming
// keeps.
func ReleaseFreedMemory() {
	C.malloc_trim(0)
}
