package uiwindow

import (
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"agent-overflow/internal/windowgeom"
)

// saveDebounce is how long the tracker waits after the last window event
// before persisting. Move/resize events fire continuously during a drag; the
// settings/state file is rewritten atomically per save, so a debounce keeps
// that to roughly one write per gesture instead of one per pixel.
const saveDebounce = 500 * time.Millisecond

// sampleDebounce coalesces high-frequency move/resize events before querying
// live window bounds on the UI thread.
const sampleDebounce = 120 * time.Millisecond

// continuousGeometryEvents fire at pixel/display cadence during a live drag.
var continuousGeometryEvents = []events.WindowEventType{
	events.Common.WindowDidMove,
	events.Common.WindowDidResize,
}

// discreteGeometryEvents represent explicit state transitions sampled immediately.
var discreteGeometryEvents = []events.WindowEventType{
	events.Common.WindowMaximise,
	events.Common.WindowUnMaximise,
	events.Common.WindowFullscreen,
	events.Common.WindowUnFullscreen,
	events.Windows.WindowEndMove,
	events.Windows.WindowEndResize,
}

// actions is what RestoreAndTrack must do to the live window after creating it,
// beyond the position/size already written into the creation options. At most
// one of maximize/fullscreen is set (a window can't be both); fullscreen wins.
type actions struct {
	maximize   bool
	fullscreen bool
}

// reveal reports whether the window was created hidden and therefore needs an
// explicit Show after the deferred maximize/fullscreen.
func (a actions) reveal() bool { return a.maximize || a.fullscreen }

// prepareOptions writes saved into the window-creation options and returns the
// placement to seed Track plus the deferred actions RestoreAndTrack applies once
// the window is live. It is pure (no window, no Wails calls beyond the options
// struct) so the placement decisions stay unit-testable.
//
// The maximize/fullscreen case is the crux. Wails (alpha) maximizes at creation
// *before* it applies X/Y, which drags the monitor-sized window off-screen — and
// there is no creation-option ordering that positions first. So instead of a
// maximized start state we:
//
//   - create the window HIDDEN at the clamped *normal* rect (on the correct
//     monitor), and
//   - report maximize/fullscreen back to the caller, which maximizes the live
//     window (it lands on whatever monitor it currently occupies — the one we
//     positioned it on) and only then reveals it.
//
// The window is never visible at normal size, so there's no expand/flash, and it
// maximizes on the monitor it was saved on rather than always the primary.
//
// screens is the live screen layout (empty when not yet enumerable); the saved
// Display is the fallback reference so an off-its-own-edge rect is still pulled
// on-screen.
func prepareOptions(opts *application.WebviewWindowOptions, saved windowgeom.Geometry, screens []windowgeom.Rect) (windowgeom.Geometry, actions) {
	if !saved.Valid {
		return windowgeom.Geometry{}, actions{}
	}

	// fullscreen wins over maximize; they're never both meaningfully set.
	act := actions{fullscreen: saved.Fullscreen, maximize: saved.Maximized && !saved.Fullscreen}

	if len(screens) == 0 && saved.Display.Width > 0 && saved.Display.Height > 0 {
		screens = []windowgeom.Rect{{
			X: saved.Display.X, Y: saved.Display.Y,
			Width: saved.Display.Width, Height: saved.Display.Height,
		}}
	}

	g, ok := saved.Clamp(screens)
	if !ok {
		switch {
		case len(screens) == 0:
			// No screens and no saved Display to validate against: trust the
			// saved rect as-is. The OS keeps new windows on-screen and tracking
			// re-validates on the first move.
			g = saved
		case act.reveal():
			// Off every known screen, or no normal size recorded yet. Create
			// hidden with no position so it centers on the primary, then the
			// caller maximizes/fullscreens there — the start state survives even
			// without a usable normal rect.
			opts.Hidden = true
			return windowgeom.Geometry{
				Maximized:  saved.Maximized,
				Fullscreen: saved.Fullscreen,
				Display:    saved.Display,
				Valid:      true,
			}, act
		default:
			// Normal window off every known screen → centered default.
			return windowgeom.Geometry{}, actions{}
		}
	}

	// Restore size. After a successful Clamp these are always > 0; the guards
	// only matter on the trust-as-is fall-through above, where g is the
	// unclamped saved rect and may be zero-sized.
	if g.Width > 0 {
		opts.Width = g.Width
	}
	if g.Height > 0 {
		opts.Height = g.Height
	}
	// Position the (normal-rect) window on the correct monitor. For the
	// maximize/fullscreen case we also hide it so the deferred state change is
	// the first thing the user sees.
	if g.Width > 0 && g.Height > 0 {
		opts.InitialPosition = application.WindowXY
		opts.X = g.X
		opts.Y = g.Y
	}
	if act.reveal() {
		opts.Hidden = true
	}
	return g, act
}

