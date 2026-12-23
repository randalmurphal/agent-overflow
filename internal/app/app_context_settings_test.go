package app

import (
	"testing"

	"agent-overflow/internal/claudecatalog"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provider/contextpolicy"
	"agent-overflow/internal/store"
)

// TestContextSettingsResolveWireOnlyClaudeModels is the claude-fable-5-1
// regression (2026-09-01): a model the CLI ships before the static registry
// lists it exists only in the probe-merged catalog, so the context-settings
// surface hard-failed with "unknown provider/model" while the picker happily
// listed the model. The merged entry inherits the fable-5 family windows, so
// the 200k/1M pair must resolve with the 1M default and both settings paths
// must accept either option.
func TestContextSettingsResolveWireOnlyClaudeModels(t *testing.T) {
	app := newTestAppWithStore(t)
	seedWireOnlyFable51(t, app)

	profile, err := app.GetContextSettings("claude", "claude-fable-5-1")
	if err != nil {
		t.Fatalf("GetContextSettings(claude/claude-fable-5-1): %v", err)
	}
	if len(profile.ContextWindows) != 2 {
		t.Fatalf("ContextWindows = %+v, want 200k + 1M", profile.ContextWindows)
	}
	if profile.ContextWindow != provider.ClaudeExtendedContextWindow {
		t.Fatalf("ContextWindow = %d, want the 1M family default %d", profile.ContextWindow, provider.ClaudeExtendedContextWindow)
	}

}

// seedWireOnlyFable51 stages the probe-merged catalog the way the zero-token
// account probe does: the CLI lists claude-fable-5-1, the static registry does
// not, so the merged entry is wire-only with fable-5 family windows (1M default).
func seedWireOnlyFable51(t *testing.T, app *App) {
	t.Helper()
	claudecatalog.Reset()
	t.Cleanup(claudecatalog.Reset)
	capture := claudecatalog.ModelCapture{}
	capture.Capture([]claude.WireModel{{
		Value:         "fable",
		ResolvedModel: "claude-fable-5-1",
		DisplayName:   "Fable",
	}}, nil)
	capture.Store(app.claudeProbeModelKey())
}

// The new-thread paint path and thread materialization seed a wire-only model
// from the catalog default too. The static fallback's 200k IS a supported
// option, so without the fallback re-stamp a fresh fable-5-1 thread would
// silently start at 200k while the settings modal advertised 1M.
func TestThreadDefaultsSeedWireOnlyClaudeModelFromCatalogDefault(t *testing.T) {
	app := newTestAppWithStore(t)
	seedWireOnlyFable51(t, app)

	defaults, err := app.GetThreadDefaults(CreateThreadOptions{
		ProjectID: defaultTestProjectID, Provider: "claude", Model: "claude-fable-5-1",
	})
	if err != nil {
		t.Fatalf("GetThreadDefaults(claude-fable-5-1): %v", err)
	}
	if defaults.ContextWindow != provider.ClaudeExtendedContextWindow {
		t.Fatalf("defaults ContextWindow = %d, want 1M %d", defaults.ContextWindow, provider.ClaudeExtendedContextWindow)
	}

	thread, err := app.CreateThread(t.Context(), CreateThreadOptions{
		ProjectID: defaultTestProjectID, Provider: "claude", Model: "claude-fable-5-1",
	})
	if err != nil {
		t.Fatalf("CreateThread(claude-fable-5-1): %v", err)
	}
	if thread.ContextWindow != provider.ClaudeExtendedContextWindow {
		t.Fatalf("created ContextWindow = %d, want 1M %d", thread.ContextWindow, provider.ClaudeExtendedContextWindow)
	}

	// An explicit choice is still the user's: 200k stays 200k.
	standard, err := app.CreateThread(t.Context(), CreateThreadOptions{
		ProjectID: defaultTestProjectID, Provider: "claude", Model: "claude-fable-5-1",
		ContextWindow: provider.ClaudeStandardContextWindow,
	})
	if err != nil {
		t.Fatalf("CreateThread(claude-fable-5-1, 200k): %v", err)
	}
	if standard.ContextWindow != provider.ClaudeStandardContextWindow {
		t.Fatalf("explicit ContextWindow = %d, want %d", standard.ContextWindow, provider.ClaudeStandardContextWindow)
	}

	// Per-thread context settings validate against the same merged options.
	switched, err := app.UpdateThreadContextWindow(thread.ID, provider.ClaudeStandardContextWindow)
	if err != nil {
		t.Fatalf("updateThreadContextSettings(claude-fable-5-1 → 200k): %v", err)
	}
	if switched.ContextWindow != provider.ClaudeStandardContextWindow {
		t.Fatalf("thread ContextWindow after update = %d, want %d", switched.ContextWindow, provider.ClaudeStandardContextWindow)
	}

	// So do the project's new-thread defaults, in both directions.
	updated, err := app.UpdateNewThreadDefaults(t.Context(), NewThreadDefaultsUpdate{
		ProjectID: defaultTestProjectID, Provider: "claude", Model: "claude-fable-5-1",
		ContextWindow: provider.ClaudeExtendedContextWindow,
	})
	if err != nil {
		t.Fatalf("UpdateNewThreadDefaults(claude-fable-5-1, 1M): %v", err)
	}
	if updated.ContextWindow != provider.ClaudeExtendedContextWindow {
		t.Fatalf("new-thread default ContextWindow = %d, want 1M", updated.ContextWindow)
	}
	if _, err := app.UpdateNewThreadDefaults(t.Context(), NewThreadDefaultsUpdate{
		ProjectID: defaultTestProjectID, Provider: "claude", Model: "claude-fable-5-1",
		ContextWindow: 12345,
	}); err == nil {
		t.Fatal("UpdateNewThreadDefaults accepted a window the merged catalog does not offer")
	}
}

