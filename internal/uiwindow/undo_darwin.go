//go:build darwin && cgo && !ios && !server && !nogui

package uiwindow

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit

#import <AppKit/AppKit.h>

static void aoSetWindowUndoLevels(void *window, unsigned long levels) {
	[[(__bridge NSWindow *)window undoManager] setLevelsOfUndo:levels];
}
*/
import "C"

import (
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// undoLevels bounds the undo groups the window's NSUndoManager keeps.
// WKWebView records every edit, in the shell page and in browser-pane pages
// hosted in the same window, on the window's undo manager, and the web
// content process keeps each recorded step's edit commands and the text nodes
// they reference alive while the step is on the stack. AppKit's default is
// unlimited, so a window that stays open for days accumulates the steps of
// every draft the composer has sent. WebKit coalesces contiguous typing into
// one group, so this is far more history than an editing session uses.
const undoLevels = 200

// boundUndo caps window's undo stack at undoLevels once its NSWindow exists.
// Wails creates the NSWindow inside New when the app is already running, and
// on a later goroutine when New runs before App.Run. The async call covers the
// first case: it reaches the main thread after the synchronous creation. The
// navigation listener covers the second: it is registered before Wails creates
// the window, and the first document commits before it can record an edit.
// Setting the same limit again on later navigations is harmless.
func boundUndo(window *application.WebviewWindow) {
	apply := func() {
		if native := window.NativeWindow(); native != nil {
			C.aoSetWindowUndoLevels(native, C.ulong(undoLevels))
		}
	}
	window.OnWindowEvent(events.Mac.WebViewDidCommitNavigation, func(*application.WindowEvent) {
		application.InvokeAsync(apply)
	})
	application.InvokeAsync(apply)
}
