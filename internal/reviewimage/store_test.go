package reviewimage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

// meteredStore counts the bytes the store allocated and has not let go of,
// and the most it ever held at once.
type meteredStore struct {
	*Store
	mu        sync.Mutex
	live, max int64
}

func newMetered(t *testing.T, budget int64, wait time.Duration) *meteredStore {
	t.Helper()
	m := &meteredStore{Store: New(budget, time.Hour, wait)}
	t.Cleanup(m.Clear)
	m.alloc = func(n int64) []byte {
		m.mu.Lock()
		m.live += n
		m.max = max(m.max, m.live)
		m.mu.Unlock()
		return make([]byte, n)
	}
	m.free = func(n int64) {
		m.mu.Lock()
		m.live -= n
		m.mu.Unlock()
	}
	return m
}

func fillWith(b byte) func([]byte) (string, error) {
	return func(buf []byte) (string, error) {
		for i := range buf {
			buf[i] = b
		}
		return "image/png", nil
	}
}

// Many loads and many readers at once never hold more than the budget:
// a load waits for room that a reader's close or an eviction frees.
func TestConcurrentLoadsAndReadersStayInsideTheBudget(t *testing.T) {
	t.Parallel()
	const budget = 100
	store := newMetered(t, budget, 10*time.Second)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entry, err := store.Load(context.Background(), fmt.Sprintf("k%d", i), 60, fillWith(byte(i)))
			if err != nil {
				errs <- err
				return
			}
			content, ok := store.Open(entry.ID)
			if !ok {
				return // evicted before it was opened: a client mints again
			}
			// Yield while holding the entry so other loads contend for its room.
			runtime.Gosched()
			data, err := io.ReadAll(content)
			if err != nil || len(data) != 60 || data[0] != byte(i) {
				errs <- fmt.Errorf("read %d: %d bytes, err %v", i, len(data), err)
			}
			_ = content.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if store.max > budget {
		t.Fatalf("the store held %d bytes at once, over the %d byte budget", store.max, budget)
	}
	if store.live != store.Held() {
		t.Fatalf("allocated %d bytes, accounted %d", store.live, store.Held())
	}
}

func TestConcurrentMissesShareOneLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newMetered(t, 100, time.Second)
		var fills atomic.Int32
		release := make(chan struct{})
		var wg sync.WaitGroup
		ids := make([]string, 8)
		for i := range ids {
			wg.Go(func() {
				entry, err := store.Load(t.Context(), "same", 40, func(buf []byte) (string, error) {
					fills.Add(1)
					<-release
					return "image/png", nil
				})
				if err != nil {
					t.Error(err)
				}
				ids[i] = entry.ID
			})
		}
		// Every load is blocked: one in the fill, the others on its flight.
		synctest.Wait()
		close(release)
		wg.Wait()
		if fills.Load() != 1 {
			t.Fatalf("%d fills for one key, want 1", fills.Load())
		}
		for _, id := range ids {
			if id != ids[0] {
				t.Fatalf("loads answered different entries %v", ids)
			}
		}
		if store.max != 40 {
			t.Fatalf("held %d bytes at most, want one copy of 40", store.max)
		}
	})
}

// An entry a response is reading stays; a load that needs its room waits
// for the close, and past its wait refuses with a sentence. The reader
// guard: the refused load leaves the entry listed, so it still opens
// before that reader closes.
func TestAnEntryBeingReadIsNotFreed(t *testing.T) {
	t.Parallel()
	store := newMetered(t, 100, 50*time.Millisecond)
	a, err := store.Load(context.Background(), "a", 70, fillWith(1))
	if err != nil {
		t.Fatal(err)
	}
	content, ok := store.Open(a.ID)
	if !ok {
		t.Fatal("a is not open")
	}
	if _, err := store.Load(context.Background(), "b", 70, fillWith(2)); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("a load past a read entry = %v, want ErrNoRoom", err)
	}
	if store.Held() != 70 || store.max != 70 {
		t.Fatalf("held %d (max %d) while refusing, want 70", store.Held(), store.max)
	}
	second, ok := store.Open(a.ID)
	if !ok {
		t.Fatal("a no longer opens after a competing load failed")
	}
	_ = second.Close()
	if err := content.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(context.Background(), "b", 70, fillWith(2)); err != nil {
		t.Fatalf("b after a closed: %v", err)
	}
	if store.max > 100 {
		t.Fatalf("held %d bytes at once", store.max)
	}
}

