package boot

import (
	"fmt"

	"agent-overflow/internal/harnessrpc"
)

// backgroundWindow reports whether a --window boot presents its window in
// the background: invisible, click-through and never activated, while its
// page renders as a visible window's does (uiwindow.PresentInBackground).
// Only macOS has that presentation. Elsewhere the window opens on screen as
// it always has, so --foreground changes nothing there.
func backgroundWindow(goos string, foreground bool) bool {
	return goos == "darwin" && !foreground
}

// backgroundWindowCommandError refuses the window commands that would put a
// background window in front of the developer: reveal activates the app,
// minimize animates into the Dock, and fullscreen moves the screen to a new
// Space. Their inverses are refused with them. Bounds and maximize only
// resize the invisible window, which is how a run picks its viewport.
func backgroundWindowCommandError(command harnessrpc.WindowCommand) error {
	switch command.Action {
	case "reveal", "minimize", "unminimize", "fullscreen", "unfullscreen":
		return fmt.Errorf("window action %q needs a window on screen: this instance's window is in the background; restart it with --foreground", command.Action)
	}
	return nil
}
