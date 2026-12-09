//go:build darwin && cgo && !ios && !server && !nogui

// Package presentprobe reads how a Wails window is presented on screen, for
// uiwindow's native tests. Call it on the AppKit main thread.
package presentprobe

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit

#import <AppKit/AppKit.h>

typedef struct {
	bool appActive;
	bool ordered;
	bool occlusionVisible;
	bool key;
	bool ignoresMouse;
	bool joinsAllSpaces;
	double alpha;
	long level;
	long floatingLevel;
} aoPresentation;

static aoPresentation aoPresentProbe(void *ptr) {
	NSWindow *window = (__bridge NSWindow *)ptr;
	aoPresentation p;
	p.appActive = NSApp.isActive;
	p.ordered = window.isVisible;
	p.occlusionVisible = (window.occlusionState & NSWindowOcclusionStateVisible) != 0;
	p.key = window.isKeyWindow;
	p.ignoresMouse = window.ignoresMouseEvents;
	p.joinsAllSpaces = (window.collectionBehavior & NSWindowCollectionBehaviorCanJoinAllSpaces) != 0;
	p.alpha = window.alphaValue;
	p.level = window.level;
	p.floatingLevel = NSFloatingWindowLevel;
	return p;
}
*/
import "C"

import "unsafe"

// Presentation is a window's on-screen state and its app's activation.
type Presentation struct {
	// AppActive is NSApp.isActive: the app took focus from the user's app.
	AppActive bool
	// Ordered is NSWindow.isVisible: the window is in the window list.
	Ordered bool
	// OcclusionVisible is what WebKit reads to decide whether the page
	// renders at full rate.
	OcclusionVisible bool
	// Key reports whether the window receives keyboard input.
	Key            bool
	IgnoresMouse   bool
	JoinsAllSpaces bool
	Alpha          float64
	// AboveNormal reports a level at or above NSFloatingWindowLevel.
	AboveNormal bool
}

// Read answers window's presentation.
func Read(window unsafe.Pointer) Presentation {
	p := C.aoPresentProbe(window)
	return Presentation{
		AppActive:        bool(p.appActive),
		Ordered:          bool(p.ordered),
		OcclusionVisible: bool(p.occlusionVisible),
		Key:              bool(p.key),
		IgnoresMouse:     bool(p.ignoresMouse),
		JoinsAllSpaces:   bool(p.joinsAllSpaces),
		Alpha:            float64(p.alpha),
		AboveNormal:      p.level >= p.floatingLevel,
	}
}
