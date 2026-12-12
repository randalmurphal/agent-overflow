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
	service := New(Deps{Reaper: procutiltest.Reaper(), ClaudeRetention: func(retentionHome provider.Home, workDir string) claude.Retention {
		if retentionHome != home || workDir != "/repo" {
			return claude.UserHomeRetention(0)
		}
		return claude.UserHomeRetention(90)
	}})
	cfg := service.claudeWorkspaceAuthConfig(home, "/repo")
	if cfg.Retention != claude.UserHomeRetention(90) || cfg.Home != home {
		t.Fatalf("Retention = %+v under home %q, want 90 days under %q", cfg.Retention, cfg.Home.Dir(), home.Dir())
	}
	// With no dependency the sign-in gives no answer, which refuses it.
	if got := New(Deps{Reaper: procutiltest.Reaper()}).claudeWorkspaceAuthConfig(provider.Home{}, "/repo").Retention; got != (claude.Retention{}) {
		t.Fatalf("Retention with no dependency = %+v, want none", got)
	}
}