func TestGetContextSettingsReturnsProviderModelOptions(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)

	profile, err := app.GetContextSettings("codex", "gpt-5.4")
	if err != nil {
		t.Fatalf("GetContextSettings(codex/gpt-5.4): %v", err)
	}
	if profile.ContextWindow != provider.CodexStandardContextWindow {
		t.Fatalf("ContextWindow = %d, want default %d", profile.ContextWindow, provider.CodexStandardContextWindow)
	}
	if len(profile.ContextWindows) != 2 {
		t.Fatalf("ContextWindows len = %d, want 2", len(profile.ContextWindows))
	}
	if profile.ContextWindows[0].Tokens != provider.CodexStandardContextWindow ||
		profile.ContextWindows[1].Tokens != provider.CodexExtendedContextWindow {
		t.Fatalf("ContextWindows = %+v, want codex standard + extended", profile.ContextWindows)
	}
}

// gpt-5.5 and the single-window Codex defaults (gpt-5.2) offer only the
// standard window.
func TestGetContextSettingsReturnsStandardOnlyCodexWindows(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)

	for _, model := range []string{"gpt-5.5", "gpt-5.2"} {
		t.Run(model, func(t *testing.T) {
			profile, err := app.GetContextSettings("codex", model)
			if err != nil {
				t.Fatalf("GetContextSettings(codex/%s): %v", model, err)
			}
			if profile.ContextWindow != provider.CodexStandardContextWindow {
				t.Fatalf("ContextWindow = %d, want %d", profile.ContextWindow, provider.CodexStandardContextWindow)
			}
			if len(profile.ContextWindows) != 1 || profile.ContextWindows[0].Tokens != provider.CodexStandardContextWindow {
				t.Fatalf("ContextWindows = %+v, want standard-only", profile.ContextWindows)
			}
		})
	}
}

func TestGetContextSettingsReturnsGPT56Window(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)

	for _, model := range []string{"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"} {
		t.Run(model, func(t *testing.T) {
			profile, err := app.GetContextSettings("codex", model)
			if err != nil {
				t.Fatalf("GetContextSettings(codex/%s): %v", model, err)
			}
			if profile.ContextWindow != provider.Codex56ContextWindow {
				t.Fatalf("ContextWindow = %d, want %d", profile.ContextWindow, provider.Codex56ContextWindow)
			}
			if len(profile.ContextWindows) != 1 || profile.ContextWindows[0].Label != "372k" {
				t.Fatalf("ContextWindows = %+v, want one 372k option", profile.ContextWindows)
			}
		})
	}
}

