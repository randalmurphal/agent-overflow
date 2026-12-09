// Package boundedcache provides a generic, non-thread-safe LRU cache bounded
// by entry count, total weight (bytes), or both. Callers synchronize it under
// their own mutex so cache lookups compose atomically with caller-specific
// metadata such as expiry timestamps, generations, or in-flight state.
package boundedcache

import (
	"container/list"
	"iter"
)

// Config sizes an LRU cache. Zero MaxEntries or MaxBytes leaves that dimension
// unbounded; at least one must be positive. When MaxBytes > 0, Size must be
// non-nil. MaxEntryBytes defaults to MaxBytes when MaxBytes > 0 and
// MaxEntryBytes <= 0.
type Config[K comparable, V any] struct {
	MaxEntries    int
	MaxBytes      int64
	MaxEntryBytes int64
	Size          func(K, V) int64
}

type entry[K comparable, V any] struct {
	key   K
	value V
	size  int64
}

// LRU is a bounded least-recently-used cache. Not safe for concurrent use
// without external synchronization.
type LRU[K comparable, V any] struct {
	maxEntries    int
	maxBytes      int64
	maxEntryBytes int64
	sizeFn        func(K, V) int64

	order *list.List // front = most recently used; values are *entry[K, V]
	byKey map[K]*list.Element
	bytes int64
}

// New constructs an empty LRU cache with cfg. It panics on invalid bounds
// (neither MaxEntries nor MaxBytes positive, or a byte bound with nil Size).
// When both MaxBytes and MaxEntryBytes are positive, MaxEntryBytes is clamped
// to MaxBytes so a single entry cannot flush the cache and then evict itself.
func New[K comparable, V any](cfg Config[K, V]) *LRU[K, V] {
	if cfg.MaxEntries <= 0 && cfg.MaxBytes <= 0 {
		panic("boundedcache: New requires positive MaxEntries or MaxBytes")
	}
	if (cfg.MaxBytes > 0 || cfg.MaxEntryBytes > 0) && cfg.Size == nil {
		panic("boundedcache: New requires Size when MaxBytes or MaxEntryBytes > 0")
	}
	maxEntryBytes := cfg.MaxEntryBytes
	if cfg.MaxBytes > 0 && (maxEntryBytes <= 0 || maxEntryBytes > cfg.MaxBytes) {
		maxEntryBytes = cfg.MaxBytes
	}
	return &LRU[K, V]{
		maxEntries:    cfg.MaxEntries,
		maxBytes:      cfg.MaxBytes,
		maxEntryBytes: maxEntryBytes,
		sizeFn:        cfg.Size,
		order:         list.New(),
		byKey:         make(map[K]*list.Element),
	}
}

// Get returns the value stored under key and moves it to the most-recently-used
// position.
func (c *LRU[K, V]) Get(key K) (V, bool) {
	el, ok := c.byKey[key]
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*entry[K, V]).value, true
}

// Peek returns the value stored under key without updating recency.
func (c *LRU[K, V]) Peek(key K) (V, bool) {
	el, ok := c.byKey[key]
	if !ok {
		var zero V
		return zero, false
	}
	return el.Value.(*entry[K, V]).value, true
}

// Put stores value under key at the most-recently-used position, replacing any
// existing entry, and evicts the least-recently-used entries until within
// bounds. If the entry exceeds MaxEntryBytes it is not stored and Put returns
// false (any prior entry under key is still removed so stale data is not kept).
func (c *LRU[K, V]) Put(key K, value V) bool {
	if el, ok := c.byKey[key]; ok {
		c.remove(el)
	}
	var size int64
	if c.sizeFn != nil {
		size = max(0, c.sizeFn(key, value))
	}
	if c.maxEntryBytes > 0 && size > c.maxEntryBytes {
		return false
	}
	c.byKey[key] = c.order.PushFront(&entry[K, V]{key: key, value: value, size: size})
	c.bytes += size
	for c.overLimit() {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.remove(oldest)
	}
	return true
}

// Delete removes key if present and reports whether an entry was removed.
func (c *LRU[K, V]) Delete(key K) bool {
	el, ok := c.byKey[key]
	if !ok {
		return false
	}
	c.remove(el)
	return true
}

// DeleteFunc removes every entry for which match returns true.
func (c *LRU[K, V]) DeleteFunc(match func(K, V) bool) {
	for el := c.order.Front(); el != nil; {
		next := el.Next()
		e := el.Value.(*entry[K, V])
		if match(e.key, e.value) {
			c.remove(el)
		}
		el = next
	}
}

// TrimToBytes evicts least-recently-used entries until the tracked weight is
// at most maxBytes and reports how many it evicted.
func (c *LRU[K, V]) TrimToBytes(maxBytes int64) int {
	evicted := 0
	for c.bytes > maxBytes {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.remove(oldest)
		evicted++
	}
	return evicted
}

// Clear drops all entries.
func (c *LRU[K, V]) Clear() {
	c.order.Init()
	clear(c.byKey)
	c.bytes = 0
}

// All yields every resident (key, value) pair from most to least recently used.
func (c *LRU[K, V]) All() iter.Seq2[K, V] {
	return func(yield func(K, V) bool) {
		for el := c.order.Front(); el != nil; el = el.Next() {
			e := el.Value.(*entry[K, V])
			if !yield(e.key, e.value) {
				return
			}
		}
	}
}

// Len returns the number of resident entries.
func (c *LRU[K, V]) Len() int { return c.order.Len() }

// Bytes returns the total tracked weight of resident entries.
func (c *LRU[K, V]) Bytes() int64 { return c.bytes }

// MaxBytes returns the configured byte budget (0 when unbounded).
func (c *LRU[K, V]) MaxBytes() int64 { return c.maxBytes }

func (c *LRU[K, V]) overLimit() bool {
	if c.maxEntries > 0 && c.order.Len() > c.maxEntries {
		return true
	}
	return c.maxBytes > 0 && c.bytes > c.maxBytes
}

func (c *LRU[K, V]) remove(el *list.Element) {
	e := el.Value.(*entry[K, V])
	c.order.Remove(el)
	delete(c.byKey, e.key)
	c.bytes -= e.size
}
