package mcpapp

import (
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
)

// A Claude MCP sign-in is a session process against the user's home, so it
// carries the transcript retention a thread's session does.
func TestClaudeWorkspaceAuthCarriesCleanupPeriodDays(t *testing.T) {
	// The period is resolved for the sign-in's own workspace, under the one
	// home the sign-in carries.
	home := providertest.Home()
	service := New(Deps{Reaper: procutiltest.Reaper(), ClaudeCleanup: func(retentionHome provider.Home, workDir string) claude.Cleanup {
		if retentionHome != home || workDir != "/repo" {
			return claude.CleanupDays(0)
		}
		return claude.CleanupDays(90)
	}})
	cfg := service.claudeWorkspaceAuthConfig(home, "/repo")
	if cfg.Cleanup != claude.CleanupDays(90) || cfg.Home != home {
		t.Fatalf("Cleanup = %+v under home %q, want 90 days under %q", cfg.Cleanup, cfg.Home, home)
	}
	// With no dependency the sign-in gives no answer, which refuses it.
	if got := New(Deps{Reaper: procutiltest.Reaper()}).claudeWorkspaceAuthConfig(provider.Home{}, "/repo").Cleanup; got != (claude.Cleanup{}) {
		t.Fatalf("Cleanup with no dependency = %+v, want none", got)
	}
}
