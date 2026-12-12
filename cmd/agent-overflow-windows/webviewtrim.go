//go:build windows

// webviewtrim.go frees WebView2 memory on three lifecycle signals that Blink
// does not generate for itself in an always-open desktop window.
//
// Minimise: suspend the whole webview after 30s parked. A parked window holds
// the full rendering stack live (~500MB working set across the renderer and
// GPU processes for a 4-pane session) while nothing is observable: the SPA
// fires no OS notifications, never mutates the taskbar title, and the
// transport replay ring + seq-gap refetch reconstruct missed events on thaw.
//
// Unfocused while visible: after 30s inactive, request ICoreWebView2_19's LOW
// memory usage target level so Chromium trims caches and decommits idle pages
// while scripts and WebSockets keep running on secondary monitors.
//
// Input idle: force one memory-reducing GC in the renderer while the window
// stays visible. Blink pools freed Oilpan pages and only decommits them on a
// memory-reducing GC, which it triggers on page-hide or OS memory pressure.
// The WSL backend emits webview:trim once the frontend reports input idle and
// no provider turn is open; trimRendererMemory answers it with CDP
// HeapProfiler.collectGarbage over WebView2's DevTools bridge.
package main

import (
	"log"
	"time"

	"agent-overflow/internal/uiwindow"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// suspendAfterMinimiseDelay is how long the window must stay minimised
// before the WebView2 suspends. Long enough that alt-tab round trips
// never pay the resume repaint; short enough that a parked window frees
// its memory promptly.
const suspendAfterMinimiseDelay = 30 * time.Second

// lowMemoryAfterInactiveDelay is how long a visible window must stay
// unfocused before requesting ICoreWebView2_19's LOW memory usage target
// level. Scripts and WebSockets keep running so a window on a secondary
// monitor stays live while Chromium trims caches and decommits idle pages.
const lowMemoryAfterInactiveDelay = 30 * time.Second

type wailsWebviewTrimActions struct {
	w *application.WebviewWindow
}

func (a wailsWebviewTrimActions) SuspendWebview() { a.w.SuspendWebview() }
func (a wailsWebviewTrimActions) ResumeWebview()  { a.w.ResumeWebview() }
func (a wailsWebviewTrimActions) SetMemoryUsageTargetLevel(low bool) error {
	return a.w.SetMemoryUsageTargetLevel(low)
}
func (a wailsWebviewTrimActions) IsFocused() bool   { return a.w.IsFocused() }
func (a wailsWebviewTrimActions) IsMinimised() bool { return a.w.IsMinimised() }

// attachWebviewTrimController arms WebView2 lifecycle memory trimming on the
// window: TrySuspend after 30s minimised, and ICoreWebView2_19 LOW memory
// target level after 30s unfocused while visible. Uses top-level activation
// events (WindowInactive / WindowActive / WindowClickActive) rather than
// WindowKillFocus, which fires whenever focus moves into the child WebView2.
// Returns a terminal stop function wired into OnShutdown as a backstop to
// WindowClosing.
func attachWebviewTrimController(w *application.WebviewWindow) func() {
	return attachTrimController(w, wailsWebviewTrimActions{w: w}, suspendAfterMinimiseDelay, lowMemoryAfterInactiveDelay, log.Printf)
}

// attachTrimController is attachWebviewTrimController with its actions,
// delays and log sink as parameters, so the trim flash experiment drives the
// same event wiring with short delays and observed actions.
func attachTrimController(
	w *application.WebviewWindow,
	actions uiwindow.TrimActions,
	suspendDelay, lowMemoryDelay time.Duration,
	logf func(format string, args ...any),
) func() {
	controller := uiwindow.NewTrimController(actions, suspendDelay, lowMemoryDelay, logf)

	// WindowUnMinimise fires exactly once per un-minimise on both exit
	// paths (restore-to-normal and restore-to-maximised). WindowRestore
	// is deliberately not used: it re-fires on every WM_SIZE during a
	// live drag-resize.
	reconcile := func(*application.WindowEvent) { controller.Reconcile() }
	for _, ev := range []events.WindowEventType{
		events.Windows.WindowMinimise,
		events.Windows.WindowUnMinimise,
		events.Windows.WindowInactive,
		events.Windows.WindowActive,
		events.Windows.WindowClickActive,
	} {
		w.OnWindowEvent(ev, reconcile)
	}
	w.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
		controller.Stop()
	})
	return controller.Stop
}

// trimRendererMemory answers one webview:trim directive with a
// HeapProfiler.collectGarbage CDP call, which runs V8's low-memory GC and
// Blink's memory-reducing Oilpan GC, the only decommit trigger a visible page
// can get. The pause is tens of milliseconds; the backend only emits while
// user input is idle and no provider turn streams, so nobody sees it.
//
// Fire-and-forget by design: every failure mode (window gone, webview
// suspended, CDP error) costs one skipped trim and a log line, and the
// backend re-emits on the next idle report. errorCode is the raw COM
// HRESULT because that is what WebView2 hands the completion.
func trimRendererMemory(w *application.WebviewWindow, reason string) {
	if w == nil {
		log.Printf("webview trim: no window yet; dropping %q directive", reason)
		return
	}
	// enable -> collectGarbage -> disable, chained through the completions
	// (which land on the main thread; CallDevToolsProtocol is safe to call
	// from one because dispatchOnMainThread runs inline there). The
	// enable/disable bracket mirrors the sequence collectGarbage was verified
	// under; the domain holds no tracking state between them.
	started := time.Now()
	callCDP := func(method string, onDone func(ok bool)) {
		err := w.CallDevToolsProtocol(method, "", func(errorCode uintptr, _ string) {
			if errorCode != 0 {
				log.Printf("webview trim: %s completed with HRESULT %#x (reason %q)", method, errorCode, reason)
			}
			if onDone != nil {
				onDone(errorCode == 0)
			}
		})
		if err != nil {
			log.Printf("webview trim: dispatch %s: %v (reason %q)", method, err, reason)
			if onDone != nil {
				onDone(false)
			}
		}
	}
	callCDP("HeapProfiler.enable", func(ok bool) {
		if !ok {
			return
		}
		callCDP("HeapProfiler.collectGarbage", func(gcOK bool) {
			if gcOK {
				log.Printf("webview trim: renderer GC done in %s (reason %q)", time.Since(started).Round(time.Millisecond), reason)
			}
			// Always disable HeapProfiler after enable succeeded so a failed
			// collectGarbage cannot leave DevTools heap tracking active.
			callCDP("HeapProfiler.disable", nil)
		})
	})
}