func TestGetContextSettingsClampsStaleCodexGPT55Profile(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	if err := app.store.UpsertChatModelProfile(store.ChatModelProfile{
		Provider:      "codex",
		Model:         "gpt-5.5",
		ContextWindow: provider.CodexExtendedContextWindow,
		RuntimeMode:   "default",
	}); err != nil {
		t.Fatalf("UpsertChatModelProfile: %v", err)
	}

	profile, err := app.GetContextSettings("codex", "gpt-5.5")
	if err != nil {
		t.Fatalf("GetContextSettings(codex/gpt-5.5): %v", err)
	}
	if profile.ContextWindow != provider.CodexStandardContextWindow {
		t.Fatalf("ContextWindow = %d, want %d", profile.ContextWindow, provider.CodexStandardContextWindow)
	}
	if len(profile.ContextWindows) != 1 || profile.ContextWindows[0].Tokens != provider.CodexStandardContextWindow {
		t.Fatalf("ContextWindows = %+v, want standard-only", profile.ContextWindows)
	}
}

func TestContextOverridePreservesActiveUsageAndResetsIndependently(t *testing.T) {
	app := newTestAppWithStore(t)
	th, err := createTestThread(t, app, "codex", t.TempDir(), "gpt-6.3-astra", "")
	if err != nil {
		t.Fatal(err)
	}
	usage := `{"usedTokens":123,"maxTokens":258400}`
	if err := app.store.UpdateLastTokenUsage(th.ID, usage); err != nil {
		t.Fatal(err)
	}
	pref := contextpolicy.Preference{Window: "max", Compact: "percent", Threshold: 30}
	for _, test := range []struct {
		pref          contextpolicy.Preference
		window, limit int
	}{
		{pref, 872000, 261600}, {pref, 872000, 261600}, {contextpolicy.Preference{Window: "max"}, 872000, 0}, {contextpolicy.Preference{}, 0, 0},
	} {
		got, err := app.SetThreadContext(t.Context(), th.ID, th.Model, test.pref)
		if err != nil {
			t.Fatal(err)
		}
		if got.ContextOverride != test.pref || got.LastTokenUsage != usage {
			t.Fatalf("unexpected persisted override %+v or usage %s", got.ContextOverride, got.LastTokenUsage)
		}
		opts, err := app.buildSessionOptions(app.poolModels(), got)
		if err != nil {
			t.Fatal(err)
		}
		cfg := codex.ConfigFromOptions(opts)
		if cfg.ContextWindow != test.window || cfg.AutoCompactTokenLimit != test.limit {
			t.Fatalf("settings %+v produced %d/%d", test.pref, cfg.ContextWindow, cfg.AutoCompactTokenLimit)
		}
	}
}

func TestContextResetKeepsUnknownClaudeResumeTier(t *testing.T) {
	app := newTestAppWithStore(t)
	th := testThread("thread-resumed-unlisted")
	th.Provider, th.Model = "claude", "claude-unlisted"
	th.WorkspacePath = t.TempDir()
	th.ContextWindow, th.SessionRef = 1000000, "history"
	if err := app.store.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		p    contextpolicy.Preference
		want int
	}{
		{contextpolicy.Preference{}, 1000000},
		{contextpolicy.Preference{Window: "tokens", Size: 200000}, 200000},
		{contextpolicy.Preference{}, 1000000},
	} {
		saved, err := app.SetThreadContext(t.Context(), th.ID, th.Model, tc.p)
		if err != nil {
			t.Fatal(err)
		}
		opts, err := app.buildSessionOptions(app.poolModels(), saved)
		if err != nil {
			t.Fatal(err)
		}
		if opts.Context.Window != tc.want {
			t.Fatalf("%+v: got %+v, want %d", tc.p, opts.Context, tc.want)
		}
	}
}