// RestoreAndTrack creates the application window with the saved placement
// restored, reveals it (already maximized/fullscreen when that was the saved
// mode, on the monitor it was saved on — no normal-size flash), and wires
// geometry tracking. It returns the window and the tracker's flush func.
//
// It MUST be called from an ApplicationStarted handler (app.running == true):
// only then does NewWithOptions materialize the window synchronously, so the
// subsequent Maximise/Fullscreen/Show act on a live impl instead of silently
// degrading to the buggy maximize-then-position start state. The deferred window
// calls self-dispatch to the main thread, so calling them from the event
// goroutine is safe.
func RestoreAndTrack(app *application.App, base application.WebviewWindowOptions, saved windowgeom.Geometry, sink func(windowgeom.Geometry)) (*application.WebviewWindow, func()) {
	restored, act := prepareOptions(&base, saved, screenRects(app.Screen.GetAll()))

	window := New(app, base)

	// Maximize/fullscreen the now-live window. It currently sits at the normal
	// rect we positioned it on, so it lands on the correct monitor; then reveal
	// it so the maximized/fullscreen state is the first thing painted.
	switch {
	case act.fullscreen:
		window.Fullscreen()
	case act.maximize:
		window.Maximise()
	}
	if act.reveal() {
		window.Show()
	}

	return window, Track(window, restored, sink)
}

// sampleCoalescer throttles continuous move/resize notifications before calling
// sample(), while discrete transitions run immediately and supersede any older
// in-flight sample. On WindowClosing, CaptureOnClose runs from a synchronous
// hook before Wails tears down the window so a final resize (even before its
// first move/resize notification arrives) or in-flight read is captured without
// stopping tracking on vetoed closes; Stop runs from the non-cancelled
// WindowClosing listener and shutdown backstop without querying a destroying
// window.
type sampleCoalescer struct {
	mu              sync.Mutex
	delay           time.Duration
	sample          func() (windowgeom.Sample, bool)
	record          func(windowgeom.Sample)
	timer           *time.Timer
	timerGen        uint64
	nextSeq         uint64
	lastRecordedSeq uint64
	dirty           bool
	sampling        bool
	stopped         bool
}

func newSampleCoalescer(delay time.Duration, sample func() (windowgeom.Sample, bool), record func(windowgeom.Sample)) *sampleCoalescer {
	return &sampleCoalescer{delay: delay, sample: sample, record: record}
}

func (c *sampleCoalescer) Schedule() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	c.dirty = true
	if c.timer == nil && !c.sampling {
		c.armLocked()
	}
}

func (c *sampleCoalescer) armLocked() {
	c.timerGen++
	gen := c.timerGen
	c.timer = time.AfterFunc(c.delay, func() {
		c.runScheduled(gen)
	})
}

func (c *sampleCoalescer) runScheduled(gen uint64) {
	c.mu.Lock()
	if c.stopped || c.timerGen != gen || !c.dirty {
		c.mu.Unlock()
		return
	}
	c.timer = nil
	c.dirty = false
	c.sampling = true
	c.nextSeq++
	seq := c.nextSeq
	c.mu.Unlock()

	s, ok := c.sample()

	c.mu.Lock()
	c.sampling = false
	if !c.stopped && ok && c.timerGen == gen && seq > c.lastRecordedSeq {
		c.lastRecordedSeq = seq
		c.record(s)
	}
	if !c.stopped && c.dirty && c.timer == nil {
		c.armLocked()
	}
	c.mu.Unlock()
}

func (c *sampleCoalescer) cancelTimerLocked() {
	c.timerGen++
	c.dirty = false
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

func (c *sampleCoalescer) RecordNow() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.cancelTimerLocked()
	c.nextSeq++
	seq := c.nextSeq
	c.mu.Unlock()

	s, ok := c.sample()

	c.mu.Lock()
	if !c.stopped && ok && seq > c.lastRecordedSeq {
		c.lastRecordedSeq = seq
		c.record(s)
	}
	if !c.stopped && c.dirty && c.timer == nil && !c.sampling {
		c.armLocked()
	}
	c.mu.Unlock()
}

