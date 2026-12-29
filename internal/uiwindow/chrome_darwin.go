package uiwindow

import (
	"strconv"

	"agent-overflow/internal/startuppage"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// The static pages never request a page ticket or announce runtime ready.
// Wails runs JS after navigation, including a failure replacing a live SPA.
func configureStartupChrome(options *application.WebviewWindowOptions) {
	options.JS += "\n;" + startuppage.MacChromeScript
}

func trackMacChrome(w *application.WebviewWindow) {
	listenMacChrome(w, application.InvokeAsync)
}

type chromeWindow interface {
	OnWindowEvent(events.WindowEventType, func(*application.WindowEvent)) func()
	IsFullscreen() bool
	ExecJS(string)
}

// Wails dispatches listeners on independent goroutines. Serialize the live
// sample and delivery on the UI thread. A reload needs a new delivery even
// when the window stayed fullscreen, but ticket retries in one page do not.
func listenMacChrome(w chromeWindow, onMain func(func())) {
	var ready, fullscreen bool
	w.OnWindowEvent(events.Mac.WebViewDidCommitNavigation, func(*application.WindowEvent) {
		onMain(func() { ready = false })
	})
	for _, event := range []events.WindowEventType{
		events.Common.WindowRuntimeReady, events.Common.WindowFullscreen, events.Common.WindowUnFullscreen,
	} {
		w.OnWindowEvent(event, func(*application.WindowEvent) {
			onMain(func() {
				current := w.IsFullscreen()
				if !ready && event != events.Common.WindowRuntimeReady || ready && current == fullscreen {
					return
				}
				ready, fullscreen = true, current
				w.ExecJS("window.__aoMacWindowChrome = {fullscreen:" + strconv.FormatBool(current) +
					"}; window.dispatchEvent(new Event('ao-mac-window-chrome'));")
			})
		})
	}
}
