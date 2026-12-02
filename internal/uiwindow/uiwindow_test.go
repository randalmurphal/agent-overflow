package uiwindow

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"agent-overflow/internal/windowgeom"
)

// screenPrimary is a single-monitor work area used across the placement tests.
var screenPrimary = windowgeom.Rect{X: 0, Y: 0, Width: 1920, Height: 1080}

func rects(rs ...windowgeom.Rect) []windowgeom.Rect { return rs }

// A normal window is created visible with no deferred action: at its saved
// placement, clamped on-screen, or at the centered default when there is no
// placement to restore. The options start at the default 1280x800.
func TestPrepareOptionsRestoresNormalPlacement(t *testing.T) {
	ownDisplay := windowgeom.Rect{X: 0, Y: 0, Width: 2560, Height: 1392}
	for _, tc := range []struct {
		name    string
		saved   windowgeom.Geometry
		screens []windowgeom.Rect
		// valid is the returned geometry's; at is the window's placement.
		valid    bool
		position application.WindowStartPosition
		at       windowgeom.Rect
	}{
		{"never saved", windowgeom.Geometry{X: 50, Y: 50, Width: 900, Height: 700, Valid: false}, rects(screenPrimary),
			false, application.WindowCentered, windowgeom.Rect{Width: 1280, Height: 800}},
		{"on a live screen", windowgeom.Geometry{X: 100, Y: 120, Width: 1000, Height: 740, Valid: true}, rects(screenPrimary),
			true, application.WindowXY, windowgeom.Rect{X: 100, Y: 120, Width: 1000, Height: 740}},
		// Saved hanging off its own monitor's edge, with no live screen list
		// yet: pulled flush to the saved Display's right edge.
		{"off its own edge, screens unknown", windowgeom.Geometry{X: 1541, Y: 296, Width: 1280, Height: 800, Display: ownDisplay, Valid: true}, nil,
			true, application.WindowXY, windowgeom.Rect{X: 1280, Y: 296, Width: 1280, Height: 800}},
		// No live screens AND no saved Display to clamp against: trusted as-is
		// rather than discarded.
		{"no screens or display", windowgeom.Geometry{X: 300, Y: 200, Width: 1000, Height: 740, Valid: true}, nil,
			true, application.WindowXY, windowgeom.Rect{X: 300, Y: 200, Width: 1000, Height: 740}},
		// The monitor it lived on was unplugged: screens are known and the
		// saved rect overlaps none.
		{"off every known screen", windowgeom.Geometry{X: 4000, Y: 3000, Width: 1000, Height: 740, Valid: true}, rects(screenPrimary),
			false, application.WindowCentered, windowgeom.Rect{Width: 1280, Height: 800}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := application.WebviewWindowOptions{Width: 1280, Height: 800}
			got, act := prepareOptions(&opts, tc.saved, tc.screens)

			if got.Valid != tc.valid {
				t.Fatalf("returned geometry = %+v, want valid %v", got, tc.valid)
			}
			if act.reveal() {
				t.Fatalf("actions = %+v, want none for a normal window", act)
			}
			if opts.Hidden {
				t.Fatal("opts.Hidden = true, want false for a normal window")
			}
			if placed := (windowgeom.Rect{X: opts.X, Y: opts.Y, Width: opts.Width, Height: opts.Height}); opts.InitialPosition != tc.position || placed != tc.at {
				t.Fatalf("opts placement = %v %+v, want %v %+v", opts.InitialPosition, placed, tc.position, tc.at)
			}
		})
	}
}

