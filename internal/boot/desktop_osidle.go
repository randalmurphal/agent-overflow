package boot

import (
	appservice "agent-overflow/internal/app"
)

// installDesktopOSIdleProbe installs the native OS-idle probe only when the
// running platform exposes an OS idle/lock source (macOS+cgo or Windows).
// Leaving the probe nil on platforms without one (such as Linux) ensures
// active-desktop phone push holding falls back to in-page activity reporting
// rather than reading an always-false probe.
func installDesktopOSIdleProbe(a *appservice.App, supported bool, probe func() bool) {
	if !supported || probe == nil {
		return
	}
	appservice.SetOSIdleProbe(a, probe)
}