// CaptureOnClose takes one unconditional live snapshot before window
// destruction so a final resize (including a platform-debounced GTK resize
// that has not yet delivered its first move/resize event) or an in-flight read
// is not lost on exit. It leaves the coalescer running so a vetoed close keeps
// tracking alive. Only normal (non-minimized, non-maximized, non-fullscreen)
// non-empty bounds are recorded here so a closing fullscreen window on Windows
// (which decomposes into maximized before WM_CLOSE) cannot corrupt its
// persisted fullscreen flag.
func (c *sampleCoalescer) CaptureOnClose() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.cancelTimerLocked()
	c.nextSeq++
	seq := c.nextSeq
	c.mu.Unlock()

	s, ok := c.sample()
	if !ok || s.Minimized || s.Maximized || s.Fullscreen || s.Bounds.Width <= 0 || s.Bounds.Height <= 0 {
		return
	}

	c.mu.Lock()
	if !c.stopped && seq > c.lastRecordedSeq {
		c.lastRecordedSeq = seq
		c.cancelTimerLocked()
		c.record(s)
	}
	c.mu.Unlock()
}

func (c *sampleCoalescer) Stop() {
	c.mu.Lock()
	c.stopped = true
	c.cancelTimerLocked()
	c.mu.Unlock()
}

// Track wires w's geometry-affecting events to a debounced persistence sink and
// returns a flush function. restored is the placement the window opened with so
// the first maximize/fullscreen event preserves a real normal rect.
//
// The returned flush persists the latest geometry immediately and stops
// tracking; it is also wired to WindowClosing. Callers should additionally call
// it once after the app loop returns as a backstop; it uses the in-memory
// latest, so it is safe even after the window is destroyed.
//
// A nil sink tracks nothing and its flush does nothing: the window shows the
// saved placement without owning it, as an update's progress window does, so
// the placement file keeps one writer.
func Track(w *application.WebviewWindow, restored windowgeom.Geometry, sink func(windowgeom.Geometry)) func() {
	if sink == nil {
		return func() {}
	}
	tr := windowgeom.NewTracker(saveDebounce, sink, restored)
	coalescer := newSampleCoalescer(sampleDebounce, func() (windowgeom.Sample, bool) { return sampleWindow(w) }, tr.Record)
	onContinuous := func(*application.WindowEvent) { coalescer.Schedule() }
	for _, et := range continuousGeometryEvents {
		w.OnWindowEvent(et, onContinuous)
	}
	onDiscrete := func(*application.WindowEvent) { coalescer.RecordNow() }
	for _, et := range discreteGeometryEvents {
		w.OnWindowEvent(et, onDiscrete)
	}
	flush := func() {
		coalescer.Stop()
		tr.Flush()
	}
	// Run before Wails' WindowClosing destroy listener starts so any pending
	// normal placement is sampled against a live window, while vetoed closes
	// leave tracking intact.
	w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if e != nil && e.IsCancelled() {
			return
		}
		coalescer.CaptureOnClose()
	})
	// Only runs when WindowClosing was not cancelled; flushes cached in-memory
	// state without touching the destroying window.
	w.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
		flush()
	})
	return flush
}

func buildWindowSnapshot(b application.Rect, max, fs, min bool, display windowgeom.Rect) (windowgeom.Sample, bool) {
	// Wails returns zero bounds and false flags once a window is destroyed
	// or before its native impl exists; reject that sentinel snapshot so
	// it cannot clear persisted maximized/fullscreen flags.
	if b.Width <= 0 && b.Height <= 0 && !max && !fs && !min {
		return windowgeom.Sample{}, false
	}
	return windowgeom.Sample{
		Bounds:     windowgeom.Rect{X: b.X, Y: b.Y, Width: b.Width, Height: b.Height},
		Maximized:  max,
		Fullscreen: fs,
		Minimized:  min,
		Display:    display,
	}, true
}

func sampleWindow(w *application.WebviewWindow) (windowgeom.Sample, bool) {
	type snapshot struct {
		sample windowgeom.Sample
		ok     bool
	}
	got := application.InvokeSyncWithResult(func() snapshot {
		b := w.Bounds()
		max := w.IsMaximised()
		fs := w.IsFullscreen()
		min := w.IsMinimised()
		sample, ok := buildWindowSnapshot(b, max, fs, min, workArea(w))
		return snapshot{sample: sample, ok: ok}
	})
	return got.sample, got.ok
}

func workArea(w *application.WebviewWindow) windowgeom.Rect {
	s, err := w.GetScreen()
	if err != nil || s == nil {
		return windowgeom.Rect{}
	}
	return rect(s.WorkArea)
}

func screenRects(screens []*application.Screen) []windowgeom.Rect {
	out := make([]windowgeom.Rect, 0, len(screens))
	for _, s := range screens {
		if s == nil || s.WorkArea.Width <= 0 || s.WorkArea.Height <= 0 {
			continue
		}
		out = append(out, rect(s.WorkArea))
	}
	return out
}

func rect(r application.Rect) windowgeom.Rect {
	return windowgeom.Rect{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
}
