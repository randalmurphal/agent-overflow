//go:build !(darwin && cgo && !ios && !server && !nogui)

package uiwindow

import "github.com/wailsapp/wails/v3/pkg/application"

// boundUndo does nothing here. WebView2 (Blink) caps its undo stack at 1000
// steps and drops a removed editable element's steps, which the composer's
// textarea swap on send triggers. WebKitGTK records edits in WebKit's
// UI-process DefaultUndoController, which keeps every step until a
// navigation and has no public API to cap or clear it, so there is nothing
// to call.
func boundUndo(*application.WebviewWindow) {}
