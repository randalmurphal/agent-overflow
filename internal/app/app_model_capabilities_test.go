package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"agent-overflow/internal/codexmodels"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/providerdiscoveryapp"
	"agent-overflow/internal/store"
)

func TestModelCapabilitiesUseKnownCodexCatalog(t *testing.T) {
	t.Parallel()
	app := appWithCodexModelCatalog(t, func(_ context.Context, _ string, _ procutil.Reaper) ([]provider.ModelInfo, error) {
		return []provider.ModelInfo{{
			Slug:     "gpt-5.5",
			Provider: string(provider.Codex),
			ReasoningEfforts: []provider.ReasoningEffortOption{
				{Slug: "ultra", Default: true},
				{Slug: "future-effort"},
			},
		}}, nil
	})

	if app.poolModels().supportsFastModeForModel(string(provider.Codex), "gpt-5.5") {
		t.Fatal("live model without priority service tier should override static fast-mode support")
	}
	if !app.poolModels().reasoningEffortSupportedForModel(string(provider.Codex), "gpt-5.5", "ultra") {
		t.Fatal("live model should support its advertised reasoning effort")
	}
	if app.poolModels().reasoningEffortSupportedForModel(string(provider.Codex), "gpt-5.5", "high") {
		t.Fatal("live model should reject a statically supported but unadvertised effort")
	}
	if app.poolModels().reasoningEffortSupportedForModel(string(provider.Codex), "gpt-5.5", "future-effort") {
		t.Fatal("live model should reject effort slugs the app cannot preserve")
	}
	if !app.poolModels().supportsFastModeForModel(string(provider.Codex), "gpt-5.4") {
		t.Fatal("model omitted by successful live catalog should retain static fast-mode fallback")
	}
	if !app.poolModels().reasoningEffortSupportedForModel(string(provider.Codex), "gpt-5.4", "high") {
		t.Fatal("model omitted by successful live catalog should retain static effort fallback")
	}

	profile := app.poolModels().sanitizeChatModelProfile(store.ChatModelProfile{
		Provider:        string(provider.Codex),
		Model:           "gpt-5.5",
		ReasoningEffort: "high",
		FastMode:        true,
	})
	if profile.ReasoningEffort != "high" || !profile.FastMode {
		t.Fatalf("sanitized profile = %+v, want the remembered selection unchanged", profile)
	}
}

func TestModelCapabilitiesFallBackWhenCodexCatalogFails(t *testing.T) {
	t.Parallel()
	app := appWithCodexModelCatalog(t, func(_ context.Context, _ string, _ procutil.Reaper) ([]provider.ModelInfo, error) {
		return nil, errors.New("codex unavailable")
	})

	if !app.poolModels().supportsFastModeForModel(string(provider.Codex), "gpt-5.5") {
		t.Fatal("catalog failure should preserve static fast-mode support")
	}
	if !app.poolModels().reasoningEffortSupportedForModel(string(provider.Codex), "gpt-5.5", "high") {
		t.Fatal("catalog failure should preserve static reasoning efforts")
	}
}

