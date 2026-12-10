//go:build nogui

// nogui.go provides the runDesktop / runClient stubs the headless
// WSL backend payload links against. The payload is invoked exclusively
// by the Windows launcher with `--print-url-fd 0`, which routes through
// runHeadless — these stubs only fire if someone runs the WSL binary
// directly without that flag, in which case the right behaviour is to
// fail with a clear message rather than silently exit or attempt to
// open a window that cannot exist (the binary is built without the
// Wails application package, so there is nothing to attach a window
// to).
//
// The matching desktop implementations live in desktop.go behind
// the inverse `!nogui` tag.
package boot

import "agent-overflow/internal/supervise"

// DesktopConfig is empty: this build opens no window.
type DesktopConfig struct{}

// desktopUpdateTrial is false: this build has no desktop window, so it
// applies no desktop updates (update_apply.go).
const desktopUpdateTrial = false

func runClient(_ string) {
	fatalf("--frontend and --connect require a desktop build; this binary only runs headless. Launch the desktop binary on your host OS instead.")
}

func runDesktop(_ string, _ supervise.ProcessRef) {
	fatalf("desktop mode is not available in this build; the WSL backend payload only runs with --print-url-fd to publish its bootstrap line. Use the Windows launcher (agent-overflow.exe) to drive it.")
}

// runDesktopApplyWindow is never reached: runDesktopApply refuses first,
// because desktopUpdateTrial is false.
func runDesktopApplyWindow(desktopApplyFlags) int {
	fatalf("the desktop update helper is not available in this build")
	return 2
}
