package uiwindow

import (
	"sync"
	"time"
)

// TrimActions is the native window surface driven by TrimController.
type TrimActions interface {
	SuspendWebview()
	ResumeWebview()
	SetMemoryUsageTargetLevel(low bool) error
	IsFocused() bool
	IsMinimised() bool
}

type memTargetState uint8

const (
	memTargetNormal memTargetState = iota
	memTargetLow
	// memTargetUnknown records that SuspendWebview ran while at LOW: a
	// successful Resume resets native WebView2 back to NORMAL, while a declined
	// TrySuspend leaves it at LOW. Both focused (NORMAL) and unfocused (LOW)
	// transitions must explicitly reconcile native state out of Unknown.
	memTargetUnknown
)

// TrimController coordinates WebView2's two window-lifecycle memory trim
// mechanisms on Windows:
//
//   - Minimised: after suspendDelay, hides and calls TrySuspend (releases most
//     renderer and compositor memory). Reversed on un-minimise via ResumeWebview.
//   - Unfocused (visible): after lowMemoryDelay while the top-level window is
//     inactive and not minimised, requests ICoreWebView2_19's LOW memory usage
//     target level (scripts and timers keep running while Chromium trims caches
//     and decommits idle pages). Reversed immediately on window activation.
//
// Every native notification reconciles against the live HWND state under
// applyMu rather than trusting Wails' goroutine-per-listener event ordering,
// and respects WebView2's IDL rule against mixing PutMemoryUsageTargetLevel
// with a suspended webview.
//
// logf receives one line per native request the controller makes: LOW,
// NORMAL, suspend, or resume. A line records the controller's request, not
// the native result: the native layer can skip a request and still return
// success. A request that returns an error is logged as failed. Each line
// carries a per-controller sequence number allocated under applyMu and the
// time of the request to the millisecond. Lines are written after applyMu is
// released, so two callers' lines can reach the log out of order; the
// sequence number gives the order the requests were made. Lines carry no
// window content.
type TrimController struct {
	actions        TrimActions
	suspendDelay   time.Duration
	lowMemoryDelay time.Duration
	logf           func(format string, args ...any)

	// applyMu serializes all native state reads, timer transitions from live
	// reconciliation, and native action dispatches.
	// Lock order: applyMu -> mu (never acquire applyMu while holding mu;
	// Stop acquires only mu so it never blocks the UI thread).
	applyMu sync.Mutex
	// requestSeq numbers native requests. Guarded by applyMu.
	requestSeq uint64

	mu           sync.Mutex
	stopped      bool
	suspended    bool
	memTarget    memTargetState
	suspendTimer *time.Timer
	lowMemTimer  *time.Timer
	suspendGen   uint64
	lowMemGen    uint64
}

// trimRequest is one native request, recorded under applyMu and logged after
// it is released.
type trimRequest struct {
	seq  uint64
	at   time.Time
	what string
	err  error
}

// trimRequestTimeLayout stamps each line independently of the process
// logger's flags.
const trimRequestTimeLayout = "2006-01-02T15:04:05.000Z07:00"

// NewTrimController constructs a window lifecycle memory trim controller.
// logf can be called from two goroutines at once, because each caller writes
// its lines after releasing applyMu. A nil logf discards the lines.
func NewTrimController(
	actions TrimActions,
	suspendDelay, lowMemoryDelay time.Duration,
	logf func(format string, args ...any),
) *TrimController {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &TrimController{
		actions:        actions,
		suspendDelay:   suspendDelay,
		lowMemoryDelay: lowMemoryDelay,
		logf:           logf,
	}
}

// Suspended reports whether WebView2 is currently suspended by this controller.
func (c *TrimController) Suspended() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.suspended
}

// Reconcile aligns timers and WebView2 trim state with the live window state.
// Wire it to minimise, un-minimise, inactive, and active window events.
func (c *TrimController) Reconcile() {
	if c.isStopped() {
		return
	}
	c.apply(c.reconcileLocked)
}

// apply runs fn under applyMu and logs the requests fn recorded once the lock
// is released, in the order fn made them.
func (c *TrimController) apply(fn func(requests *[]trimRequest)) {
	var requests []trimRequest
	func() {
		c.applyMu.Lock()
		defer c.applyMu.Unlock()
		fn(&requests)
	}()
	for _, r := range requests {
		at := r.at.UTC().Format(trimRequestTimeLayout)
		if r.err != nil {
			c.logf("webview trim: #%d %s at %s, failed: %v", r.seq, r.what, at, r.err)
			continue
		}
		c.logf("webview trim: #%d %s at %s", r.seq, r.what, at)
	}
}

// recordLocked numbers one native request and queues its line. Caller must
// hold c.applyMu.
func (c *TrimController) recordLocked(requests *[]trimRequest, at time.Time, what string, err error) {
	c.requestSeq++
	*requests = append(*requests, trimRequest{seq: c.requestSeq, at: at, what: what, err: err})
}

