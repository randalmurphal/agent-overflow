package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/claudecatalog"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
)

// seedClaudeWire stores one probe answer under the app's Claude identity, the
// way the account probe's capture does. Tests using it are not parallel: the
// probe catalog is process-wide.
func seedClaudeWire(t *testing.T, app *App, wire []claude.WireModel) {
	t.Helper()
	claudecatalog.Reset()
	t.Cleanup(claudecatalog.Reset)
	capture := claudecatalog.ModelCapture{}
	capture.Capture(wire, nil)
	capture.Store(app.claudeProbeModelKey())
}

// A model the CLI's latest answer omits leaves the picker unless a thread ran
// it recently; either way it still resolves capabilities for threads on it.
// The picker's answer tells the two facts apart: unlisted is the picker's
// visibility, the meaning every released frontend filters on, so a model
// kept by recent use is not unlisted; providerUnlisted is the provider's
// own evidence, which a withdrawal warning reads.
func TestGetModelsForProviderKeepsRecentlyUsedModelsListed(t *testing.T) {
	app := newTestAppWithStore(t)
	seedClaudeWire(t, app, []claude.WireModel{
		{Value: "default", ResolvedModel: "claude-opus-5"},
		{Value: "claude-opus-5", ResolvedModel: "claude-opus-5"},
	})
	now := time.Now()
	if err := app.store.AppendUsage([]store.UsageLedgerRow{
		{CreatedAt: now.UnixMilli(), ThreadID: "t-recent", Session: usageSessionOf(t, app.store, "t-recent"), TurnID: "1", Provider: "claude", Model: "claude-opus-4-7[1m]"},
		{CreatedAt: now.Add(-recentModelUseWindow - time.Hour).UnixMilli(), ThreadID: "t-old", Session: usageSessionOf(t, app.store, "t-old"), TurnID: "1", Provider: "claude", Model: "claude-opus-4-6"},
	}); err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}

	catalog, err := app.GetModelsForProvider(string(provider.Claude))
	if err != nil {
		t.Fatalf("GetModelsForProvider: %v", err)
	}
	// The answer as JSON, the only form a frontend sees.
	encoded, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	type row struct{ unlisted, providerUnlisted bool }
	rows := map[string]row{}
	for _, m := range wire.Models {
		slug, _ := m["slug"].(string)
		unlisted, _ := m["unlisted"].(bool)
		providerUnlisted, _ := m["providerUnlisted"].(bool)
		rows[slug] = row{unlisted, providerUnlisted}
		if _, present := m["recentlyUsed"]; present {
			t.Errorf("%s carries recentlyUsed, which no frontend reads", slug)
		}
	}
	for slug, want := range map[string]row{
		"claude-opus-5":   {false, false}, // listed by the CLI
		"claude-opus-4-7": {false, true},  // omitted, but ran within the window
		"claude-opus-4-6": {true, true},   // omitted, last ran before the window
		"claude-opus-4-8": {true, true},   // omitted, never ran
	} {
		got, ok := rows[slug]
		if !ok {
			t.Errorf("%s missing from the served catalog; it must stay for capability lookup", slug)
			continue
		}
		if got != want {
			t.Errorf("%s (unlisted, providerUnlisted) = %+v, want %+v", slug, got, want)
		}
	}
	if _, found := app.poolModels().modelInfoWithoutLiveCodex(string(provider.Claude), "claude-opus-4-6"); !found {
		t.Error("an unlisted model no longer resolves capabilities")
	}
}