func TestALoadWaitsForAReaderToClose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newMetered(t, 100, 5*time.Second)
		a, err := store.Load(t.Context(), "a", 70, fillWith(1))
		if err != nil {
			t.Fatal(err)
		}
		content, _ := store.Open(a.ID)
		done := make(chan error, 1)
		go func() {
			_, err := store.Load(t.Context(), "b", 70, fillWith(2))
			done <- err
		}()
		// b is blocked waiting for room, not finished.
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("b loaded while a was being read: %v", err)
		default:
		}
		_ = content.Close()
		if err := <-done; err != nil {
			t.Fatalf("b after a closed: %v", err)
		}
		if store.max > 100 {
			t.Fatalf("held %d bytes at once", store.max)
		}
		if _, ok := store.Open(a.ID); ok {
			t.Fatal("a still resolves after b evicted it")
		}
	})
}

func TestAFailedFillHoldsNothing(t *testing.T) {
	t.Parallel()
	store := newMetered(t, 100, time.Second)
	if _, err := store.Load(context.Background(), "a", 50, func([]byte) (string, error) { return "", errors.New("changed") }); err == nil {
		t.Fatal("a failed fill answered an entry")
	}
	if store.Held() != 0 || store.live != 0 {
		t.Fatalf("held %d, live %d after a failed fill", store.Held(), store.live)
	}
	var fills int
	if _, err := store.Load(context.Background(), "a", 50, func(buf []byte) (string, error) { fills++; return "image/png", nil }); err != nil || fills != 1 {
		t.Fatalf("the next load did not fill again: %v, %d", err, fills)
	}
}

func TestClearForgetsEntriesAndFreesReadOnesOnClose(t *testing.T) {
	t.Parallel()
	store := newMetered(t, 100, time.Second)
	a, _ := store.Load(context.Background(), "a", 30, fillWith(1))
	b, _ := store.Load(context.Background(), "b", 30, fillWith(2))
	content, _ := store.Open(a.ID)
	store.Clear()
	for _, id := range []string{a.ID, b.ID} {
		if _, ok := store.Open(id); ok {
			t.Fatalf("%s resolves after Clear", id)
		}
	}
	if store.Held() != 30 {
		t.Fatalf("held %d after Clear with one reader, want 30", store.Held())
	}
	if data, _ := io.ReadAll(content); len(data) != 30 {
		t.Fatalf("the reader lost its bytes: %d", len(data))
	}
	_ = content.Close()
	_ = content.Close()
	if store.Held() != 0 || store.live != 0 {
		t.Fatalf("held %d, live %d after the reader closed", store.Held(), store.live)
	}
}

// View holds its entry as a reader while fn runs: an entry cleared or
// evicted meanwhile keeps its bytes until fn returns, and is freed then.
func TestViewHoldsItsEntryWhileItRuns(t *testing.T) {
	t.Parallel()
	store := newMetered(t, 100, 50*time.Millisecond)
	a, err := store.Load(context.Background(), "a", 70, fillWith(7))
	if err != nil {
		t.Fatal(err)
	}
	found, err := store.View(a.ID, func(data []byte) error {
		if _, err := store.Load(context.Background(), "b", 70, fillWith(2)); !errors.Is(err, ErrNoRoom) {
			t.Errorf("a load past a viewed entry = %v, want ErrNoRoom", err)
		}
		store.Clear()
		if len(data) != 70 || data[0] != 7 || store.Held() != 70 {
			t.Errorf("during the view: %d bytes, held %d", len(data), store.Held())
		}
		return errors.New("from fn")
	})
	if !found || err == nil || err.Error() != "from fn" {
		t.Fatalf("View = %v, %v, want fn's error", found, err)
	}
	if store.Held() != 0 || store.live != 0 {
		t.Fatalf("held %d, live %d after the view of a cleared entry", store.Held(), store.live)
	}
	if found, err := store.View(a.ID, func([]byte) error { t.Error("fn ran for no entry"); return nil }); found || err != nil {
		t.Fatalf("View of a gone id = %v, %v", found, err)
	}
}

func TestEntriesExpire(t *testing.T) {
	t.Parallel()
	store := New(100, time.Minute, time.Second)
	t.Cleanup(store.Clear)
	clock := time.Unix(1_700_000_000, 0)
	store.now = func() time.Time { return clock }
	a, _ := store.Load(context.Background(), "a", 10, fillWith(1))
	clock = clock.Add(time.Minute)
	if _, ok := store.Open(a.ID); ok || store.Held() != 0 {
		t.Fatalf("an expired entry resolves (held %d)", store.Held())
	}
}

func TestLoadRefusesWhatCannotFit(t *testing.T) {
	t.Parallel()
	store := New(100, time.Minute, time.Second)
	t.Cleanup(store.Clear)
	if _, err := store.Load(context.Background(), "a", 101, fillWith(1)); err == nil {
		t.Fatal("a load over the budget was accepted")
	}
}

