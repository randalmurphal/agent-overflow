//go:build !cgo || !(darwin || linux)

package memtrim

// ReleaseFreedMemory does nothing where the C allocator has no release call
// this package uses.
func ReleaseFreedMemory() {}
