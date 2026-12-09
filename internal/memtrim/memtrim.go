// Package memtrim returns memory the C allocator holds free to the OS.
//
// C code linked into the process (tree-sitter) frees blocks back to the C
// allocator, which keeps them resident for reuse. SQLite is not C here: the
// pure-Go driver has its own allocator. ReleaseFreedMemory asks the C
// allocator to give free pages back. It is process-wide: it covers every C
// allocation, not one caller's. It walks only free memory, holding each
// allocator arena's lock while it trims that arena, so an allocation that
// overlaps it can wait on the lock; it never affects correctness. Call it
// after work that freed a large C heap, not on a hot path.
//
// glibc keeps freed pages resident until malloc_trim, so on Linux
// malloc_trim(0) returns most of a burst's RssAnon. macOS's libmalloc
// already marks freed pages reusable as it frees them, which stops charging
// them to the process; after a burst, malloc_zone_pressure_relief left
// phys_footprint unchanged in measurements, so there the call is kept for
// whatever a zone still holds but returns little or nothing.
package memtrim
