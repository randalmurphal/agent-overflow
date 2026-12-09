package contentcache

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

func newTestCache(maxBytes int64, ttl time.Duration) (*Cache[[]byte], *time.Time) {
	clock := time.Unix(1_700_000_000, 0)
	cache := New(Config[[]byte]{
		MaxBytes: maxBytes,
		TTL:      ttl,
		Size:     func(v []byte) int64 { return int64(len(v)) },
		Now:      func() time.Time { return clock },
	})
	return cache, &clock
}

func put(t *testing.T, cache *Cache[[]byte], key string, size int) Entry[[]byte] {
	t.Helper()
	entry, err := cache.Put(key, make([]byte, size))
	if err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
	return entry
}

// The bound is on BYTES, and the entry that goes is the one nobody has read
// for longest, not the oldest, or a read would not protect anything.
func TestCacheEvictsLeastRecentlyUsed(t *testing.T) {
	cache, _ := newTestCache(30, time.Hour)
	a := put(t, cache, "a", 10)
	b := put(t, cache, "b", 10)
	if _, ok := cache.Get(a.ID); !ok {
		t.Fatal("a is missing before any eviction")
	}
	c := put(t, cache, "c", 10)
	// Full at 30 bytes; the next 10 evicts b, which a's Get just demoted to
	// least recently used.
	d := put(t, cache, "d", 10)

	if _, ok := cache.Get(b.ID); ok {
		t.Error("b survived: eviction is by insertion order, not by use")
	}
	for _, kept := range []Entry[[]byte]{a, c, d} {
		if _, ok := cache.Get(kept.ID); !ok {
			t.Errorf("%s was evicted while a less recently used entry remained", kept.Key)
		}
	}
	if got := cache.Bytes(); got != 30 {
		t.Errorf("Bytes() = %d, want 30", got)
	}
}

func TestCacheExpiresEntries(t *testing.T) {
	cache, clock := newTestCache(1_000, time.Minute)
	entry := put(t, cache, "a", 10)

	*clock = clock.Add(59 * time.Second)
	if _, ok := cache.Get(entry.ID); !ok {
		t.Fatal("entry expired before its TTL")
	}
	*clock = clock.Add(time.Second)
	if _, ok := cache.Get(entry.ID); ok {
		t.Fatal("entry survived its TTL")
	}
	// The bytes go with it: an expiry that only hid the entry would leave
	// the bound counting values nothing can reach.
	if got := cache.Bytes(); got != 0 {
		t.Fatalf("Bytes() = %d after expiry, want 0", got)
	}
}

// Nothing calls Get on an entry nobody wants, so a Put has to be what
// reclaims it.
func TestCachePutSweepsExpiredEntries(t *testing.T) {
	cache, clock := newTestCache(1_000, time.Minute)
	put(t, cache, "stale", 100)
	*clock = clock.Add(2 * time.Minute)
	put(t, cache, "fresh", 10)
	if got := cache.Bytes(); got != 10 {
		t.Fatalf("Bytes() = %d, want 10: the expired entry was never reclaimed", got)
	}
}

func TestCacheRefusesValuesItCannotBound(t *testing.T) {
	cache, _ := newTestCache(100, time.Hour)
	_, err := cache.Put("a", make([]byte, 101))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Put returned %v, want ErrTooLarge", err)
	}
	if err == nil || !strings.Contains(err.Error(), "101") {
		t.Fatalf("Put error = %v, want it to name the value's size", err)
	}
	// Refused, not partially applied.
	if got := cache.Bytes(); got != 0 {
		t.Fatalf("Bytes() = %d after a refusal, want 0", got)
	}
	if _, err := cache.Put("a", nil); err == nil {
		t.Fatal("Put accepted a value the bound could never evict")
	}
}

