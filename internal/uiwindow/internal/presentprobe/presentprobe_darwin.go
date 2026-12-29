//go:build darwin && cgo && !ios && !server && !nogui

// Package presentprobe reads how a Wails window is presented on screen, for
// uiwindow's native tests. Call it on the AppKit main thread.
package presentprobe

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework WebKit

#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>

typedef struct {
	NSRect frame, content, web, lights[3];
	bool hitWeb;
} aoChrome;

static aoChrome aoChromeProbe(void *ptr) {
	NSWindow *window = (__bridge NSWindow *)ptr;
	NSView *content = window.contentView;
	[content layoutSubtreeIfNeeded];
	aoChrome c = { .frame = window.frame, .content = content.bounds };
	// The browser pane places its own clip views in this same content view.
	for (NSView *view in content.subviews) {
		if (![view isKindOfClass:WKWebView.class]) continue;
		c.web = view.frame;
		// At the collapsed toggle, the toolbar must pass the press to WebKit.
		NSPoint point = NSMakePoint(103, content.flipped ? 26 : NSHeight(content.bounds) - 26);
		NSView *root = content;
		while (root.superview) root = root.superview;
		NSView *hit = [root hitTest:[content convertPoint:point toView:nil]];
		c.hitWeb = [hit isDescendantOf:view];
	}
	NSWindowButton buttons[] = { NSWindowCloseButton, NSWindowMiniaturizeButton, NSWindowZoomButton };
	for (int i = 0; i < 3; i++) {
		NSButton *b = [window standardWindowButton:buttons[i]];
		if (b && !b.hiddenOrHasHiddenAncestor) {
			NSRect rect = [b convertRect:b.bounds toView:content];
			if (!content.flipped) rect.origin.y = NSHeight(content.bounds) - NSMaxY(rect);
			c.lights[i] = rect;
		}
	}
	return c;
}

typedef struct {
	bool appActive;
	bool ordered;
	bool occlusionVisible;
	bool key;
	bool ignoresMouse;
	bool joinsAllSpaces;
	bool fullScreenAuxiliary;
	bool transient;
	bool ignoresCycle;
	bool sharingNone;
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
	NSWindowCollectionBehavior behavior = window.collectionBehavior;
	p.joinsAllSpaces = (behavior & NSWindowCollectionBehaviorCanJoinAllSpaces) != 0;
	p.fullScreenAuxiliary = (behavior & NSWindowCollectionBehaviorFullScreenAuxiliary) != 0;
	p.transient = (behavior & NSWindowCollectionBehaviorTransient) != 0;
	p.ignoresCycle = (behavior & NSWindowCollectionBehaviorIgnoresCycle) != 0;
	p.sharingNone = window.sharingType == NSWindowSharingNone;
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
	Key          bool
	IgnoresMouse bool
	// JoinsAllSpaces and FullScreenAuxiliary keep the window on the Space
	// the user is on, fullscreen ones included; Transient keeps it out of
	// Mission Control and IgnoresCycle out of window cycling.
	JoinsAllSpaces      bool
	FullScreenAuxiliary bool
	Transient           bool
	IgnoresCycle        bool
	// SharingNone keeps the window out of screenshots and screen sharing.
	SharingNone bool
	Alpha       float64
	// AboveNormal reports a level at or above NSFloatingWindowLevel.
	AboveNormal bool
}

// Read answers window's presentation.
func Read(window unsafe.Pointer) Presentation {
	p := C.aoPresentProbe(window)
	return Presentation{
		AppActive:           bool(p.appActive),
		Ordered:             bool(p.ordered),
		OcclusionVisible:    bool(p.occlusionVisible),
		Key:                 bool(p.key),
		IgnoresMouse:        bool(p.ignoresMouse),
		JoinsAllSpaces:      bool(p.joinsAllSpaces),
		FullScreenAuxiliary: bool(p.fullScreenAuxiliary),
		Transient:           bool(p.transient),
		IgnoresCycle:        bool(p.ignoresCycle),
		SharingNone:         bool(p.sharingNone),
		Alpha:               float64(p.alpha),
		AboveNormal:         p.level >= p.floatingLevel,
	}
}

type Rect struct{ X, Y, Width, Height float64 }

type Chrome struct {
	Frame, Content, Web Rect
	Lights              [3]Rect
	HitWeb              bool
}

func ReadChrome(window unsafe.Pointer) Chrome {
	c := C.aoChromeProbe(window)
	rect := func(r C.NSRect) Rect {
		return Rect{float64(r.origin.x), float64(r.origin.y), float64(r.size.width), float64(r.size.height)}
	}
	return Chrome{
		Frame: rect(c.frame), Content: rect(c.content), Web: rect(c.web),
		Lights: [3]Rect{rect(c.lights[0]), rect(c.lights[1]), rect(c.lights[2])},
		HitWeb: bool(c.hitWeb),
	}
}