// TestFastModeTierIDForModelReadsTheCatalogTier pins the resolver every session
// build asks. Empty is the "no catalog opinion" answer for both an unresolved
// slug and a provider with no tier concept — the Codex translator turns that
// into the legacy `priority` id rather than dropping fast mode.
func TestFastModeTierIDForModelReadsTheCatalogTier(t *testing.T) {
	t.Parallel()
	app := appWithCodexModelCatalog(t, func(_ context.Context, _ string, _ procutil.Reaper) ([]provider.ModelInfo, error) {
		return []provider.ModelInfo{
			{
				Slug:         "gpt-fast",
				Provider:     string(provider.Codex),
				Capabilities: []string{provider.ModelCapabilityFastMode},
				FastModeTier: &provider.FastModeTier{ID: "turbo", Name: "Turbo"},
			},
			{Slug: "gpt-plain", Provider: string(provider.Codex)},
		}, nil
	})

	if got := app.poolModels().fastModeTierIDForModel(string(provider.Codex), "gpt-fast"); got != "turbo" {
		t.Errorf("fastModeTierIDForModel(gpt-fast) = %q, want turbo", got)
	}
	if got := app.poolModels().fastModeTierIDForModel(string(provider.Codex), "gpt-plain"); got != "" {
		t.Errorf("fastModeTierIDForModel(gpt-plain) = %q, want empty", got)
	}
	if got := app.poolModels().fastModeTierIDForModel(string(provider.Codex), "gpt-unknown"); got != "" {
		t.Errorf("fastModeTierIDForModel(gpt-unknown) = %q, want empty", got)
	}
	// Claude declares no tiers at all; the capability marker is its whole
	// fast-mode answer and this resolver must stay silent for it.
	if got := app.poolModels().fastModeTierIDForModel(string(provider.Claude), "claude-opus-5"); got != "" {
		t.Errorf("fastModeTierIDForModel(claude-opus-5) = %q, want empty", got)
	}
}

// TestBuildSessionOptionsStampsTheFastModeTier proves the resolver is actually
// wired into the ONE SessionOptions construction site. Both the spawn path and
// the live-config reconciler go through buildSessionOptions, so if it ever
// stopped stamping the tier, a reconcile would diff a resolved id against an
// unresolved one and flap the session's serviceTier on every pass.
func TestBuildSessionOptionsStampsTheFastModeTier(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	// newTestAppWithStore installs a deliberately-failing model lister; replace
	// that test-only cache with the catalog this test asserts against.
	app.providerDiscoveryCaches.CodexModels = codexmodels.NewWith(time.Minute, func(context.Context, string, procutil.Reaper) ([]provider.ModelInfo, error) {
		return []provider.ModelInfo{{
			Slug:         "gpt-fast",
			Provider:     string(provider.Codex),
			Capabilities: []string{provider.ModelCapabilityFastMode},
			FastModeTier: &provider.FastModeTier{ID: "turbo", Name: "Turbo"},
			ReasoningEfforts: []provider.ReasoningEffortOption{
				{Slug: string(provider.EffortHigh), Default: true},
			},
		}}, nil
	}, time.Now)

	if _, err := app.GetModelsForProvider("codex"); err != nil {
		t.Fatal(err)
	}

	thread := testThread("thread-fast-mode-tier")
	thread.Provider = string(provider.Codex)
	thread.Model = "gpt-fast"
	thread.ReasoningEffort = string(provider.EffortHigh)
	thread.FastMode = true
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	stored, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}

	opts, err := app.buildSessionOptions(app.poolModels(), app.poolModels().sanitizeThreadModelSettings(stored))
	if err != nil {
		t.Fatalf("buildSessionOptions() error = %v", err)
	}
	if !opts.FastMode {
		t.Fatalf("FastMode = false, want the stored flag preserved")
	}
	if opts.FastModeTierID != "turbo" {
		t.Fatalf("FastModeTierID = %q, want turbo", opts.FastModeTierID)
	}
	if got := codex.ConfigFromOptions(opts).ServiceTier; got != "turbo" {
		t.Fatalf("ServiceTier = %q, want turbo on the wire", got)
	}
}

func appWithCodexModelCatalog(t *testing.T, list codexmodels.Lister) *App {
	t.Helper()
	app := &App{}
	defaultCaches := providerdiscoveryapp.DefaultCaches()
	app.providerDiscoveryCaches = &providerdiscoveryapp.Caches{
		Claude:      defaultCaches.Claude,
		Codex:       defaultCaches.Codex,
		CodexModels: codexmodels.NewWith(time.Minute, list, time.Now),
	}
	if _, err := app.GetModelsForProvider("codex"); err != nil {
		t.Logf("injected catalog failure: %v", err)
	}
	return app
}