func TestCacheLookupFindsByKey(t *testing.T) {
	cache, _ := newTestCache(1_000, time.Hour)
	stored := put(t, cache, "k", 10)

	found, ok := cache.Lookup("k")
	if !ok || found.ID != stored.ID {
		t.Fatalf("Lookup = (%v, %v), want the entry stored under the key", found.ID, ok)
	}
	if _, ok := cache.Lookup(""); ok {
		t.Fatal("Lookup answered for the empty key")
	}
	if _, ok := cache.Lookup("never stored"); ok {
		t.Fatal("Lookup answered for a key nothing stored")
	}
}

// Two callers that both missed Lookup resolve the same content and both Put
// it. The second must not retire the id the first already handed out, or
// that client's ticketed GET answers 404 for content the cache holds.
func TestCachePutKeepsALiveEntryUnderTheSameKey(t *testing.T) {
	cache, clock := newTestCache(1_000, time.Minute)
	first := put(t, cache, "k", 10)
	second := put(t, cache, "k", 20)
	if second.ID != first.ID {
		t.Fatalf("second Put answered id %q, want the held %q", second.ID, first.ID)
	}
	if _, ok := cache.Get(first.ID); !ok {
		t.Fatal("the first caller's id stopped resolving")
	}
	if got := cache.Bytes(); got != 10 {
		t.Fatalf("Bytes() = %d, want 10: the duplicate was stored as well", got)
	}

	// Once the held entry expires, a Put under the key is a re-resolve and
	// replaces it under a fresh id.
	*clock = clock.Add(time.Minute)
	replaced := put(t, cache, "k", 20)
	if replaced.ID == first.ID {
		t.Fatal("a Put after expiry reused the expired id")
	}
	if got := cache.Bytes(); got != 20 {
		t.Fatalf("Bytes() = %d after the replacement, want 20", got)
	}
}

// Remove retires one id: its key misses afterwards, its bytes are released,
// and a stale id does not reach the entry a later Put stored under the key.
func TestCacheRemoveDropsOneEntryByID(t *testing.T) {
	cache, _ := newTestCache(1_000, time.Hour)
	first := put(t, cache, "k", 10)
	other := put(t, cache, "other", 5)
	cache.Remove(first.ID)
	if _, ok := cache.Get(first.ID); ok {
		t.Fatal("the removed id still resolves")
	}
	if _, ok := cache.Lookup("k"); ok {
		t.Fatal("the removed entry's key still resolves")
	}
	if got := cache.Bytes(); got != 5 {
		t.Fatalf("Bytes() = %d after Remove, want 5", got)
	}
	replaced := put(t, cache, "k", 20)
	cache.Remove(first.ID)
	cache.Remove("never-stored")
	for _, kept := range []Entry[[]byte]{replaced, other} {
		if _, ok := cache.Get(kept.ID); !ok {
			t.Fatalf("Remove of a stale id dropped %q", kept.Key)
		}
	}
	if got := cache.Bytes(); got != 25 {
		t.Fatalf("Bytes() = %d, want 25", got)
	}
}

// Pins the character class the routes' path segment and the frontend's
// transfer-URL check both admit.
func TestCacheClearDropsEveryEntry(t *testing.T) {
	cache, _ := newTestCache(100, time.Hour)
	a := put(t, cache, "a", 10)
	b := put(t, cache, "b", 20)
	cache.Clear()
	for _, gone := range []Entry[[]byte]{a, b} {
		if _, ok := cache.Get(gone.ID); ok {
			t.Errorf("%s still resolves by id after Clear", gone.Key)
		}
		if _, ok := cache.Lookup(gone.Key); ok {
			t.Errorf("%s still resolves by key after Clear", gone.Key)
		}
	}
	if got := cache.Bytes(); got != 0 {
		t.Errorf("Bytes() = %d after Clear, want 0", got)
	}
	put(t, cache, "a", 100)
}

