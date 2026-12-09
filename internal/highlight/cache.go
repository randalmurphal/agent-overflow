package highlight

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"

	"agent-overflow/internal/boundedcache"

	"golang.org/x/sync/singleflight"
)

// Cache is a content-addressed LRU over highlight results. Keys hash
// the full input, so entries never go stale and need no TTL; one entry
// serves both themes because spans are theme-free. Concurrent requests
// for the same input collapse to one computation (singleflight), and
// total concurrent tree-sitter work is bounded by a small semaphore so
// a burst of diff cards cannot fan out unbounded cgo parses.
//
// The App owns one Cache (lazy sync.Once init, same shape as
// mcpStatusCache). The package's only global state is its parser pools
// and parseHeap, which the parse functions report to themselves.
type Cache struct {
	group singleflight.Group
	sem   chan struct{}

	mu  sync.Mutex
	lru *boundedcache.LRU[[32]byte, Result]
}

const (
	// defaultCacheBytes bounds retained encoded spans (~32 MB ≈ a few
	// hundred large diffs).
	defaultCacheBytes = 32 << 20

	// idleCacheBytes is what ReleaseIdleMemory keeps: the most recently
	// used results, so the diffs and code a person returns to after a
	// break still paint without a parse. Diff spans also persist in the
	// store, so a trimmed diff reloads without one.
	idleCacheBytes = 4 << 20

	// computeConcurrency bounds simultaneous highlight computations
	// (same bound as attachment thumbnailing).
	computeConcurrency = 4
)

// NewCache returns a Cache bounded to the default byte budget.
func NewCache() *Cache {
	return newCacheWithBudget(defaultCacheBytes)
}

func newCacheWithBudget(maxBytes int64) *Cache {
	return &Cache{
		sem: make(chan struct{}, computeConcurrency),
		lru: boundedcache.New(boundedcache.Config[[32]byte, Result]{
			MaxBytes: maxBytes,
			Size:     func(_ [32]byte, res Result) int64 { return int64(resultBytes(res)) },
		}),
	}
}

// CacheStats is a Cache's occupancy.
type CacheStats struct {
	Entries int
	// Bytes is the retained size resultBytes charges the entries.
	Bytes int64
}

// Stats reads the cache's occupancy.
func (c *Cache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{Entries: c.lru.Len(), Bytes: c.lru.Bytes()}
}

// ReleaseIdleMemory evicts the least recently used results until at most
// idleCacheBytes remain, and closes the idle pooled parsers and query
// cursors, for an idle process to return the rest. It is safe to call at
// any time; the evicted results are recomputed on demand.
func (c *Cache) ReleaseIdleMemory() {
	c.mu.Lock()
	c.lru.TrimToBytes(idleCacheBytes)
	c.mu.Unlock()
	drainPools()
}

// Code returns spans for a raw source text (markdown code blocks, any
// free-standing text).
func (c *Cache) Code(lang Lang, source string) Result {
	return c.get(cacheKey("code", lang, source), func() Result {
		return Highlight(lang, []byte(source))
	})
}

// CodeTransient is Code without memoization: a hit is served from the
// cache, but a computed result is NOT inserted. Streaming prefixes
// (the highlight seed push re-parses a growing code block every flush
// window) are parsed once and never requested again, so caching them
// would only churn the LRU with dead entries. Shares the compute
// semaphore and in-flight collapse with the cached paths.
func (c *Cache) CodeTransient(lang Lang, source string) Result {
	return c.getWith(cacheKey("code", lang, source), func() Result {
		return Highlight(lang, []byte(source))
	}, false)
}

// Patch returns patch-aligned spans for one file's unified diff.
func (c *Cache) Patch(lang Lang, patch string) Result {
	return c.get(cacheKey("patch", lang, patch), func() Result {
		return HighlightPatchText(lang, patch)
	})
}

// PatchWithContext is Patch primed with file content above each hunk
// (the review pane's fidelity upgrade). The context text is part of
// the key: different scopes/revisions hash apart.
func (c *Cache) PatchWithContext(lang Lang, patch, fileContent string) Result {
	return c.get(cacheKey("patchctx", lang, fileContent, patch), func() Result {
		return HighlightPatchTextPrimed(lang, patch, fileContent)
	})
}

// cacheKey hashes the full input. Parts are length-prefixed — a
// delimiter byte alone is not injective when parts can contain it
// (PatchWithContext hashes two arbitrary strings).
func cacheKey(kind string, lang Lang, parts ...string) [32]byte {
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0, byte(lang), byte(lang >> 8)})
	var lenBuf [8]byte
	for _, p := range parts {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(p)))
		h.Write(lenBuf[:])
		h.Write([]byte(p))
	}
	var key [32]byte
	h.Sum(key[:0])
	return key
}

func (c *Cache) get(key [32]byte, compute func() Result) Result {
	return c.getWith(key, compute, true)
}

func (c *Cache) getWith(key [32]byte, compute func() Result, memoize bool) Result {
	if res, ok := c.lookup(key); ok {
		return res
	}
	groupKey := string(key[:])
	v, _, _ := c.group.Do(groupKey, func() (any, error) {
		// A previous winner may have inserted between our miss and
		// joining the flight.
		if res, ok := c.lookup(key); ok {
			return res, nil
		}
		c.sem <- struct{}{}
		// Deferred so a computation that panics, which the RPC dispatcher
		// recovers, still returns its slot.
		defer func() { <-c.sem }()
		return compute(), nil
	})
	res := v.(Result)
	// Insertion is per caller, outside the flight closure: a transient
	// (non-memoizing) leader can be joined by a memoizing caller whose
	// cache-warming promise must hold regardless of who led the flight;
	// insert() dedupes when several memoizing waiters land. A failed
	// parse (timeout under load, parser error) degrades to plain but
	// can succeed on retry — memoizing it would pin the content plain
	// for the process lifetime.
	if memoize && !res.Incomplete {
		c.insert(key, res)
	}
	return res
}

func (c *Cache) lookup(key [32]byte) (Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Get(key)
}

func (c *Cache) insert(key [32]byte, res Result) {
	if int64(resultBytes(res)) > c.lru.MaxBytes() {
		return // pathological single entry; recompute on demand
	}
	if _, ok := c.lookup(key); ok {
		return // another caller of the same flight inserted it
	}
	res = compactResult(res)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.lru.Get(key); ok {
		return
	}
	c.lru.Put(key, res)
}

// resultBytes is an entry's retained size once compactResult has laid it
// out: the line headers, the run pairs as uint16s, and the entry's
// bookkeeping (its cacheEntry, list element and map slot).
func resultBytes(res Result) int {
	size := 224
	for _, line := range res.Lines {
		size += 24 + 2*len(line.Runs)
	}
	return size
}

// compactResult copies res into an exactly sized line slice and one run
// array its lines share. A computed result grows its slices by appending,
// so without the copy an entry retains their spare capacity too.
func compactResult(res Result) Result {
	if len(res.Lines) == 0 {
		return res
	}
	total := 0
	for _, line := range res.Lines {
		total += len(line.Runs)
	}
	lines := make([]EncodedLine, len(res.Lines))
	runs := make([]uint16, 0, total)
	for i, line := range res.Lines {
		if len(line.Runs) == 0 {
			continue
		}
		start := len(runs)
		runs = append(runs, line.Runs...)
		lines[i].Runs = runs[start:len(runs):len(runs)]
	}
	res.Lines = lines
	return res
}