// A waiting load whose caller leaves answers the caller's error at once,
// not ErrNoRoom after the wait, and holds nothing.
func TestCancelingAWaitingLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newMetered(t, 100, time.Minute)
		a, _ := store.Load(t.Context(), "a", 70, fillWith(1))
		content, _ := store.Open(a.ID)
		defer func() { _ = content.Close() }()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := store.Load(ctx, "b", 70, fillWith(2))
			done <- err
		}()
		// b is waiting for room before its caller leaves.
		synctest.Wait()
		cancel()
		// Answered at once: under fake time, an answer that came only from
		// the minute's wait would advance the clock.
		start := time.Now()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("a canceled load = %v, want context.Canceled", err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("a canceled load answered after %v of fake time, want at once", waited)
		}
		if store.Held() != 70 {
			t.Fatalf("held %d, want only a", store.Held())
		}
	})
}

// A fill that panics releases its reservation, its buffer and its flight
// before the panic goes on, so the next load of the key fills afresh.
func TestAPanickingFillReleasesEverything(t *testing.T) {
	t.Parallel()
	store := newMetered(t, 100, time.Second)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic did not reach the caller")
			}
		}()
		_, _ = store.Load(context.Background(), "a", 60, func([]byte) (string, error) { panic("boom") })
	}()
	if store.Held() != 0 || store.live != 0 {
		t.Fatalf("held %d, live %d after a panicking fill", store.Held(), store.live)
	}
	if _, err := store.Load(context.Background(), "a", 60, fillWith(1)); err != nil {
		t.Fatalf("the next load of the key: %v", err)
	}
}

// A load admitted before Clear and finishing after it publishes nothing:
// its waiters and its caller get ErrCleared, its bytes are charged until
// it returns, and a load of the key after Clear fills afresh.
func TestALoadFinishingAfterClearPublishesNothing(t *testing.T) {
	t.Parallel()
	store := newMetered(t, 100, time.Second)
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := store.Load(context.Background(), "a", 40, func(buf []byte) (string, error) {
			close(started)
			<-release
			return "image/png", nil
		})
		done <- err
	}()
	<-started
	store.Clear()
	if store.Held() != 40 {
		t.Fatalf("held %d during the cleared load, want its 40", store.Held())
	}
	fresh, err := store.Load(context.Background(), "a", 40, fillWith(3))
	if err != nil {
		t.Fatalf("a load after Clear: %v", err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrCleared) {
		t.Fatalf("the cleared load = %v, want ErrCleared", err)
	}
	if store.Held() != 40 || store.live != 40 {
		t.Fatalf("held %d, live %d, want only the fresh entry", store.Held(), store.live)
	}
	content, ok := store.Open(fresh.ID)
	if !ok {
		t.Fatal("the fresh entry does not open")
	}
	if data, _ := io.ReadAll(content); data[0] != 3 {
		t.Fatalf("the key serves %d, want the fresh fill", data[0])
	}
	_ = content.Close()
}

// LoadWithin reserves its limit first, then only what the fill takes.
func TestLoadWithinShrinksItsReservation(t *testing.T) {
	t.Parallel()
	store := newMetered(t, 100, time.Second)
	var during int64
	entry, err := store.LoadWithin(context.Background(), "a", 90, func(take func(int64) ([]byte, error)) (string, error) {
		during = store.Held()
		if _, err := take(91); err == nil {
			t.Error("a take past the limit was granted")
		}
		buf, err := take(10)
		if err != nil {
			return "", err
		}
		if _, err := take(10); err == nil {
			t.Error("a second take was granted")
		}
		copy(buf, "0123456789")
		return "image/svg+xml", nil
	})
	if err != nil || entry.Size != 10 {
		t.Fatalf("entry %+v, err %v", entry, err)
	}
	if during != 90 || store.Held() != 10 || store.max != 10 {
		t.Fatalf("held %d before take and %d after (allocated at most %d), want 90 then 10", during, store.Held(), store.max)
	}
	if _, err := store.LoadWithin(context.Background(), "b", 50, func(func(int64) ([]byte, error)) (string, error) { return "image/png", nil }); err == nil {
		t.Fatal("a fill that took no buffer was held")
	}
	if store.Held() != 10 {
		t.Fatalf("held %d after a fill that took nothing", store.Held())
	}
}

func TestBackgroundSweepReclaimsExpiredEntries(t *testing.T) {
	t.Parallel()
	store := New(1<<20, 30*time.Millisecond, time.Second)
	defer store.Clear()
	if _, err := store.Load(context.Background(), "img", 4096, fillWith(7)); err != nil {
		t.Fatalf("Load: %v", err)
	}
	waitfor.Until(t, "the background sweep to reclaim the expired entry", func() bool { return store.Held() == 0 })
}