// A maximized or fullscreen window is created HIDDEN at its clamped NORMAL rect
// so the caller can apply the state on the right monitor and reveal it already
// maximized: no normal-size flash. The maximize-then-position start state must
// NEVER be used; it is the bug. The returned normal rect seeds the tracker for
// un-maximize.
func TestPrepareOptionsMaximizedHidesAndDefersWithoutStartState(t *testing.T) {
	ownDisplay := windowgeom.Rect{X: 0, Y: 0, Width: 2560, Height: 1392}
	maximize, fullscreen := actions{maximize: true}, actions{fullscreen: true}
	for _, tc := range []struct {
		name    string
		saved   windowgeom.Geometry
		screens []windowgeom.Rect
		act     actions
		// position and at are the window's placement; normal is the returned rect.
		position application.WindowStartPosition
		at       windowgeom.Rect
		normal   windowgeom.Rect
	}{
		{"maximized on a live screen", windowgeom.Geometry{X: 100, Y: 120, Width: 1000, Height: 740, Maximized: true, Valid: true}, rects(screenPrimary),
			maximize, application.WindowXY, windowgeom.Rect{X: 100, Y: 120, Width: 1000, Height: 740}, windowgeom.Rect{X: 100, Y: 120, Width: 1000, Height: 740}},
		// Regression: a window maximized on a monitor whose saved normal rect
		// hangs off its right edge reopened maximized fully off-screen. With no
		// live screen list (creation time), the saved Display is the clamp
		// reference.
		{"maximized off its own edge, screens unknown", windowgeom.Geometry{X: 1541, Y: 296, Width: 1280, Height: 800, Maximized: true, Display: ownDisplay, Valid: true}, nil,
			maximize, application.WindowXY, windowgeom.Rect{X: 1280, Y: 296, Width: 1280, Height: 800}, windowgeom.Rect{X: 1280, Y: 296, Width: 1280, Height: 800}},
		// No live screens AND no saved Display: the normal rect is trusted
		// as-is, and Hidden comes from the trailing reveal() check rather than
		// the off-screen branch.
		{"maximized, no screens or display", windowgeom.Geometry{X: 300, Y: 200, Width: 1000, Height: 740, Maximized: true, Valid: true}, nil,
			maximize, application.WindowXY, windowgeom.Rect{X: 300, Y: 200, Width: 1000, Height: 740}, windowgeom.Rect{X: 300, Y: 200, Width: 1000, Height: 740}},
		// The Tracker persists a zero normal rect when the first observed
		// event is a maximize. It still opens maximized, centered at the
		// caller's default size; the start state fills a screen on its own.
		{"maximized without a normal rect, display fallback", windowgeom.Geometry{Maximized: true, Display: ownDisplay, Valid: true}, nil,
			maximize, application.WindowCentered, windowgeom.Rect{Width: 1280, Height: 800}, windowgeom.Rect{}},
		{"maximized without a normal rect, live screens", windowgeom.Geometry{Maximized: true, Display: ownDisplay, Valid: true}, rects(ownDisplay),
			maximize, application.WindowCentered, windowgeom.Rect{Width: 1280, Height: 800}, windowgeom.Rect{}},
		{"fullscreen", windowgeom.Geometry{X: 100, Y: 120, Width: 1000, Height: 740, Fullscreen: true, Valid: true}, rects(screenPrimary),
			fullscreen, application.WindowXY, windowgeom.Rect{X: 100, Y: 120, Width: 1000, Height: 740}, windowgeom.Rect{X: 100, Y: 120, Width: 1000, Height: 740}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := application.WebviewWindowOptions{Width: 1280, Height: 800}
			got, act := prepareOptions(&opts, tc.saved, tc.screens)

			if act != tc.act {
				t.Fatalf("actions = %+v, want %+v", act, tc.act)
			}
			if !opts.Hidden {
				t.Fatal("opts.Hidden = false, want true for a deferred state")
			}
			if opts.StartState != application.WindowStateNormal {
				t.Fatalf("opts.StartState = %v, want WindowStateNormal (deferred, not a start state)", opts.StartState)
			}
			if placed := (windowgeom.Rect{X: opts.X, Y: opts.Y, Width: opts.Width, Height: opts.Height}); opts.InitialPosition != tc.position || placed != tc.at {
				t.Fatalf("opts placement = %v %+v, want %v %+v", opts.InitialPosition, placed, tc.position, tc.at)
			}
			normal := windowgeom.Rect{X: got.X, Y: got.Y, Width: got.Width, Height: got.Height}
			if normal != tc.normal || got.Maximized != tc.saved.Maximized || got.Fullscreen != tc.saved.Fullscreen || !got.Valid {
				t.Fatalf("returned geometry = %+v, want normal rect %+v with the saved state, valid", got, tc.normal)
			}
		})
	}
}

// TestDeliverPageTicketToleratesAnAbsentWindow: the ticket delivery is
// wired from an ApplicationStarted handler, which is exactly the boot
// path where a window or a backend may not exist yet. Neither is worth a
// panic on a path whose failure mode is already "the page waits and
// retries".
func TestDeliverPageTicketToleratesAnAbsentWindow(t *testing.T) {
	stop := DeliverPageTicket(nil, func() (string, error) { return "ticket", nil })
	if stop == nil {
		t.Fatal("DeliverPageTicket returned no unsubscribe func")
	}
	stop()

	stop = DeliverPageTicket(&application.WebviewWindow{}, nil)
	if stop == nil {
		t.Fatal("DeliverPageTicket returned no unsubscribe func for a nil mint")
	}
	stop()
}

