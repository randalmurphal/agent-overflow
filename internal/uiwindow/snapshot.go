package uiwindow

// WindowSnapshot is a PNG capture of the shell webview alongside its logical
// DIP bounds. On macOS this calls -[WKWebView takeSnapshotWithConfiguration:],
// which performs a web-process software snapshot paint (macOS AppKit ignores
// afterScreenUpdates); it captures render-tree, layout, style and mask paint
// defects, not GPU compositor-only tile corruption.
type WindowSnapshot struct {
	PNG    []byte
	Width  int
	Height int
}
