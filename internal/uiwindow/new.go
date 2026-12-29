package uiwindow

import "github.com/wailsapp/wails/v3/pkg/application"

// New creates an app-shell window. All frontend events use our HTTP/WS
// transport; Wails' automatic window-event JavaScript has no consumer. On
// macOS it also bounds the window's undo history (boundUndo).
func New(app *application.App, options application.WebviewWindowOptions) *application.WebviewWindow {
	window := app.Window.NewWithOptions(shellOptions(options))
	boundUndo(window)
	trackAppearance(window, options.BackgroundColour)
	return window
}

func shellOptions(options application.WebviewWindowOptions) application.WebviewWindowOptions {
	// A no-op evaluateJavaScript between mousedown and click clears WebKit's
	// transient activation and breaks clipboard writes. Keep native callbacks
	// (geometry, lifecycle, page tickets) while disabling the unused JS path.
	options.DisableWindowEventForwarding = true
	// Shell windows serve the SPA over loopback HTTP/WS rather than long-lived
	// abortable wails.localhost handlers. Disabling request cancellation avoids
	// attaching a persistent WebView2 DevTools Protocol session for the
	// window's lifetime.
	options.Windows.DisableRequestCancellation = true
	configureAppearance(&options)
	return options
}
