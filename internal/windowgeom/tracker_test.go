package windowgeom

import (
	"sync"
	"testing"
	"time"
)

// neverFires is a debounce long enough that the timer never fires during a
// test; delivery is forced via Flush, which calls the sink synchronously.
const neverFires = time.Hour

func TestTrackerFlushPersistsSeededSample(t *testing.T) {
	var got Geometry
	tr := NewTracker(neverFires, func(g Geometry) { got = g }, Geometry{})

	tr.Record(Sample{Bounds: Rect{X: 50, Y: 60, Width: 800, Height: 600}, Display: primary})
	tr.Flush()

	if !got.Valid {
		t.Fatal("sink geometry not valid")
	}
	if got.X != 50 || got.Y != 60 || got.Width != 800 || got.Height != 600 {
		t.Fatalf("sink geometry = %+v, want 50,60,800,600", got)
	}
}

func TestTrackerIgnoresMinimizedSamples(t *testing.T) {
	calls := 0
	tr := NewTracker(neverFires, func(Geometry) { calls++ }, Geometry{})

	tr.Record(Sample{Bounds: Rect{X: -32000, Y: -32000, Width: 160, Height: 28}, Minimized: true})
	tr.Flush()

	if calls != 0 {
		t.Fatalf("sink called %d times, want 0 (minimized samples dropped, nothing else recorded)", calls)
	}
}

func TestTrackerKeepsNormalRectWhileMaximized(t *testing.T) {
	initial := Geometry{X: 100, Y: 120, Width: 900, Height: 700, Display: primary, Valid: true}
	var got Geometry
	tr := NewTracker(neverFires, func(g Geometry) { got = g }, initial)

	// User maximizes: the event reports the maximized bounds.
	tr.Record(Sample{Bounds: Rect{X: 0, Y: 0, Width: 1920, Height: 1080}, Maximized: true, Display: primary})
	tr.Flush()

	if !got.Maximized {
		t.Fatal("got.Maximized = false, want true")
	}
	if got.X != 100 || got.Y != 120 || got.Width != 900 || got.Height != 700 {
		t.Fatalf("normal rect = %+v, want preserved 100,120,900,700 (not the maximized bounds)", got)
	}
}

func TestTrackerMaximizedSampleUpdatesDisplay(t *testing.T) {
	// Regression: move-to-other-screen + maximize/fullscreen in one fast
	// gesture. Samples are read from the live window at handler-run time, so
	// every sample from the gesture can already report maximized — the normal
	// rect stays frozen (correct), but the Display must follow the window, or
	// restore reopens on the old monitor.
	initial := Geometry{X: 100, Y: 120, Width: 900, Height: 700, Display: primary, Valid: true}
	var got Geometry
	tr := NewTracker(neverFires, func(g Geometry) { got = g }, initial)

	tr.Record(Sample{Bounds: Rect{X: 1920, Y: 0, Width: 1920, Height: 1080}, Maximized: true, Display: secondary})
	tr.Flush()

	if !got.Maximized {
		t.Fatal("got.Maximized = false, want true")
	}
	if got.Display != secondary {
		t.Fatalf("got.Display = %+v, want %+v (screen tracked through maximized sample)", got.Display, secondary)
	}
	if got.X != 100 || got.Y != 120 || got.Width != 900 || got.Height != 700 {
		t.Fatalf("normal rect = %+v, want preserved 100,120,900,700", got)
	}
}

func TestTrackerEmptyDisplaySampleKeepsLastDisplay(t *testing.T) {
	// GetScreen can fail at the GUI boundary (Sample.Display zero); that must
	// not wipe the last known screen.
	initial := Geometry{X: 100, Y: 120, Width: 900, Height: 700, Display: secondary, Valid: true}
	var got Geometry
	tr := NewTracker(neverFires, func(g Geometry) { got = g }, initial)

	tr.Record(Sample{Bounds: Rect{X: 1920, Y: 0, Width: 1920, Height: 1080}, Fullscreen: true})
	tr.Flush()

	if !got.Fullscreen {
		t.Fatal("got.Fullscreen = false, want true")
	}
	if got.Display != secondary {
		t.Fatalf("got.Display = %+v, want %+v (empty sample display ignored)", got.Display, secondary)
	}
}

