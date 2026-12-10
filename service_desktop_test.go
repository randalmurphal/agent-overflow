//go:build !nogui

package main

import (
	"testing"

	appservice "agent-overflow/internal/app"
)

// Wails names a service's bound methods after its type, so the desktop must
// register the root App wrapper: main.App.<Method>, the IDs the generated
// bindings and the transport share.
func TestDesktopServiceRegistersTheRootApp(t *testing.T) {
	app := &appservice.App{}
	instance := desktopConfig().Service(app).Instance()
	root, ok := instance.(*App)
	if !ok || root.App != app {
		t.Fatalf("desktop service instance = %#v, want the root App wrapping the boot's App", instance)
	}
}