// A window without a sink shows the saved placement without owning it: it
// subscribes to none of the window's events and its flush writes nothing.
func TestTrackWithoutASinkOwnsNothing(t *testing.T) {
	flush := Track(nil, windowgeom.Geometry{X: 10, Y: 10, Width: 900, Height: 700, Valid: true}, nil)
	flush()
	flush()
}

func TestSampleCoalescerCollapsesContinuousEventsAndCancelsOnStop(t *testing.T) {
	var samples atomic.Int32
	recorded := make(chan windowgeom.Sample, 4)
	c := newSampleCoalescer(25*time.Millisecond, func() (windowgeom.Sample, bool) {
		n := int(samples.Add(1))
		return windowgeom.Sample{Bounds: windowgeom.Rect{Width: 800 + n, Height: 600}}, true
	}, func(s windowgeom.Sample) {
		recorded <- s
	})

	// Rapid burst of continuous resize/move events collapses to one sample call.
	for range 20 {
		c.Schedule()
	}
	select {
	case got := <-recorded:
		if got.Bounds.Width != 801 {
			t.Fatalf("recorded width = %d, want 801", got.Bounds.Width)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalesced sample")
	}
	if got := samples.Load(); got != 1 {
		t.Fatalf("sample count = %d, want 1", got)
	}

	// Stop cancels any pending continuous sample without querying the window.
	c.Schedule()
	c.Stop()
	c.mu.Lock()
	timerArmed := c.timer != nil
	c.mu.Unlock()
	if timerArmed {
		t.Fatal("timer remained armed after Stop")
	}
	if got := samples.Load(); got != 1 {
		t.Fatalf("sample count after Stop = %d, want 1", got)
	}
}

type sampleRecorder struct {
	mu      sync.Mutex
	samples []windowgeom.Sample
}

func (r *sampleRecorder) record(s windowgeom.Sample) {
	r.mu.Lock()
	r.samples = append(r.samples, s)
	r.mu.Unlock()
}

func (r *sampleRecorder) snapshot() []windowgeom.Sample {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]windowgeom.Sample, len(r.samples))
	copy(out, r.samples)
	return out
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitNotSampling(t *testing.T, c *sampleCoalescer) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		c.mu.Lock()
		sampling := c.sampling
		c.mu.Unlock()
		if !sampling {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for in-flight sample callback to finish")
		}
		runtime.Gosched()
	}
}

func TestSampleCoalescerCloseCaptureHandlesUnnotifiedResizeMaximizedAndVeto(t *testing.T) {
	var rec sampleRecorder
	c := newSampleCoalescer(5*time.Second, func() (windowgeom.Sample, bool) {
		return windowgeom.Sample{Bounds: windowgeom.Rect{X: 100, Y: 200, Width: 1280, Height: 900}}, true
	}, rec.record)
	t.Cleanup(c.Stop)

	// Closing with changed native bounds BEFORE any Schedule() notification
	// arrives (e.g., within GTK4's 50ms native resize debounce) must still
	// capture the live normal placement on exit.
	c.CaptureOnClose()

	if got := rec.snapshot(); len(got) != 1 || got[0].Bounds.Width != 1280 || got[0].Bounds.Height != 900 {
		t.Fatalf("recorded = %+v, want single 1280x900 sample", got)
	}

	// If close is vetoed (Stop not called), subsequent moves continue tracking.
	c.RecordNow()
	if got := rec.snapshot(); len(got) != 2 {
		t.Fatalf("recorded after vetoed close = %d, want 2 (tracking must stay live)", len(got))
	}

	// Closing a maximized/fullscreen window must NOT overwrite saved
	// maximized/fullscreen state.
	var rec2 sampleRecorder
	c2 := newSampleCoalescer(5*time.Second, func() (windowgeom.Sample, bool) {
		return windowgeom.Sample{Bounds: windowgeom.Rect{Width: 1920, Height: 1080}, Maximized: true}, true
	}, rec2.record)
	t.Cleanup(c2.Stop)
	c2.Schedule()
	c2.CaptureOnClose()
	if got := rec2.snapshot(); len(got) != 0 {
		t.Fatalf("closing maximized decomposition recorded %+v, want none", got)
	}
}

