package boundedcache

import "testing"

func TestLRUEntryCapAndRecency(t *testing.T) {
	t.Parallel()
	c := New(Config[string, int]{MaxEntries: 2})

	c.Put("a", 1)
	c.Put("b", 2)
	// Peek must not refresh recency.
	if v, ok := c.Peek("a"); !ok || v != 1 {
		t.Fatalf("Peek(a) = (%d, %v), want (1, true)", v, ok)
	}
	// Get refreshes "a", making "b" the oldest.
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = (%d, %v), want (1, true)", v, ok)
	}
	c.Put("c", 3)

	if _, ok := c.Peek("b"); ok {
		t.Fatal("expected least-recently-used key b to be evicted")
	}
	if c.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", c.Len())
	}
}

func TestLRUByteBudgetAndOversizedRejection(t *testing.T) {
	t.Parallel()
	c := New(Config[string, string]{
		MaxEntries:    10,
		MaxBytes:      10,
		MaxEntryBytes: 6,
		Size:          func(_ string, v string) int64 { return int64(len(v)) },
	})

	if !c.Put("a", "1234") || !c.Put("b", "12345") {
		t.Fatal("expected small entries to fit")
	}
	// Oversized entry does not flush residents.
	if c.Put("huge", "1234567") {
		t.Fatal("expected entry over MaxEntryBytes to be rejected")
	}
	if c.Len() != 2 || c.Bytes() != 9 {
		t.Fatalf("after oversized Put: len=%d bytes=%d, want 2, 9", c.Len(), c.Bytes())
	}

	// Rewriting an existing key with an oversized value drops the stale entry.
	if c.Put("b", "1234567") {
		t.Fatal("expected oversized rewrite to be rejected")
	}
	if _, ok := c.Peek("b"); ok {
		t.Fatal("expected stale entry for b to be removed on oversized rewrite")
	}
	if c.Len() != 1 || c.Bytes() != 4 {
		t.Fatalf("after oversized rewrite: len=%d bytes=%d, want 1, 4", c.Len(), c.Bytes())
	}

	// Overwriting "a" updates byte accounting and moves it to MRU.
	c.Put("c", "12345") // total 9
	c.Put("a", "12")    // total 7, "c" is now oldest
	c.Put("d", "12345") // 7+5=12 -> evicts "c" (5) -> 7
	if _, ok := c.Peek("c"); ok {
		t.Fatal("expected c to be evicted under byte budget")
	}
	if c.Bytes() != 7 {
		t.Fatalf("Bytes() = %d, want 7", c.Bytes())
	}
}

func TestLRUDeleteFuncAndClear(t *testing.T) {
	t.Parallel()
	c := New(Config[string, int]{
		MaxBytes: 100,
		Size:     func(_ string, v int) int64 { return int64(v) },
	})
	c.Put("drop-1", 10)
	c.Put("keep-1", 20)
	c.Put("drop-2", 30)

	c.DeleteFunc(func(k string, _ int) bool { return k[0] == 'd' })
	if c.Len() != 1 || c.Bytes() != 20 {
		t.Fatalf("after DeleteFunc: len=%d bytes=%d, want 1, 20", c.Len(), c.Bytes())
	}
	if !c.Delete("keep-1") || c.Delete("keep-1") {
		t.Fatal("unexpected Delete return values")
	}
	if c.Len() != 0 || c.Bytes() != 0 {
		t.Fatalf("after Delete: len=%d bytes=%d, want 0, 0", c.Len(), c.Bytes())
	}

	c.Put("x", 5)
	c.Clear()
	if c.Len() != 0 || c.Bytes() != 0 {
		t.Fatalf("after Clear: len=%d bytes=%d, want 0, 0", c.Len(), c.Bytes())
	}
}

func TestLRUMaxEntryBytesClampsToMaxBytes(t *testing.T) {
	t.Parallel()
	c := New(Config[string, string]{
		MaxBytes:      8,
		MaxEntryBytes: 32,
		Size:          func(_ string, v string) int64 { return int64(len(v)) },
	})
	c.Put("keep", "1234")
	if c.Put("too-big", "123456789") {
		t.Fatal("expected entry larger than MaxBytes to be rejected even when MaxEntryBytes > MaxBytes")
	}
	if _, ok := c.Peek("keep"); !ok {
		t.Fatal("expected resident entry to survive rejected oversized insert")
	}
}
