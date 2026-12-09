//go:build !(darwin && cgo && !ios && !server && !nogui)

package uiwindow

import "github.com/wailsapp/wails/v3/pkg/application"

// boundUndo has nothing to bound here: WebView2 and WebKitGTK keep undo
// history per editable element, which the composer discards on send.
func boundUndo(*application.WebviewWindow) {}
