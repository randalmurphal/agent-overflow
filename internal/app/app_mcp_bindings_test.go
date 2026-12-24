package app

import (
	"errors"
	"testing"

	"agent-overflow/internal/provider"
)

// Every app-managed server has its own case in SetThreadMcpServerEnabled,
// so a server added to appManagedMCPServers never falls through to another
// server's switch.
func TestSetThreadMcpServerEnabledCoversEveryAppManagedServer(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	thread, _ := remoteMCPThread(t, app, string(provider.Agy))
	// A running session would be reopened for the switches.
	app.sessionManager().take(thread.ID)
	for _, name := range appManagedMCPServers {
		if err := app.SetThreadMcpServerEnabled(t.Context(), thread.ID, name, true); errors.Is(err, errNoManagedSwitch) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