// The picker keeps a model a thread ran this week, but that is the picker's
// policy, not the provider offering it: a family profile, a family spawn and
// text generation resolve from what the provider lists, so the CLI listing
// only Haiku 4.5 runs Haiku 4.5 though Haiku 5.5 ran yesterday. The picker
// still shows Haiku 5.5, and text generation reads no usage ledger.
func TestAFamilyNeverRunsAModelOnlyThePickerKeeps(t *testing.T) {
	app := newTestAppWithStore(t)
	resetProviderBinarySettings(t, app)
	app.lookPathFn = fakeLookPath("claude")
	seedClaudeWire(t, app, []claude.WireModel{
		{Value: "default", ResolvedModel: "claude-opus-5"},
		{Value: "haiku", ResolvedModel: "claude-haiku-4-5"},
	})
	if err := app.store.AppendUsage([]store.UsageLedgerRow{
		{CreatedAt: time.Now().Add(-24 * time.Hour).UnixMilli(), ThreadID: "t-recent", Session: usageSessionOf(t, app.store, "t-recent"), TurnID: "1", Provider: "claude", Model: "claude-haiku-5-5"},
	}); err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}

	picker, err := app.GetModelsForProvider(string(provider.Claude))
	if err != nil {
		t.Fatal(err)
	}
	if index := slices.IndexFunc(picker.Models, func(m provider.ModelInfo) bool { return m.Slug == "claude-haiku-5-5" }); index < 0 ||
		picker.Models[index].Unlisted || !picker.Models[index].ProviderUnlisted {
		t.Errorf("picker rows %+v, want claude-haiku-5-5 unlisted by the provider and kept for recent use", picker.Models)
	}

	checks, err := app.CheckAgentProfiles(context.Background(), []settings.AgentProfile{
		{Name: "Haiku", UseFor: "Small things.", Provider: "claude", Model: "claude-haiku"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if checks[0].Runs != "claude-haiku-4-5" {
		t.Errorf("the Haiku profile runs %+v, want claude-haiku-4-5", checks[0])
	}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	// With no store a ledger read fails loudly in the log, so a read shows
	// here.
	saved := app.store
	app.store = nil
	cfg, ok := app.resolveTextGenerationConfigFor(context.Background(), string(provider.Claude))
	app.store = saved
	if !ok || cfg.Model != "claude-haiku-4-5" {
		t.Errorf("text generation runs %q (ok %v), want claude-haiku-4-5", cfg.Model, ok)
	}
	if strings.Contains(logged.String(), "recent usage") {
		t.Errorf("text generation read the usage ledger: %s", logged.String())
	}
}

// A new thread with no remembered choice starts on the model the CLI names as
// its default, and thread_options reports only listed models with that
// default, while a spawn naming an unlisted model is still accepted.
func TestProviderDefaultAndListedOptionsFollowTheCLI(t *testing.T) {
	app := newTestAppWithStore(t)
	seedClaudeWire(t, app, []claude.WireModel{
		{Value: "default", ResolvedModel: "claude-opus-4-8[1m]"},
		{Value: "claude-sonnet-5", ResolvedModel: "claude-sonnet-5"},
		{Value: "opus", ResolvedModel: "claude-opus-4-8"},
	})

	if got := app.poolModels().defaultModelForProvider(string(provider.Claude)); got != "claude-opus-4-8" {
		t.Fatalf("defaultModelForProvider = %q, want the CLI default claude-opus-4-8", got)
	}
	if got := app.poolModels().fallbackChatModelProfile(string(provider.Claude), "").Model; got != "claude-opus-4-8" {
		t.Fatalf("fallback profile model = %q, want claude-opus-4-8", got)
	}

	option, err := threadToolsApp{app: app}.providerOption(string(provider.Claude))
	if err != nil {
		t.Fatalf("providerOption: %v", err)
	}
	var got []string
	for _, m := range option.Models {
		got = append(got, m.Slug)
	}
	// CLI order: the default row resolves to opus-4-8 and comes first.
	if len(got) != 2 || got[0] != "claude-opus-4-8" || got[1] != "claude-sonnet-5" {
		t.Fatalf("thread_options models = %v, want [claude-opus-4-8 claude-sonnet-5]", got)
	}
	if option.DefaultModel != "claude-opus-4-8" {
		t.Fatalf("thread_options default = %q, want claude-opus-4-8", option.DefaultModel)
	}
	if err := app.poolModels().validateModelChoice(string(provider.Claude), "claude-opus-4-5"); err != nil {
		t.Fatalf("an unlisted model was refused as input: %v", err)
	}
	// An agent spawn or fork naming an unlisted model a thread runs is
	// accepted, though thread_options does not offer it.
	opts := CreateThreadOptions{Provider: string(provider.Claude)}
	if err := (threadToolsApp{app: app}).applySpawnModel(context.Background(), &opts, threadtools.SpawnCall{Model: "claude-opus-4-7"}); err != nil {
		t.Fatalf("spawn on an unlisted model refused: %v", err)
	}
	if opts.Model != "claude-opus-4-7" {
		t.Fatalf("spawn model = %q, want claude-opus-4-7", opts.Model)
	}
}

// With no CLI answer the shipped catalog stands and nothing is hidden.
func TestGetModelsForProviderBeforeAnyAnswerListsTheShippedCatalog(t *testing.T) {
	claudecatalog.Reset()
	t.Cleanup(claudecatalog.Reset)
	app := newTestAppWithStore(t)
	catalog, err := app.GetModelsForProvider(string(provider.Claude))
	if err != nil {
		t.Fatalf("GetModelsForProvider: %v", err)
	}
	if catalog.Provenance != provider.CatalogShipped {
		t.Fatalf("provenance = %q, want shipped", catalog.Provenance)
	}
	for _, m := range catalog.Models {
		if m.Unlisted || m.ProviderUnlisted {
			t.Fatalf("%s unlisted with no CLI answer", m.Slug)
		}
	}
	if got := app.poolModels().defaultModelForProvider(string(provider.Claude)); got != provider.ClaudeModels[0].Slug {
		t.Fatalf("default with no answer = %q, want the shipped head %q", got, provider.ClaudeModels[0].Slug)
	}
}

// A startup Claude probe that fails is retried until one succeeds, and the
// model list that success reports reaches the served catalog. Not parallel:
// it resets process-wide caches.
func TestStartupClaudeProbeRetriesUntilTheModelListArrives(t *testing.T) {
	resetClaudeProbeCacheForTest(t)
	app := newTestAppWithStore(t)
	app.claudeStartupProbeBackoffForTest = []time.Duration{10 * time.Millisecond}
	// A failed attempt must not emit provider:status: the frontend drops its
	// cached model list on every provider-wide status frame, so a retry
	// that emitted would blank the picker on each tick.
	var statuses atomic.Int32
	app.setTestEmitHook(func(name string, _ any) {
		if name == "provider:status" {
			statuses.Add(1)
		}
	})
	dir := t.TempDir()
	binary := filepath.Join(dir, "claude")
	attempts := filepath.Join(dir, "attempts")
	// Fails twice (no answer), then answers initialize with a model list.
	response := `{"type":"control_response","response":{"subtype":"success","request_id":"ao-probe-init",` +
		`"response":{"account":{"subscriptionType":"pro","tokenSource":"oauth"},` +
		`"models":[{"value":"default","resolvedModel":"claude-opus-4-8"},{"value":"claude-opus-4-8","resolvedModel":"claude-opus-4-8"}]}}}`
	writeProviderBinaryFile(t, binary,
		"echo x >> '"+attempts+"'\n"+
			"[ \"$(wc -l < '"+attempts+"')\" -le 2 ] && exit 1\n"+
			"read -r _ || true\nprintf '%s\\n' '"+response+"'\nexit 0")
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set claude binary: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if !app.retryClaudeStartupProbe(ctx) {
		t.Fatal("retry loop gave up before the probe succeeded")
	}
	data, err := os.ReadFile(attempts)
	if err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	if n := strings.Count(string(data), "x"); n != 3 {
		t.Fatalf("probe ran %d times, want 3 (two failures, one success)", n)
	}
	if n := statuses.Load(); n != 0 {
		t.Fatalf("failed probe attempts emitted %d provider:status frames, want none", n)
	}
	if got := app.poolModels().defaultModelForProvider(string(provider.Claude)); got != "claude-opus-4-8" {
		t.Fatalf("default after the retried probe = %q, want the CLI default claude-opus-4-8", got)
	}
}

// With no binary installed the loop spawns nothing and still exits on cancel.
func TestStartupClaudeProbeRetryWaitsForAnInstalledBinary(t *testing.T) {
	resetClaudeProbeCacheForTest(t)
	app := newTestAppWithStore(t)
	app.claudeStartupProbeBackoffForTest = []time.Duration{5 * time.Millisecond}
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": filepath.Join(t.TempDir(), "missing")}); err != nil {
		t.Fatalf("set claude binary: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if app.retryClaudeStartupProbe(ctx) {
		t.Fatal("a missing binary reported a successful probe")
	}
}
