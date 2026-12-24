package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/contextpolicy"
)

func TestWindowCatalogFollowsExactSlugsAndCacheReplacement(t *testing.T) {
	user, err := provider.NewUserHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := user.Home().CodexDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "models_cache.json")
	var c WindowCatalog
	for _, tt := range []struct {
		data string
		max  int
	}{
		{`{"models":[{"slug":"future","context_window":321000,"max_context_window":1100000,"effective_context_window_percent":92}]}`, 1100000},
		{`{"models":[{"slug":"future","context_window":321000}]}`, 321000},
		{`{"models":[]}`, 0},
	} {
		if err := os.WriteFile(path, []byte(tt.data), 0600); err != nil {
			t.Fatal(err)
		}
		entries, err := c.Load(user.Home())
		l := provider.ContextLimits(entries["future"])
		if err != nil || l.Max != tt.max || len(entries["future-mini"]) != 0 || tt.max == 1100000 && l.UsablePercent != 92 {
			t.Fatalf("limits %+v, %v", l, err)
		}
	}
}
func TestContextReadUsesWorkspaceAndReportsOnlySource(t *testing.T) {
	n, err := readContext(t.Context(), func(ctx context.Context, method string, p any) (json.RawMessage, error) {
		if method != "config/read" || p.(map[string]any)["cwd"] != "workspace" || p.(map[string]any)["includeLayers"] != true {
			t.Fatalf("wrong config scope %s %v", method, p)
		}
		return json.RawMessage(`{"config":{"model_context_window":600000,"model_auto_compact_token_limit":210000},"origins":{"model_context_window":{"name":{"type":"user","file":"/private/config.toml"}}}}`), nil
	}, "workspace")
	if err != nil || n.Window != 600000 || n.Tokens != 210000 || n.WindowSource != "config.toml" {
		t.Fatalf("%+v, %v", n, err)
	}
}

func TestContextLaunchOnlyOverridesChosenFields(t *testing.T) {
	limits := contextpolicy.Limits{Base: 272000, Max: 872000}
	for _, tc := range []struct {
		p             contextpolicy.Preference
		window, limit int
	}{
		{contextpolicy.Preference{}, 0, 0},
		{contextpolicy.Preference{Window: "max", Compact: "percent", Threshold: 30}, 872000, 261600},
		{contextpolicy.Preference{Compact: "tokens", Threshold: 500000}, 0, 500000},
		{contextpolicy.Preference{Window: "base"}, 272000, 0},
		{contextpolicy.Preference{}, 0, 0},
	} {
		plan := contextpolicy.Resolve("codex", limits, contextpolicy.Native{}, contextpolicy.Layers{Thread: tc.p})
		cfg := ConfigFromOptions(provider.SessionOptions{Provider: "codex", Model: "gpt-6.3-astra", ContextWindow: 1000000, AutoCompactPercent: 90, Context: &plan, ContextLimits: limits})
		config := buildThreadParams(cfg, "")["config"].(map[string]any)
		for key, want := range map[string]int{"model_context_window": tc.window, "model_auto_compact_token_limit": tc.limit} {
			if got, ok := config[key]; ok != (want != 0) || ok && got != want {
				t.Errorf("%+v: %s=%v, want %d (zero means omitted)", tc.p, key, got, want)
			}
		}
	}
}