// reconcileLocked aligns timers and WebView2 state with the authoritative live
// window state. Caller must hold c.applyMu.
func (c *TrimController) reconcileLocked(requests *[]trimRequest) {
	if c.isStopped() {
		return
	}

	if c.actions.IsMinimised() {
		c.mu.Lock()
		if !c.stopped {
			c.cancelLowMemTimerLocked()
			if !c.suspended && c.suspendTimer == nil {
				c.armSuspendTimerLocked()
			}
		}
		c.mu.Unlock()
		return
	}

	focused := c.actions.IsFocused()

	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.cancelSuspendTimerLocked()
	needResume := c.suspended
	var needNormal bool
	if focused {
		c.cancelLowMemTimerLocked()
		needNormal = c.memTarget != memTargetNormal
	} else if c.memTarget != memTargetLow && c.lowMemTimer == nil {
		c.armLowMemTimerLocked()
	}
	c.mu.Unlock()

	if needResume && !c.isStopped() {
		at := time.Now()
		c.actions.ResumeWebview()
		c.recordLocked(requests, at, "asked to resume", nil)
		c.mu.Lock()
		c.suspended = false
		c.mu.Unlock()
	}
	if needNormal && !c.isStopped() {
		at := time.Now()
		err := c.actions.SetMemoryUsageTargetLevel(false)
		c.recordLocked(requests, at, "asked for NORMAL memory target", err)
		if err != nil {
			return
		}
		c.mu.Lock()
		c.memTarget = memTargetNormal
		c.mu.Unlock()
	}
}

func (c *TrimController) armSuspendTimerLocked() {
	c.suspendGen++
	gen := c.suspendGen
	c.suspendTimer = time.AfterFunc(c.suspendDelay, func() {
		c.apply(func(requests *[]trimRequest) { c.onSuspendTimerLocked(gen, requests) })
	})
}

func (c *TrimController) cancelSuspendTimerLocked() {
	if c.suspendTimer != nil {
		c.suspendTimer.Stop()
		c.suspendTimer = nil
	}
	c.suspendGen++
}

// onSuspendTimerLocked runs when its timer fires. Caller must hold c.applyMu.
func (c *TrimController) onSuspendTimerLocked(gen uint64, requests *[]trimRequest) {
	c.mu.Lock()
	if c.stopped || c.suspendGen != gen {
		c.mu.Unlock()
		return
	}
	c.suspendTimer = nil
	c.mu.Unlock()

	if !c.actions.IsMinimised() {
		c.reconcileLocked(requests)
		return
	}

	c.mu.Lock()
	if c.stopped || c.suspendGen != gen || c.suspended {
		c.mu.Unlock()
		return
	}
	c.suspended = true
	if c.memTarget == memTargetLow {
		c.memTarget = memTargetUnknown
	}
	c.mu.Unlock()

	// WebView2 may succeed (resetting target to NORMAL on Resume) or decline
	// TrySuspend with S_OK (leaving the webview at LOW). Marking memTarget
	// unknown ensures both foreground restore (NORMAL) and background restore
	// (re-arming LOW) reconcile the native target explicitly.
	at := time.Now()
	c.actions.SuspendWebview()
	c.recordLocked(requests, at, "asked to suspend", nil)
}

func (c *TrimController) armLowMemTimerLocked() {
	c.lowMemGen++
	gen := c.lowMemGen
	c.lowMemTimer = time.AfterFunc(c.lowMemoryDelay, func() {
		c.apply(func(requests *[]trimRequest) { c.onLowMemTimerLocked(gen, requests) })
	})
}

func (c *TrimController) cancelLowMemTimerLocked() {
	if c.lowMemTimer != nil {
		c.lowMemTimer.Stop()
		c.lowMemTimer = nil
	}
	c.lowMemGen++
}

// onLowMemTimerLocked runs when its timer fires. Caller must hold c.applyMu.
func (c *TrimController) onLowMemTimerLocked(gen uint64, requests *[]trimRequest) {
	c.mu.Lock()
	if c.stopped || c.lowMemGen != gen {
		c.mu.Unlock()
		return
	}
	c.lowMemTimer = nil
	c.mu.Unlock()

	if c.actions.IsMinimised() || c.actions.IsFocused() {
		c.reconcileLocked(requests)
		return
	}

	c.mu.Lock()
	if c.stopped || c.lowMemGen != gen || c.memTarget == memTargetLow {
		c.mu.Unlock()
		return
	}
	prevTarget := c.memTarget
	c.memTarget = memTargetLow
	c.mu.Unlock()

	at := time.Now()
	err := c.actions.SetMemoryUsageTargetLevel(true)
	c.recordLocked(requests, at, "asked for LOW memory target", err)
	if err != nil {
		c.mu.Lock()
		if c.lowMemGen == gen {
			c.memTarget = prevTarget
		}
		c.mu.Unlock()
	}
}

func (c *TrimController) isStopped() bool {
	c.mu.Lock()
	stopped := c.stopped
	c.mu.Unlock()
	return stopped
}

// Stop permanently disarms the controller and cancels any pending timers.
// Safe to call from the UI thread during window close or shutdown (never
// blocks on applyMu).
func (c *TrimController) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	c.cancelSuspendTimerLocked()
	c.cancelLowMemTimerLocked()
}
