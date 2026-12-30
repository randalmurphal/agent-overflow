package boot

import (
	"os"
	"strings"
	"testing"

	appservice "agent-overflow/internal/app"
)

func TestInstallDesktopOSIdleProbeRespectsPlatformSupport(t *testing.T) {
	t.Parallel()

	// Unsupported platform (e.g. Linux): must NOT install an always-false probe,
	// so loopback SPA in-page activity still holds phone pushes.
	aUnsupported := appservice.NewAppWithVersion("dev")
	installDesktopOSIdleProbe(aUnsupported, false, func() bool { return false })
	if appservice.HasOSIdleProbe(aUnsupported) {
		t.Fatal("unsupported platform installed an OS idle probe")
	}

	// Supported platform (macOS+cgo / Windows): authoritative OS probe IS installed.
	aSupported := appservice.NewAppWithVersion("dev")
	installDesktopOSIdleProbe(aSupported, true, func() bool { return false })
	if !appservice.HasOSIdleProbe(aSupported) {
		t.Fatal("supported platform failed to install OS idle probe")
	}

	// Guard desktop.go wiring so nobody reverts to unconditional SetOSIdleProbe.
	src, err := os.ReadFile("desktop.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "installDesktopOSIdleProbe(appService, osidle.Supported(), osidle.ActiveNow)") {
		t.Fatal("desktop.go must gate SetOSIdleProbe through installDesktopOSIdleProbe(appService, osidle.Supported(), osidle.ActiveNow)")
	}
}