func TestTrackerMaximizedFirstSampleDoesNotSeedNormalRect(t *testing.T) {
	// First observation (nothing restored) is itself maximized: the maximized
	// bounds must NOT become the normal rect, otherwise un-maximize would
	// restore a monitor-sized window. The flag is recorded; the rect stays zero
	// until a real normal sample arrives.
	var got Geometry
	tr := NewTracker(neverFires, func(g Geometry) { got = g }, Geometry{})

	tr.Record(Sample{Bounds: Rect{X: 0, Y: 0, Width: 1920, Height: 1080}, Maximized: true, Display: primary})
	tr.Flush()

	if !got.Valid || !got.Maximized {
		t.Fatalf("got = %+v, want valid + maximized", got)
	}
	if got.Width != 0 || got.Height != 0 || got.X != 0 || got.Y != 0 {
		t.Fatalf("normal rect = %+v, want zero (maximized bounds not seeded as normal rect)", got)
	}
	if got.Display != primary {
		t.Fatalf("got.Display = %+v, want %+v", got.Display, primary)
	}
}

func TestTrackerFlushNoOpsWhenEmpty(t *testing.T) {
	calls := 0
	tr := NewTracker(neverFires, func(Geometry) { calls++ }, Geometry{})
	tr.Flush()
	if calls != 0 {
		t.Fatalf("sink called %d times on empty tracker, want 0", calls)
	}
}

func TestTrackerStopsRecordingAfterFlush(t *testing.T) {
	calls := 0
	tr := NewTracker(neverFires, func(Geometry) { calls++ }, Geometry{})
	tr.Record(Sample{Bounds: Rect{X: 0, Y: 0, Width: 800, Height: 600}})
	tr.Flush() // 1 delivery
	tr.Record(Sample{Bounds: Rect{X: 10, Y: 10, Width: 800, Height: 600}})
	tr.Flush() // must not deliver again
	if calls != 1 {
		t.Fatalf("sink called %d times, want 1 (post-Flush records ignored)", calls)
	}
}

func TestTrackerDebouncesBurstIntoOneWrite(t *testing.T) {
	delivered := make(chan Geometry, 8)
	tr := NewTracker(20*time.Millisecond, func(g Geometry) { delivered <- g }, Geometry{})

	// A burst of moves within the debounce window should collapse to one write.
	for i := 0; i < 5; i++ {
		tr.Record(Sample{Bounds: Rect{X: i, Y: i, Width: 800, Height: 600}})
	}

	select {
	case got := <-delivered:
		if got.X != 4 || got.Y != 4 {
			t.Fatalf("delivered geometry = %d,%d, want last sample 4,4", got.X, got.Y)
		}
	case <-time.After(time.Second):
		t.Fatal("no write delivered within timeout")
	}

	select {
	case extra := <-delivered:
		t.Fatalf("second write delivered (%+v), want burst coalesced to one", extra)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestTrackerFlushWaitsForInFlightTimerWriteSoOlderWriteCannotOverwrite(t *testing.T) {
	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	var (
		mu      sync.Mutex
		written []Geometry
	)
	tr := NewTracker(5*time.Millisecond, func(g Geometry) {
		if g.X == 10 {
			firstEntered <- struct{}{}
			<-releaseFirst
		}
		mu.Lock()
		written = append(written, g)
		mu.Unlock()
	}, Geometry{})

	tr.Record(Sample{Bounds: Rect{X: 10, Y: 10, Width: 800, Height: 600}})
	select {
	case <-firstEntered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for debounced timer write to enter sink")
	}

	// Newer geometry arrives and Flush runs while the older timer write is still
	// inside sink; Flush must serialize behind the older write and persist last.
	tr.Record(Sample{Bounds: Rect{X: 99, Y: 88, Width: 1200, Height: 900}})
	flushDone := make(chan struct{})
	go func() {
		tr.Flush()
		close(flushDone)
	}()

	select {
	case <-flushDone:
		t.Fatal("Flush returned while older debounced sink write was still active")
	case <-time.After(25 * time.Millisecond):
	}

	close(releaseFirst)
	select {
	case <-flushDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Flush to complete after releasing older write")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(written) < 2 {
		t.Fatalf("writes = %+v, want at least 2 serialized writes", written)
	}
	if written[0].X != 10 {
		t.Fatalf("first write = %+v, want older X=10 first", written[0])
	}
	last := written[len(written)-1]
	if last.X != 99 || last.Y != 88 {
		t.Fatalf("final write = %+v (all=%+v), want latest X=99,Y=88 last", last, written)
	}
	// Once the newer write lands, no older write may follow it.
	seenNewer := false
	for _, g := range written {
		if g.X == 99 && g.Y == 88 {
			seenNewer = true
		} else if seenNewer {
			t.Fatalf("stale write %+v followed newer write in %+v", g, written)
		}
	}
}
