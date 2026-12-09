package codexusage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/provider/codex"
)

func int64Ptr(v int64) *int64 { return &v }

func sampleUsage() codex.AccountUsage {
	return codex.AccountUsage{
		LifetimeTokens: int64Ptr(42),
		DailyBuckets: []codex.AccountUsageDailyBucket{
			{StartDate: "2026-08-01", Tokens: 7},
		},
	}
}

func TestCacheServesWithinTTLAndRefetchesAfter(t *testing.T) {
	now := time.Unix(0, 0)
	cache := NewWith(time.Minute, 10*time.Second, func() time.Time { return now })

	calls := 0
	fetch := func(context.Context) (codex.AccountUsage, error) {
		calls++
		return sampleUsage(), nil
	}

	k := Key("codex", "acct-1")
	for i := 0; i < 3; i++ {
		if _, err := cache.Get(context.Background(), k, fetch); err != nil {
			t.Fatalf("Get: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("fetch called %d times inside the TTL, want 1", calls)
	}

	now = now.Add(time.Minute + time.Second)
	if _, err := cache.Get(context.Background(), k, fetch); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if calls != 2 {
		t.Fatalf("fetch called %d times after expiry, want 2", calls)
	}

	// Writing a sibling key after the previous entry expires prunes the expired entry.
	now = now.Add(time.Minute + time.Second)
	if _, err := cache.Get(context.Background(), Key("codex", "acct-2"), fetch); err != nil {
		t.Fatalf("Get sibling: %v", err)
	}
	cache.mu.Lock()
	remaining := len(cache.entries)
	cache.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("entries after sibling write = %d, want 1 (expired entry pruned)", remaining)
	}
}

// TestCacheKeepsFailuresBrieflyAndSharesThem covers the pair of rules that
// keep an error from turning into a fabricated empty report: the failure is
// returned to every caller, and it is retried sooner than a success would be.
func TestCacheKeepsFailuresBrieflyAndSharesThem(t *testing.T) {
	now := time.Unix(0, 0)
	cache := NewWith(time.Hour, 10*time.Second, func() time.Time { return now })

	wantErr := errors.New("boom")
	calls := 0
	fetch := func(context.Context) (codex.AccountUsage, error) {
		calls++
		return codex.AccountUsage{}, wantErr
	}

	k := Key("codex", "acct-1")
	if _, err := cache.Get(context.Background(), k, fetch); !errors.Is(err, wantErr) {
		t.Fatalf("first Get err = %v, want %v", err, wantErr)
	}
	if _, err := cache.Get(context.Background(), k, fetch); !errors.Is(err, wantErr) {
		t.Fatalf("cached Get err = %v, want the same error", err)
	}
	if calls != 1 {
		t.Fatalf("fetch called %d times inside the error TTL, want 1", calls)
	}

	now = now.Add(11 * time.Second)
	if _, err := cache.Get(context.Background(), k, fetch); !errors.Is(err, wantErr) {
		t.Fatalf("Get after error TTL err = %v", err)
	}
	if calls != 2 {
		t.Fatalf("fetch called %d times after the error TTL, want 2", calls)
	}
}

func TestCacheSingleFlightsConcurrentCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := New()

		release := make(chan struct{})
		var mu sync.Mutex
		calls := 0
		fetch := func(context.Context) (codex.AccountUsage, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			<-release
			return sampleUsage(), nil
		}

		const callers = 8
		var wg sync.WaitGroup
		results := make([]codex.AccountUsage, callers)
		k := Key("codex", "acct-1")
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				usage, err := cache.Get(context.Background(), k, fetch)
				if err != nil {
					t.Errorf("Get: %v", err)
				}
				results[i] = usage
			}(i)
		}
		// Every caller is parked: one in the load, the rest on its flight.
		synctest.Wait()
		close(release)
		wg.Wait()

		mu.Lock()
		defer mu.Unlock()
		if calls != 1 {
			t.Fatalf("fetch called %d times under concurrency, want 1", calls)
		}
		for i, usage := range results {
			if usage.LifetimeTokens == nil || *usage.LifetimeTokens != 42 {
				t.Fatalf("caller %d got %+v, want the shared result", i, usage)
			}
		}
	})
}