func TestBuildWindowSnapshotRejectsDestroyedSentinel(t *testing.T) {
	// Zero bounds + all state flags false is Wails' destroyed/uninitialized
	// sentinel and must be rejected so it cannot overwrite saved state.
	if _, ok := buildWindowSnapshot(application.Rect{}, false, false, false, screenPrimary); ok {
		t.Fatal("buildWindowSnapshot accepted zero destroyed sentinel, want ok=false")
	}
	// A minimized or maximized window with zero bounds is still a real state.
	if s, ok := buildWindowSnapshot(application.Rect{}, false, false, true, screenPrimary); !ok || !s.Minimized {
		t.Fatalf("minimized snapshot = (%+v, %v), want ok=true Minimized=true", s, ok)
	}
	if s, ok := buildWindowSnapshot(application.Rect{X: 10, Y: 20, Width: 1000, Height: 700}, false, false, false, screenPrimary); !ok || s.Bounds.Width != 1000 || s.Bounds.Height != 700 {
		t.Fatalf("normal snapshot = (%+v, %v), want ok=true 1000x700", s, ok)
	}
}

func TestSampleCoalescerCloseWhileSampleBlockedCapturesLatestPlacement(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(c *sampleCoalescer, done chan struct{})
	}{
		{"scheduled read in flight", func(c *sampleCoalescer, done chan struct{}) {
			c.Schedule()
			close(done)
		}},
		{"discrete read in flight", func(c *sampleCoalescer, done chan struct{}) {
			go func() {
				c.RecordNow()
				close(done)
			}()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			discreteDone := make(chan struct{})
			var call atomic.Int32
			var rec sampleRecorder
			c := newSampleCoalescer(5*time.Millisecond, func() (windowgeom.Sample, bool) {
				if call.Add(1) == 1 {
					entered <- struct{}{}
					<-release
					return windowgeom.Sample{Bounds: windowgeom.Rect{X: 10, Y: 10, Width: 900, Height: 700}}, true
				}
				return windowgeom.Sample{Bounds: windowgeom.Rect{X: 50, Y: 60, Width: 1440, Height: 900}}, true
			}, rec.record)

			tc.start(c, discreteDone)
			waitSignal(t, entered, "in-flight sample to begin")

			// WindowClosing hook captures synchronously while the earlier read is
			// still blocked in sample(), then the non-cancelled close listener
			// calls Stop().
			c.CaptureOnClose()
			c.Stop()
			close(release)

			waitSignal(t, discreteDone, "discrete sample goroutine to finish")
			waitNotSampling(t, c)

			if got := rec.snapshot(); len(got) != 1 || got[0].Bounds.Width != 1440 || got[0].Bounds.Height != 900 {
				t.Fatalf("recorded = %+v, want only close-captured 1440x900 sample", got)
			}
		})
	}
}

func TestSampleCoalescerSupersededTimerSampleCannotOverwriteDiscreteSample(t *testing.T) {
	timerSampling := make(chan struct{}, 1)
	releaseTimer := make(chan struct{})
	var call atomic.Int32
	var rec sampleRecorder

	c := newSampleCoalescer(5*time.Millisecond, func() (windowgeom.Sample, bool) {
		if call.Add(1) == 1 {
			timerSampling <- struct{}{}
			<-releaseTimer
			return windowgeom.Sample{Bounds: windowgeom.Rect{Width: 900, Height: 700}}, true
		}
		return windowgeom.Sample{Bounds: windowgeom.Rect{Width: 1920, Height: 1080}, Maximized: true}, true
	}, rec.record)
	t.Cleanup(c.Stop)

	c.Schedule()
	waitSignal(t, timerSampling, "scheduled sample to begin")

	// Discrete maximize runs while the older timer sample is blocked inside sample().
	c.RecordNow()
	close(releaseTimer)
	waitNotSampling(t, c)

	if got := rec.snapshot(); len(got) != 1 || !got[0].Maximized {
		t.Fatalf("recorded = %+v, want only the newer maximized discrete sample", got)
	}
}

