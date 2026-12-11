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
// no main home it refuses rather than finding a home of its own.
func TestMCPSettingsRefuseWithoutTheMainHome(t *testing.T) {
	t.Parallel()
	service := New(Deps{Context: t.Context})
	for _, providerName := range []string{mcpProviderClaude, mcpProviderCodex, mcpProviderAgy} {
		if _, err := service.ListWorkspaceMcpServers(providerName, ""); !errors.Is(err, provider.ErrNoHome) {
			t.Errorf("ListWorkspaceMcpServers(%s) error = %v, want provider.ErrNoHome", providerName, err)
		}
	}
}

// A Claude MCP sign-in runs under the main home. The binary does not exist,
// so a sign-in given the home fails to spawn, and one without it would be
// refused before the spawn.
func TestClaudeWorkspaceAuthRunsUnderTheMainHome(t *testing.T) {
	t.Parallel()
	home, err := provider.CanonicalHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := New(Deps{
		Context:         t.Context,
		Reaper:          procutiltest.Reaper(),
		MainHome:        func() (provider.Home, error) { return home, nil },
		ProviderBinary:  func(string) string { return filepath.Join(t.TempDir(), "must-not-spawn") },
		ClaudeRetention: func(string) claude.Retention { return claude.UserHomeRetention(0) },
	})
	_, err = service.startWorkspaceMCPAuth(t.Context(), string(provider.Claude), t.TempDir(), "server")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("startWorkspaceMCPAuth error = %v, want the missing binary's spawn failure", err)
	}
	if _, err := New(Deps{Context: t.Context}).startWorkspaceMCPAuth(t.Context(), string(provider.Claude), t.TempDir(), "server"); !errors.Is(err, provider.ErrNoHome) {
		t.Fatalf("startWorkspaceMCPAuth without a main home error = %v, want provider.ErrNoHome", err)
	}
}
