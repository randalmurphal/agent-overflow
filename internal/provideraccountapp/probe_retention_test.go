package provideraccountapp

import (
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
)

// A probe held open for a token rotation outlives the delay before the CLI's
// transcript sweep, so the one probe constructor carries the retention a
// session does, for pinned and unpinned homes alike.
func TestClaudeProbeConfigCarriesCleanupPeriodDays(t *testing.T) {
	// The period is resolved for the directory the probe runs in.
	manager := NewManager(Deps{Context: t.Context, Reaper: procutiltest.Reaper(), ClaudeRetention: func(workDir string) claude.Retention {
		if workDir != providerProbeWorkDir() {
			return claude.HomeRetention(providertest.Home(), 0)
		}
		return claude.HomeRetention(providertest.Home(), 90)
	}})
	for name, got := range map[string]int{
		"canonical home": manager.claudeProbeConfig("claude").Retention.CleanupPeriodDays(),
		"pinned home":    manager.claudeProbeConfigIn("claude", claudeHomeAt(t, t.TempDir())).Retention.CleanupPeriodDays(),
	} {
		if got != 90 {
			t.Errorf("%s: CleanupPeriodDays = %d, want 90", name, got)
		}
	}
	// With no dependency the probe gives no answer, which refuses it.
	if got := NewManager(Deps{Context: t.Context, Reaper: procutiltest.Reaper()}).claudeProbeConfig("claude").Retention; got != (claude.Retention{}) {
		t.Fatalf("Retention with no dependency = %+v, want none", got)
	}
}

// A probe of a sign-in's home runs its CLI with that home as
// CLAUDE_CONFIG_DIR, set by the probe's command line; a probe of the
// canonical home sets none.
func TestAProbeOfAHomeNamesItsConfigurationDirectory(t *testing.T) {
	t.Parallel()
	manager := NewManager(Deps{Context: t.Context, Reaper: procutiltest.Reaper(), ClaudeRetention: func(string) claude.Retention {
		return claude.HomeRetention(providertest.Home(), 0)
	}})
	dir := t.TempDir()
	childEnv := func(cfg claude.ProbeConfig) map[provider.ReservedEnv]string {
		t.Helper()
		line, err := claude.NewCommandLine(cfg.Retention, "")
		if err != nil {
			t.Fatal(err)
		}
		return line.Env(cfg.Env).Pins
	}
	if got := childEnv(manager.claudeProbeConfigIn("claude", claudeHomeAt(t, dir)))[provider.ClaudeConfigDirEnv]; got != dir {
		t.Errorf("a probe of a sign-in's home sets CLAUDE_CONFIG_DIR=%q, want %q", got, dir)
	}
	if got, ok := childEnv(manager.claudeProbeConfig("claude"))[provider.ClaudeConfigDirEnv]; ok {
		t.Errorf("a probe of the canonical home sets CLAUDE_CONFIG_DIR=%q, want it unset", got)
	}
}
