//go:build !nogui

package boot

import (
	"strings"
	"testing"

	"agent-overflow/internal/harnessrpc"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// The command handler a background window installs refuses reveal before
// the window is reached; a foreground window's handler drives it. No window
// exists here, so a driven command answers that it has not been created.
func TestHarnessWindowCommanderRefusesRevealOnlyInTheBackground(t *testing.T) {
	noWindow := func() *application.WebviewWindow { return nil }
	reveal := harnessrpc.WindowCommand{Action: "reveal"}

	err := harnessWindowCommander(true, noWindow)(reveal)
	if err == nil || !strings.Contains(err.Error(), "--foreground") {
		t.Fatalf("background reveal: err = %v, want the --foreground refusal", err)
	}
	err = harnessWindowCommander(false, noWindow)(reveal)
	if err == nil || !strings.Contains(err.Error(), "has not been created") {
		t.Fatalf("foreground reveal: err = %v, want it to reach the window", err)
	}
	bounds := harnessrpc.WindowCommand{Bounds: &harnessrpc.WindowRect{Width: 900, Height: 700}}
	err = harnessWindowCommander(true, noWindow)(bounds)
	if err == nil || !strings.Contains(err.Error(), "has not been created") {
		t.Fatalf("background bounds: err = %v, want it to reach the window", err)
	}
}
