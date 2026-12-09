//go:build darwin && cgo && !ios && !server && !nogui

// Package undoprobe reads and drives the AppKit undo state of a Wails
// window for uiwindow's native tests. Call every function except TypeEdits
// on the AppKit main thread.
package undoprobe

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework WebKit

#include <stdlib.h>
#include "undoprobe_darwin.h"
*/
import "C"

import (
	"errors"
	"runtime/cgo"
	"unsafe"
)

// Levels is levelsOfUndo of window's NSUndoManager; zero means unlimited.
func Levels(window unsafe.Pointer) int {
	return int(C.aoUndoProbeLevels(window))
}

// SetLevels sets levelsOfUndo of window's NSUndoManager.
func SetLevels(window unsafe.Pointer, levels int) {
	C.aoUndoProbeSetLevels(window, C.ulong(levels))
}

// ShellSharesUndo reports whether the window's own WKWebView records edits
// on the window's NSUndoManager.
func ShellSharesUndo(window unsafe.Pointer) bool {
	return bool(C.aoUndoProbeShellSharesUndo(window))
}

// HostedSharesUndo reports whether a WKWebView nested in the window's
// content view, as the browser pane hosts its pages, records edits on the
// window's NSUndoManager.
func HostedSharesUndo(window unsafe.Pointer) bool {
	return bool(C.aoUndoProbeHostedSharesUndo(window))
}

// Drain undoes every step on the window's undo stack and answers how many
// there were.
func Drain(window unsafe.Pointer) int {
	return int(C.aoUndoProbeDrain(window))
}

// TypeEdits makes count separate undoable edits in the first textarea of
// the window's page, one AppKit event cycle each, and calls done from the
// main thread when they finish or one fails. It waits for the page to parse
// its textarea. Call it on the main thread.
func TypeEdits(window unsafe.Pointer, count int, done func(error)) {
	C.aoUndoProbeTypeEdits(window, C.int(count), C.uintptr_t(cgo.NewHandle(done)))
}

//export aoUndoProbeEditsDone
func aoUndoProbeEditsDone(handle C.uintptr_t, failure *C.char) {
	h := cgo.Handle(handle)
	done := h.Value().(func(error))
	h.Delete()
	var err error
	if failure != nil {
		err = errors.New(C.GoString(failure))
		C.free(unsafe.Pointer(failure))
	}
	done(err)
}