func TestCacheIDsAreURLSafe(t *testing.T) {
	cache, _ := newTestCache(1_000_000, time.Hour)
	safe := regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	seen := map[string]bool{}
	for i := range 200 {
		entry := put(t, cache, fmt.Sprintf("k%d", i), 1)
		if !safe.MatchString(entry.ID) {
			t.Fatalf("id %q is outside [A-Za-z0-9_-]", entry.ID)
		}
		if seen[entry.ID] {
			t.Fatalf("id %q was issued twice", entry.ID)
		}
		seen[entry.ID] = true
	}
}

// Runs under -race: a route reads while bound methods write, and every path
// mutates the LRU list.
func TestCacheIsConcurrentlyUsable(t *testing.T) {
	cache := New(Config[[]byte]{
		MaxBytes: 64 << 10,
		TTL:      time.Minute,
		Size:     func(v []byte) int64 { return int64(len(v)) },
	})
	t.Cleanup(cache.Clear)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				key := fmt.Sprintf("w%d-%d", worker, i%7)
				entry, err := cache.Put(key, make([]byte, 512))
				if err != nil {
					t.Errorf("Put: %v", err)
					return
				}
				cache.Get(entry.ID)
				cache.Lookup(key)
				cache.Bytes()
			}
		}()
	}
	wg.Wait()
	if got := cache.Bytes(); got < 0 || got > 64<<10 {
		t.Fatalf("Bytes() = %d, outside the cache bound", got)
	}
}

func TestNewRefusesAnUnboundedCache(t *testing.T) {
	size := func(v []byte) int64 { return int64(len(v)) }
	for name, cfg := range map[string]Config[[]byte]{
		"no bytes": {TTL: time.Minute, Size: size},
		"no ttl":   {MaxBytes: 1, Size: size},
		"no size":  {MaxBytes: 1, TTL: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("New accepted a cache it cannot bound")
				}
			}()
			New(cfg)
		})
	}
}

func TestCacheBackgroundSweepReclaimsExpiredEntries(t *testing.T) {
	cache := New(Config[[]byte]{
		MaxBytes: 1 << 20,
		TTL:      30 * time.Millisecond,
		Size:     func(v []byte) int64 { return int64(len(v)) },
	})
	defer cache.Clear()
	put(t, cache, "big", 64<<10)

	waitfor.Until(t, "the background sweep to reclaim the expired entry and disarm", func() bool {
		return sweptClean(cache)
	})
}

// sweptClean reports whether cache holds nothing and has no sweep armed.
func sweptClean(cache *Cache[[]byte]) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.bytes == 0 && cache.sweepTimer == nil
}

func TestCacheBackgroundSweepRearmsAfterEvictionBeforeFirstExpiry(t *testing.T) {
	t.Parallel()
	var (
		clockMu sync.Mutex
		now     = time.Unix(1000, 0)
	)
	setNow := func(next time.Time) {
		clockMu.Lock()
		now = next
		clockMu.Unlock()
	}

	// Leave Config.Now nil so useWallClock stays true, then steer cache.now
	// deterministically so wall-clock jitter on the first timer callback cannot
	// accidentally expire B and C during the first sweep.
	cache := New(Config[[]byte]{
		MaxBytes: 2048,
		TTL:      20 * time.Millisecond,
		Size:     func(v []byte) int64 { return int64(len(v)) },
	})
	cache.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	t.Cleanup(cache.Clear)

	put(t, cache, "a", 1024)
	setNow(now.Add(10 * time.Millisecond))
	put(t, cache, "b", 1024)
	put(t, cache, "c", 1024)
	if got := cache.Bytes(); got != 2048 {
		t.Fatalf("Bytes after evicting a = %d, want 2048", got)
	}

	// Freeze fake clock at A's expiry (20ms): B and C were stored at 10ms so
	// they are not expired yet. The first timer fires, drops nothing, and must
	// rearm a new sweep timer (sweepGen advances from 1 to 2).
	setNow(time.Unix(1000, 0).Add(20 * time.Millisecond))
	waitfor.Until(t, "the first sweep to rearm while entries remain", func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.sweepGen >= 2 && cache.sweepTimer != nil
	})
	if got := cache.Bytes(); got != 2048 {
		t.Fatalf("Bytes before B/C expiry = %d, want 2048", got)
	}

	// Advance fake clock past B and C's expiry (35ms > 10ms + 20ms); the
	// rearmed sweep must reclaim both entries and disarm its timer.
	setNow(time.Unix(1000, 0).Add(35 * time.Millisecond))
	waitfor.Until(t, "the rearmed sweep to reclaim B and C and disarm", func() bool {
		return sweptClean(cache)
	})
}

