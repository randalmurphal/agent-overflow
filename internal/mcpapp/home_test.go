package mcpapp

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
)

// The MCP settings this service reads and writes are the main home's; with
// no main home, whether no resolver or a resolver that answers with none,
// it refuses before building a path rather than finding a home of its own.
func TestMCPSettingsRefuseWithoutTheMainHome(t *testing.T) {
	t.Parallel()
	for name, deps := range map[string]Deps{
		"no resolver": {Context: t.Context},
		"a resolver that answers with no home": {
			Context:  t.Context,
			MainHome: func() (provider.UserHome, error) { return provider.UserHome{}, nil },
		},
	} {
		service := New(deps)
		for _, providerName := range []string{mcpProviderClaude, mcpProviderCodex, mcpProviderAgy} {
			if _, err := service.ListWorkspaceMcpServers(providerName, ""); !errors.Is(err, provider.ErrNoHome) {
				t.Errorf("%s: ListWorkspaceMcpServers(%s) error = %v, want provider.ErrNoHome", name, providerName, err)
			}
		}
	}
}

// A Claude MCP sign-in carries the main home. The binary does not exist,
// so a sign-in given the home fails to spawn, and one without it would be
// refused before the spawn.
func TestClaudeWorkspaceAuthCarriesTheMainHome(t *testing.T) {
	t.Parallel()
	home, err := provider.NewUserHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := New(Deps{
		Context:         t.Context,
		Reaper:          procutiltest.Reaper(),
		MainHome:        func() (provider.UserHome, error) { return home, nil },
		ProviderBinary:  func(string) string { return filepath.Join(t.TempDir(), "must-not-spawn") },
		ClaudeRetention: func(provider.Home, string) claude.Retention { return claude.UserHomeRetention(0) },
	})
	_, err = service.startWorkspaceMCPAuth(t.Context(), string(provider.Claude), t.TempDir(), "server")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("startWorkspaceMCPAuth error = %v, want the missing binary's spawn failure", err)
	}
	if _, err := New(Deps{Context: t.Context}).startWorkspaceMCPAuth(t.Context(), string(provider.Claude), t.TempDir(), "server"); !errors.Is(err, provider.ErrNoHome) {
		t.Fatalf("startWorkspaceMCPAuth without a main home error = %v, want provider.ErrNoHome", err)
	}
}
