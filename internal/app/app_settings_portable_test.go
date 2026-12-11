package app

import (
	"context"
	"slices"
	"testing"

	"agent-overflow/internal/transport"
)

func TestExportPortableSettingsReturnsOnlyTheAllowlist(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	if _, err := app.UpdateSettings(context.Background(), map[string]any{
		"accountAutoSwitchThreshold": 77,
		"commitMessageStyleCustom":   "private prose",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := app.ExportPortableSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Values["accountAutoSwitchThreshold"] != float64(77) {
		t.Fatalf("threshold = %v", got.Values["accountAutoSwitchThreshold"])
	}
	for _, key := range []string{"commitMessageStyleCustom", "editor", "network", "claudeCustomEnv", "backgroundGitFetch"} {
		if _, ok := got.Values[key]; ok {
			t.Errorf("exported %s", key)
		}
	}
}

// TestApplyPortableSettingsWritesOnceThroughTheSettingsPath: one copy is one
// validated write with one user-tier broadcast, and a key this release lacks
// is named back instead of failing the copy.
func TestApplyPortableSettingsWritesOnceThroughTheSettingsPath(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	broadcasts := captureSettingsBroadcasts(t, app)

	got, err := app.ApplyPortableSettings(context.Background(), map[string]any{
		"accountAutoSwitchThreshold": 66,
		"agentGuideEnabled":          false,
		"futureOnlyKey":              true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Applied, []string{"accountAutoSwitchThreshold", "agentGuideEnabled"}) || !slices.Equal(got.Skipped, []string{"futureOnlyKey"}) {
		t.Fatalf("result = %+v", got)
	}
	current := app.currentSettings()
	if current.AccountAutoSwitchThreshold != 66 || current.AgentGuideEnabled {
		t.Fatalf("not applied: threshold=%d guide=%v", current.AccountAutoSwitchThreshold, current.AgentGuideEnabled)
	}
	if len(broadcasts.events) != 1 || broadcasts.events[0].Tier != "user" {
		t.Fatalf("broadcasts = %+v, want one user-tier frame", broadcasts.events)
	}
}

// TestApplyPortableSettingsRefusesTheWholeCopy: an invalid value or a key
// that is not portable leaves every other value as it was.
func TestApplyPortableSettingsRefusesTheWholeCopy(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	before := app.currentSettings()
	for name, values := range map[string]map[string]any{
		"invalid value":    {"accountAutoSwitchThreshold": 5, "agentGuideEnabled": !before.AgentGuideEnabled},
		"not portable":     {"editor": map[string]any{"preference": "/bin/sh"}, "agentGuideEnabled": !before.AgentGuideEnabled},
		"host-tier secret": {"claudeCustomEnv": map[string]any{}, "agentGuideEnabled": !before.AgentGuideEnabled},
	} {
		if _, err := app.ApplyPortableSettings(context.Background(), values); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if app.currentSettings().AgentGuideEnabled != before.AgentGuideEnabled {
			t.Fatalf("%s: a refused copy changed agentGuideEnabled", name)
		}
	}
}

// TestApplyPortableSettingsNeedsSettingsWrite: the copy goes through the
// per-key tier gate, so a session without settings:write is refused before
// anything is written.
func TestApplyPortableSettingsNeedsSettingsWrite(t *testing.T) {
	t.Parallel()
	app, full, limited := settingsTierApp(t)
	before := app.currentSettings()
	_, err := app.ApplyPortableSettings(callFrom(limited, false), map[string]any{"agentGuideEnabled": !before.AgentGuideEnabled})
	wantScopeRefusal(t, err, transport.ScopeSettingsWrite)
	if app.currentSettings().AgentGuideEnabled != before.AgentGuideEnabled {
		t.Fatal("a refused copy was written")
	}
	if _, err := app.ApplyPortableSettings(callFrom(full, false), map[string]any{"agentGuideEnabled": !before.AgentGuideEnabled}); err != nil {
		t.Fatalf("a session holding settings:write: %v", err)
	}
}
