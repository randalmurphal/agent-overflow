//go:build darwin && cgo && !ios && !server && !nogui

package uiwindow

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit

#import <AppKit/AppKit.h>

// aoPresentInBackground orders the window in, fully transparent,
// click-through and kept out of screen capture, above normal windows on
// every Space, without making it key or activating the app.
static void aoPresentInBackground(void *ptr) {
	NSWindow *window = (__bridge NSWindow *)ptr;
	window.alphaValue = 0;
	window.ignoresMouseEvents = YES;
	window.sharingType = NSWindowSharingNone;
	window.level = NSFloatingWindowLevel;
	window.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces |
		NSWindowCollectionBehaviorFullScreenAuxiliary |
		NSWindowCollectionBehaviorTransient |
		NSWindowCollectionBehaviorIgnoresCycle;
	[window orderFrontRegardless];
}
*/
import "C"

import (
	"errors"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// PresentInBackground puts a window created Hidden on screen without showing
// it to the user or taking focus. WebKit throttles a page whose window is
// hidden or covered by other windows: requestAnimationFrame stops and timers
// drop to about one a second. A window placed off screen does not escape
// that, because AppKit keeps part of a titled window on a screen. So the
// window is ordered in transparent, ignoring the mouse, above normal windows
// and on every Space, and out of screenshots and screen sharing. The window
// server then reports it visible and its page renders at full rate, while
// the user sees nothing and clicks pass through.
// It is never made key, so the page reports document.hasFocus() false.
//
// The window must exist: call it after RestoreAndTrack, which creates the
// window synchronously.
func PresentInBackground(window *application.WebviewWindow) error {
	var presented bool
	application.InvokeSync(func() {
		if native := window.NativeWindow(); native != nil {
			C.aoPresentInBackground(native)
			presented = true
		}
	})
	if !presented {
		return errors.New("present window in background: the native window does not exist")
	}
	return nil
}