func TestCacheCloseRejectsLatePutAndLeavesNoSweepTimer(t *testing.T) {
	t.Parallel()
	cache := New(Config[[]byte]{
		MaxBytes: 1 << 20,
		TTL:      30 * time.Minute,
		Size:     func(v []byte) int64 { return int64(len(v)) },
	})
	entry := put(t, cache, "before-close", 1024)
	cache.Close()

	if _, ok := cache.Get(entry.ID); ok {
		t.Fatal("Get returned entry after Close")
	}
	if _, ok := cache.Lookup("before-close"); ok {
		t.Fatal("Lookup returned entry after Close")
	}
	if _, err := cache.Put("after-close", make([]byte, 1024)); !errors.Is(err, ErrClosed) {
		t.Fatalf("Put after Close = %v, want ErrClosed", err)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.bytes != 0 || cache.sweepTimer != nil {
		t.Fatalf("closed cache retained state: bytes=%d timerNil=%v", cache.bytes, cache.sweepTimer == nil)
	}
}

// TrimToBytes keeps the most recently used entries that fit, drops the
// rest and anything expired, and stops the sweep once nothing is held.
func TestCacheTrimToBytesKeepsTheMostRecentlyUsed(t *testing.T) {
	cache, clock := newTestCache(100, time.Hour)
	a := put(t, cache, "a", 10)
	b := put(t, cache, "b", 10)
	c := put(t, cache, "c", 10)
	if _, ok := cache.Get(a.ID); !ok {
		t.Fatal("a is missing before the trim")
	}
	// Most recent first: a, c, b. A 20 byte trim keeps a and c.
	cache.TrimToBytes(20)
	if _, ok := cache.Get(b.ID); ok {
		t.Error("the trim kept the least recently used entry")
	}
	for _, kept := range []Entry[[]byte]{a, c} {
		if _, ok := cache.Get(kept.ID); !ok {
			t.Errorf("the trim dropped %s, which fits", kept.Key)
		}
	}
	if _, ok := cache.Lookup("b"); ok {
		t.Error("the trimmed entry's key still resolves")
	}
	if got := cache.Bytes(); got != 20 {
		t.Errorf("Bytes() = %d after the trim, want 20", got)
	}

	// An expired entry goes even when it fits.
	*clock = clock.Add(2 * time.Hour)
	cache.TrimToBytes(100)
	cache.mu.Lock()
	held := cache.bytes
	cache.mu.Unlock()
	if held != 0 {
		t.Errorf("the trim kept %d bytes of expired entries", held)
	}
}

func TestCacheTrimToBytesZeroDisarmsTheSweep(t *testing.T) {
	cache := New(Config[[]byte]{
		MaxBytes: 1 << 20,
		TTL:      time.Hour,
		Size:     func(v []byte) int64 { return int64(len(v)) },
	})
	defer cache.Close()
	put(t, cache, "big", 64<<10)
	cache.mu.Lock()
	armed := cache.sweepTimer != nil
	cache.mu.Unlock()
	if !armed {
		t.Fatal("a held entry armed no sweep")
	}
	cache.TrimToBytes(0)
	if !sweptClean(cache) {
		t.Fatal("trimming to zero left bytes held or the sweep armed")
	}
}
