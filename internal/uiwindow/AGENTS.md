# Wails window integration

This package joins GUI-free window geometry, Wails window creation and events,
page-ticket delivery, and size-preserving reveal behavior. It is imported only
by GUI binaries.

Create app-shell windows through New. It disables unused automatic Wails event
forwarding while retaining native hooks and explicit ExecJS delivery. On macOS
it also caps the window's NSUndoManager (boundUndo): WKWebView records edits
from the shell page and every browser-pane page in that one window-level
stack, and the web content process retains each recorded step's commands and
text nodes. Do not clear the stack instead; that would drop browser-pane
history too. The real-window tests run with `AO_NATIVE_WINDOW_SMOKE=1`
(undo_darwin_test.go); their windows are hidden or transparent and the app
never activates.

On macOS New uses MacTitleBarHiddenInsetUnified. The page owns the top
52px and drag hit testing. Keep InvisibleTitleBarHeight zero. Only the
window advertises integrated chrome and live fullscreen state to each
document. Keep automatic event forwarding off and skip unchanged writes
to preserve WebKit user activation.

Route live window background and caption updates through
`uiwindow.SetBackgroundColour`. Every `application.New` hosting these windows
must set `Windows.WndProcInterceptor` to `uiwindow.AppearanceMessage` so
Windows high-contrast changes refresh the caption and HWND destruction
releases its saved colors.

PresentInBackground orders a hidden macOS window in transparent,
click-through, out of screen capture and above normal windows without
making it key; isolated
harness windows use it unless started with `--foreground`. WebKit throttles
a hidden or covered window's page, and AppKit keeps part of a titled window
on a screen, so do not replace it with hiding or off-screen placement.
RestoreAndTrack runs from ApplicationStarted, after Wails can materialize the
window synchronously. Restore normal bounds before deferred maximize or
fullscreen actions to avoid visible flashes and wrong-monitor placement.

Reveal calls Show, conditionally UnMinimise, and Focus. Do not call Restore,
which also exits maximized or fullscreen state.

DeliverPageTicket subscribes to WindowRuntimeReady, mints a fresh one-time
ticket for every document announcement, and injects pagehost.DeliveryScript.
Keep credentials out of navigation URLs. Re-announcements cover subscription
and reload races; repeated delivery of a spent ticket is harmless only after
the document already has its authenticated cookie.

All Wails geometry is in device-independent pixels. Keep placement and tracking
math in internal/windowgeom, persistence in caller-provided sinks (nil for a
window that shows the saved placement without owning it), and ticket
vocabulary in internal/pagehost. Flush the tracker's in-memory state on close
instead of reading a window during teardown.

The no-GUI WSL backend must not import this package. internal/treecheck keeps the guard
against direct zero-argument Window.Restore calls in Wails code.