// TestCacheHandsOutIndependentCopies proves a caller cannot reach into the
// cached entry through either reference field.
func TestCacheHandsOutIndependentCopies(t *testing.T) {
	cache := New()
	fetch := func(context.Context) (codex.AccountUsage, error) { return sampleUsage(), nil }

	k := Key("codex", "acct-1")
	first, err := cache.Get(context.Background(), k, fetch)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	*first.LifetimeTokens = 999
	first.DailyBuckets[0].Tokens = 999

	second, err := cache.Get(context.Background(), k, fetch)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if *second.LifetimeTokens != 42 {
		t.Errorf("lifetime tokens = %d, want the cache to be unreachable through the pointer", *second.LifetimeTokens)
	}
	if second.DailyBuckets[0].Tokens != 7 {
		t.Errorf("bucket tokens = %d, want the cache to be unreachable through the slice", second.DailyBuckets[0].Tokens)
	}
}

func TestCacheKeysAreIndependent(t *testing.T) {
	cache := New()
	calls := map[CacheKey]int{}
	fetchFor := func(key CacheKey) Fetch {
		return func(context.Context) (codex.AccountUsage, error) {
			calls[key]++
			return sampleUsage(), nil
		}
	}

	acctA := Key("codex", "acct-a")
	acctB := Key("codex", "acct-b")
	for _, key := range []CacheKey{acctA, acctB, Key(" codex ", " acct-a ")} {
		if _, err := cache.Get(context.Background(), key, fetchFor(Key(key.Binary, key.AccountID))); err != nil {
			t.Fatalf("Get(%+v): %v", key, err)
		}
	}
	if calls[acctA] != 1 || calls[acctB] != 1 {
		t.Fatalf("calls = %v, want one per distinct key", calls)
	}
}

func TestCallerLeavingEndsOnlyItsWaitAndCanceledFetchIsNotCached(t *testing.T) {
	now := time.Unix(0, 0)
	cache := NewWith(time.Hour, time.Minute, func() time.Time { return now })

	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	fetch := func(ctx context.Context) (codex.AccountUsage, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		close(started)
		<-release
		if ctx.Err() != nil {
			return codex.AccountUsage{}, ctx.Err()
		}
		return sampleUsage(), nil
	}

	k1 := Key("codex", "acct-1")
	ctx1, cancel1 := context.WithCancel(context.Background())
	err1 := make(chan error, 1)
	go func() {
		_, err := cache.Get(ctx1, k1, fetch)
		err1 <- err
	}()
	<-started

	res2 := make(chan codex.AccountUsage, 1)
	err2 := make(chan error, 1)
	go func() {
		u, err := cache.Get(context.Background(), k1, fetch)
		res2 <- u
		err2 <- err
	}()

	cancel1()
	if err := <-err1; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-err2; err != nil {
		t.Fatalf("peer caller err = %v, want nil", err)
	}
	if u := <-res2; u.LifetimeTokens == nil || *u.LifetimeTokens != 42 {
		t.Fatalf("peer caller result = %+v, want sample usage", u)
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("fetch calls = %d, want 1", gotCalls)
	}

	// A fetch that itself returns context.Canceled (e.g. app shutdown) must not be cached.
	canceledCalls := 0
	canceledFetch := func(context.Context) (codex.AccountUsage, error) {
		canceledCalls++
		if canceledCalls == 1 {
			return codex.AccountUsage{}, context.Canceled
		}
		return sampleUsage(), nil
	}
	k2 := Key("codex", "acct-2")
	if _, err := cache.Get(context.Background(), k2, canceledFetch); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Get(k2) err = %v, want context.Canceled", err)
	}
	if u, err := cache.Get(context.Background(), k2, canceledFetch); err != nil || u.LifetimeTokens == nil || *u.LifetimeTokens != 42 {
		t.Fatalf("second Get(k2) = (%+v, %v), want fresh success (canceled error must not cache)", u, err)
	}
	if canceledCalls != 2 {
		t.Fatalf("canceledFetch calls = %d, want 2", canceledCalls)
	}
}