func TestBackgroundSweepRearmsAfterEvictionBeforeFirstExpiry(t *testing.T) {
	t.Parallel()
	// Budget fits two 1024-byte entries. Drive expiration from a controlled
	// fake clock so wall-clock jitter on the first timer callback can never
	// accidentally expire B and C during the first sweep.
	var (
		clockMu sync.Mutex
		now     = time.Unix(1000, 0)
	)
	setNow := func(next time.Time) {
		clockMu.Lock()
		now = next
		clockMu.Unlock()
	}

	store := New(2048, 20*time.Millisecond, time.Second)
	store.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	defer store.Clear()

	if _, err := store.Load(context.Background(), "a", 1024, fillWith(1)); err != nil {
		t.Fatalf("Load a: %v", err)
	}
	setNow(now.Add(10 * time.Millisecond))
	if _, err := store.Load(context.Background(), "b", 1024, fillWith(2)); err != nil {
		t.Fatalf("Load b: %v", err)
	}
	if _, err := store.Load(context.Background(), "c", 1024, fillWith(3)); err != nil {
		t.Fatalf("Load c: %v", err)
	}
	if got := store.Held(); got != 2048 {
		t.Fatalf("held after evicting a = %d, want 2048", got)
	}

	// Freeze fake clock at A's expiry (20ms): B and C were stored at 10ms so
	// they are NOT expired yet. The first timer fires, drops nothing, and must
	// rearm a new sweep timer (sweepGen advances from 1 to 2).
	setNow(time.Unix(1000, 0).Add(20 * time.Millisecond))
	waitfor.Until(t, "the first sweep to rearm while entries remain", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.sweepGen >= 2 && store.sweepTimer != nil
	})
	if got := store.Held(); got != 2048 {
		t.Fatalf("held before B/C expiry = %d, want 2048", got)
	}

	// Advance fake clock past B and C's expiry (35ms > 10ms + 20ms); the
	// rearmed sweep must reclaim both entries automatically.
	setNow(time.Unix(1000, 0).Add(35 * time.Millisecond))
	waitfor.Until(t, "the rearmed sweep to reclaim B and C", func() bool { return store.Held() == 0 })
}

func TestStoreCloseRejectsInFlightAndLateLoadsWithNoSweepTimer(t *testing.T) {
	t.Parallel()
	store := New(1<<20, 30*time.Minute, time.Second)
	entered := make(chan struct{})
	release := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		_, err := store.Load(context.Background(), "in-flight", 4096, func(buf []byte) (string, error) {
			close(entered)
			<-release
			return "image/png", nil
		})
		errCh <- err
	}()
	<-entered
	store.Close()
	close(release)
	if err := <-errCh; !errors.Is(err, ErrClosed) {
		t.Fatalf("in-flight Load across Close = %v, want ErrClosed", err)
	}
	if _, err := store.Load(context.Background(), "after-close", 4096, fillWith(1)); !errors.Is(err, ErrClosed) {
		t.Fatalf("Load after Close = %v, want ErrClosed", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.used != 0 || store.sweepTimer != nil {
		t.Fatalf("closed store retained state: used=%d timerNil=%v", store.used, store.sweepTimer == nil)
	}
}

// An idle release keeps the most recently used entries within idleBytes,
// drops the rest, and leaves an entry a response is reading.
func TestReleaseIdleMemoryKeepsTheMostRecentWithinItsFloor(t *testing.T) {
	t.Parallel()
	const size = idleBytes / 2
	store := newMetered(t, 8*size, time.Second)
	load := func(key string) Entry {
		t.Helper()
		held, err := store.Load(context.Background(), key, size, fillWith(1))
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	read := load("read")
	reading, ok := store.Open(read.ID)
	if !ok {
		t.Fatal("the read entry does not open")
	}
	cold := load("cold")
	load("warm")
	hot := load("hot")
	// Most recent first: hot, warm, cold, then read, which is being read.

	store.ReleaseIdleMemory()

	if _, ok := store.Open(cold.ID); ok {
		t.Error("the release kept the least recently used unread entry")
	}
	if content, ok := store.Open(hot.ID); !ok {
		t.Error("the release dropped the most recently used entry")
	} else {
		_ = content.Close()
	}
	// The read entry is skipped, not dropped; with hot it fills the floor.
	if held := store.Held(); held != 2*size {
		t.Errorf("held %d bytes after the release, want the read entry and the most recent (%d)", held, 2*size)
	}
	if err := reading.Close(); err != nil {
		t.Fatal(err)
	}
	if store.live != store.Held() {
		t.Errorf("allocated %d bytes, the store says it holds %d", store.live, store.Held())
	}
}
