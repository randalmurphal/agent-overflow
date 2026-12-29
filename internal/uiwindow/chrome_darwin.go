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

// Wails dispatches listeners on independent goroutines. Serialize the live
// sample and delivery on the UI thread. A reload needs a new delivery even
// when the window stayed fullscreen, but ticket retries in one page do not.
func trackMacChrome(w *application.WebviewWindow) {
	var chrome macChrome
	w.OnWindowEvent(events.Mac.WebViewDidCommitNavigation, func(*application.WindowEvent) {
		application.InvokeAsync(func() { chrome = macChrome{} })
	})
	for _, event := range []events.WindowEventType{
		events.Common.WindowRuntimeReady, events.Common.WindowFullscreen, events.Common.WindowUnFullscreen,
	} {
		w.OnWindowEvent(event, func(*application.WindowEvent) {
			application.InvokeAsync(func() {
				chrome.update(event == events.Common.WindowRuntimeReady, w.IsFullscreen(), w.ExecJS)
			})
		})
	}
}

type macChrome struct {
	ready, fullscreen bool
}

func (c *macChrome) update(ready, fullscreen bool, exec func(string)) {
	if !c.ready && !ready || c.ready && c.fullscreen == fullscreen {
		return
	}
	c.ready, c.fullscreen = true, fullscreen
	exec("window.__aoMacWindowChrome = {fullscreen:" + strconv.FormatBool(fullscreen) +
		"}; window.dispatchEvent(new Event('ao-mac-window-chrome'));")
}
