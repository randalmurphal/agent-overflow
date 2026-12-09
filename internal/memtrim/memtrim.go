// Package memtrim returns memory the C allocator holds free to the OS.
//
// C code linked into the process (tree-sitter, SQLite) frees blocks back to
// the C allocator, which keeps them resident for reuse. ReleaseFreedMemory
// asks the allocator to give free pages back. It is process-wide: it covers
// every C allocation, not one caller's. It walks only free memory, holding
// each allocator arena's lock while it trims that arena, so an allocation
// that overlaps it can wait on the lock; it never affects correctness. Call
// it after work that freed a large C heap, not on a hot path.
package memtrim