func TestSampleCoalescerScheduleDuringCloseCaptureDoesNotDiscardFinalBounds(t *testing.T) {
	closeEntered := make(chan struct{}, 1)
	releaseClose := make(chan struct{})
	var rec sampleRecorder
	c := newSampleCoalescer(50*time.Millisecond, func() (windowgeom.Sample, bool) {
		select {
		case closeEntered <- struct{}{}:
		default:
		}
		<-releaseClose
		return windowgeom.Sample{Bounds: windowgeom.Rect{X: 120, Y: 140, Width: 1360, Height: 880}}, true
	}, rec.record)

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		c.CaptureOnClose()
	}()
	waitSignal(t, closeEntered, "CaptureOnClose to enter sample()")

	// A delayed resize callback arriving while CaptureOnClose is reading the
	// window arms a timer; that must not invalidate CaptureOnClose's snapshot.
	c.Schedule()
	close(releaseClose)
	waitSignal(t, closeDone, "CaptureOnClose to return")
	c.Stop()

	if got := rec.snapshot(); len(got) != 1 || got[0].Bounds.Width != 1360 || got[0].Bounds.Height != 880 {
		t.Fatalf("recorded = %+v, want final 1360x880 bounds recorded", got)
	}
}

func TestSampleCoalescerBlockedRecordNowDuringCloseCapturePreservesFinalBounds(t *testing.T) {
	t.Run("blocked discrete read does not discard close snapshot before Stop", func(t *testing.T) {
		closeEntered := make(chan struct{}, 1)
		releaseClose := make(chan struct{})
		discreteEntered := make(chan struct{}, 1)
		releaseDiscrete := make(chan struct{})
		var call atomic.Int32
		var rec sampleRecorder
		c := newSampleCoalescer(50*time.Millisecond, func() (windowgeom.Sample, bool) {
			if call.Add(1) == 1 {
				closeEntered <- struct{}{}
				<-releaseClose
				return windowgeom.Sample{Bounds: windowgeom.Rect{X: 80, Y: 90, Width: 1420, Height: 920}}, true
			}
			discreteEntered <- struct{}{}
			<-releaseDiscrete
			return windowgeom.Sample{Bounds: windowgeom.Rect{X: 80, Y: 90, Width: 1420, Height: 920}}, true
		}, rec.record)

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			c.CaptureOnClose()
		}()
		waitSignal(t, closeEntered, "CaptureOnClose to enter sample()")

		// A Windows WindowEndResize callback enters RecordNow and blocks inside
		// its native window read while CaptureOnClose is reading the window.
		discreteDone := make(chan struct{})
		go func() {
			defer close(discreteDone)
			c.RecordNow()
		}()
		waitSignal(t, discreteEntered, "RecordNow to enter sample()")

		// CaptureOnClose finishes first and must record because RecordNow has
		// not recorded a newer observation; then the close listener calls Stop
		// before RecordNow unblocks.
		close(releaseClose)
		waitSignal(t, closeDone, "CaptureOnClose to return")
		c.Stop()
		close(releaseDiscrete)
		waitSignal(t, discreteDone, "RecordNow to return")

		if got := rec.snapshot(); len(got) != 1 || got[0].Bounds.Width != 1420 || got[0].Bounds.Height != 920 {
			t.Fatalf("recorded = %+v, want close-captured 1420x920 sample preserved", got)
		}
	})

	t.Run("close snapshot yields when a newer discrete observation already recorded", func(t *testing.T) {
		closeEntered := make(chan struct{}, 1)
		releaseClose := make(chan struct{})
		var call atomic.Int32
		var rec sampleRecorder
		c := newSampleCoalescer(50*time.Millisecond, func() (windowgeom.Sample, bool) {
			if call.Add(1) == 1 {
				closeEntered <- struct{}{}
				<-releaseClose
				return windowgeom.Sample{Bounds: windowgeom.Rect{X: 10, Y: 20, Width: 1100, Height: 700}}, true
			}
			return windowgeom.Sample{Bounds: windowgeom.Rect{Width: 1920, Height: 1080}, Maximized: true}, true
		}, rec.record)
		t.Cleanup(c.Stop)

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			c.CaptureOnClose()
		}()
		waitSignal(t, closeEntered, "CaptureOnClose to enter sample()")

		// Newer discrete observation completes and records Maximized first.
		c.RecordNow()
		close(releaseClose)
		waitSignal(t, closeDone, "CaptureOnClose to return")

		if got := rec.snapshot(); len(got) != 1 || !got[0].Maximized {
			t.Fatalf("recorded = %+v, want only the newer already-recorded Maximized sample", got)
		}
	})
}
