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
// logf receives one line per completed transition (LOW, NORMAL, suspend,
// resume) and one per failed native call. Lines carry no window content.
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

	mu           sync.Mutex
	stopped      bool
	suspended    bool
	memTarget    memTargetState
	suspendTimer *time.Timer
	lowMemTimer  *time.Timer
	suspendGen   uint64
	lowMemGen    uint64
}

// NewTrimController constructs a window lifecycle memory trim controller.
func NewTrimController(
	actions TrimActions,
	suspendDelay, lowMemoryDelay time.Duration,
	logf func(format string, args ...any),
) *TrimController {
	return &TrimController{
		actions:        actions,
		suspendDelay:   suspendDelay,
		lowMemoryDelay: lowMemoryDelay,
		logf:           logf,
	}
}

// Reconcile aligns timers and WebView2 trim state with the live window state.
// Wire it to minimise, un-minimise, inactive, and active window events.
func (c *TrimController) Reconcile() {
	if c.isStopped() {
		return
	}
	c.applyMu.Lock()
	defer c.applyMu.Unlock()
	c.reconcileLocked()
}

// reconcileLocked aligns timers and WebView2 state with the authoritative live
// window state. Caller must hold c.applyMu.
func (c *TrimController) reconcileLocked() {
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
		c.actions.ResumeWebview()
		c.mu.Lock()
		c.suspended = false
		c.mu.Unlock()
		c.logf("webview trim: resumed webview")
	}
	if needNormal && !c.isStopped() {
		if err := c.actions.SetMemoryUsageTargetLevel(false); err != nil {
			c.logf("webview trim: restore NORMAL memory target level: %v", err)
			return
		}
		c.mu.Lock()
		c.memTarget = memTargetNormal
		c.mu.Unlock()
		c.logf("webview trim: memory target level NORMAL")
	}
}

func (c *TrimController) armSuspendTimerLocked() {
	c.suspendGen++
	gen := c.suspendGen
	c.suspendTimer = time.AfterFunc(c.suspendDelay, func() {
		c.onSuspendTimer(gen)
	})
}

func (c *TrimController) cancelSuspendTimerLocked() {
	if c.suspendTimer != nil {
		c.suspendTimer.Stop()
		c.suspendTimer = nil
	}
	c.suspendGen++
}

func (c *TrimController) onSuspendTimer(gen uint64) {
	c.applyMu.Lock()
	defer c.applyMu.Unlock()

	c.mu.Lock()
	if c.stopped || c.suspendGen != gen {
		c.mu.Unlock()
		return
	}
	c.suspendTimer = nil
	c.mu.Unlock()

	if !c.actions.IsMinimised() {
		c.reconcileLocked()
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
	c.actions.SuspendWebview()
	c.logf("webview trim: requested webview suspend")
}

func (c *TrimController) armLowMemTimerLocked() {
	c.lowMemGen++
	gen := c.lowMemGen
	c.lowMemTimer = time.AfterFunc(c.lowMemoryDelay, func() {
		c.onLowMemTimer(gen)
	})
}

func (c *TrimController) cancelLowMemTimerLocked() {
	if c.lowMemTimer != nil {
		c.lowMemTimer.Stop()
		c.lowMemTimer = nil
	}
	c.lowMemGen++
}

func (c *TrimController) onLowMemTimer(gen uint64) {
	c.applyMu.Lock()
	defer c.applyMu.Unlock()

	c.mu.Lock()
	if c.stopped || c.lowMemGen != gen {
		c.mu.Unlock()
		return
	}
	c.lowMemTimer = nil
	c.mu.Unlock()

	if c.actions.IsMinimised() || c.actions.IsFocused() {
		c.reconcileLocked()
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

	if err := c.actions.SetMemoryUsageTargetLevel(true); err != nil {
		c.mu.Lock()
		if c.lowMemGen == gen {
			c.memTarget = prevTarget
		}
		c.mu.Unlock()
		c.logf("webview trim: set LOW memory target level: %v", err)
		return
	}
	c.logf("webview trim: memory target level LOW")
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
