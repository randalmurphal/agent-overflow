package git

import (
	"context"
	"sync"
	"time"

	"agent-overflow/internal/boundedcache"
)

// factCache holds answers by key and the reads in flight that will answer
// them, so concurrent callers asking for one key, in one batch or in
// overlapping ones, share one read. It holds at most maxEntries entries
// whose estimated sizes (size) total at most maxBytes, evicting the least
// recently used first; an entry past its expiry is dropped when it is
// next asked for or evicted. An entry larger than maxEntryBytes
// (maxBytes/64 unless the cache's maker sets it) is never held. A flight
// is held only while its owner reads it, so flights are bounded by the
// keys of the calls in flight.
type factCache[V any] struct {
	mu      sync.Mutex
	lru     *boundedcache.LRU[string, factEntry[V]]
	flights map[string]*factFlight[V]
	// gen counts clears: a flight settles into the cache only in the
	// generation it was claimed in.
	gen uint64
	// onJoin, for tests, is told (under mu) of each claim that joins
	// another caller's flight.
	onJoin func(key string)
}

type factEntry[V any] struct {
	value   V
	expires time.Time // zero never expires
}

// factFlight is one key's read in flight. done is closed once value is
// the answer, and ok says whether there is one (false: the read failed,
// and a waiter answers as its owner did not).
type factFlight[V any] struct {
	done  chan struct{}
	value V
	ok    bool
	gen   uint64
}

func newFactCache[V any](maxEntries int, maxBytes int64, size func(string, V) int64) *factCache[V] {
	return newFactCacheWithMaxEntry(maxEntries, maxBytes, maxBytes/64, size)
}

func newFactCacheWithMaxEntry[V any](maxEntries int, maxBytes, maxEntryBytes int64, size func(string, V) int64) *factCache[V] {
	return &factCache[V]{
		lru: boundedcache.New(boundedcache.Config[string, factEntry[V]]{
			MaxEntries:    maxEntries,
			MaxBytes:      maxBytes,
			MaxEntryBytes: maxEntryBytes,
			Size:          func(key string, entry factEntry[V]) int64 { return size(key, entry.value) },
		}),
	}
}

// claim answers key's held value (hit), the flight another caller reads
// it in (wait), or a new flight this caller now owns and must settle
// (own). Exactly one of the three is set. With fresh, a held value that
// can change (one with an expiry) is not answered: the key is read again,
// or the read in flight joined, and the held value stays until that read
// settles a value that replaces it. A value held without expiry answers
// either way.
func (c *factCache[V]) claim(key string, now time.Time, fresh bool) (value V, hit bool, wait, own *factFlight[V]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.lru.Peek(key); ok {
		switch {
		case entry.expires.IsZero():
			c.lru.Get(key)
			return entry.value, true, nil, nil
		case !now.Before(entry.expires):
			c.lru.Delete(key)
		case !fresh:
			c.lru.Get(key)
			return entry.value, true, nil, nil
		}
	}
	if flight, ok := c.flights[key]; ok {
		if c.onJoin != nil {
			c.onJoin(key)
		}
		return value, false, flight, nil
	}
	if c.flights == nil {
		c.flights = map[string]*factFlight[V]{}
	}
	flight := &factFlight[V]{done: make(chan struct{}), gen: c.gen}
	c.flights[key] = flight
	return value, false, nil, flight
}

// get answers key's held value without claiming a read.
func (c *factCache[V]) get(key string, now time.Time) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.lru.Peek(key); ok {
		if entry.expires.IsZero() || now.Before(entry.expires) {
			c.lru.Get(key)
			return entry.value, true
		}
		c.lru.Delete(key)
	}
	var zero V
	return zero, false
}

// put holds value under key until expires (zero: no expiry), evicting as
// the bounds require.
func (c *factCache[V]) put(key string, value V, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Put(key, factEntry[V]{value: value, expires: expires})
}

// settle ends flight, which the caller owns: waiters are answered value
// (ok false: no answer), and with keep the value is held until expires.
func (c *factCache[V]) settle(key string, flight *factFlight[V], value V, ok, keep bool, expires time.Time) {
	c.mu.Lock()
	if c.flights[key] == flight {
		delete(c.flights, key)
	}
	if ok && keep && flight.gen == c.gen {
		c.lru.Put(key, factEntry[V]{value: value, expires: expires})
	}
	c.mu.Unlock()
	flight.value, flight.ok = value, ok
	close(flight.done)
}

// await answers flight's value once it settles, or false when ctx ends
// first or the flight had no answer.
func (f *factFlight[V]) await(ctx context.Context) (V, bool) {
	select {
	case <-f.done:
		return f.value, f.ok
	case <-ctx.Done():
		var zero V
		return zero, false
	}
}

// releaseIdle drops every entry past its expiry at now, which a later ask
// would drop anyway, then the least recently used entries until at most
// maxBytes remain. It visits every entry, and the caches it serves hold a
// few thousand. Flights in progress are untouched and still settle.
func (c *factCache[V]) releaseIdle(now time.Time, maxBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.DeleteFunc(func(_ string, entry factEntry[V]) bool {
		return !entry.expires.IsZero() && !now.Before(entry.expires)
	})
	c.lru.TrimToBytes(maxBytes)
}

// clear forgets every entry; flights in progress answer their waiters and
// hold nothing.
func (c *factCache[V]) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.lru.Clear()
	c.flights = nil
}

// factBytes estimates what a held fact costs: its strings, a label list's
// labels and the entry's fixed overhead (the list element, the map slot
// and the struct).
func factBytes(key string, fact ForgeFact) int64 {
	const overhead = 256
	bytes := int64(overhead + 2*len(key) + len(fact.URL) + len(fact.Title) + len(fact.Kind) + len(fact.State) +
		len(fact.Color) + len(fact.TextColor) + len(fact.OID) + len(fact.MIME) + len(fact.Text) + len(fact.Path))
	for _, label := range fact.Labels {
		bytes += labelBytes(label)
	}
	return bytes
}

// labelBytes estimates one label of a list: its slot in the list (three
// string headers, 48 bytes, with allocation rounding) and its strings.
func labelBytes(label ForgeLabel) int64 {
	const slot = 64
	return int64(slot + len(label.Title) + len(label.Color) + len(label.TextColor))
}
