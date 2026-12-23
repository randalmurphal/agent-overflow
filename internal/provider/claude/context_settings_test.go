package claude

import (
	"os"
	"path/filepath"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/contextpolicy"
)

func TestContextSettingsIndependentLayers(t *testing.T) {
	user, err := provider.NewUserHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := user.Home()
	dir, err := home.ClaudeConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	write := func(dir, name, data string) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(dir, "settings.json", `{"env":{"CLAUDE_CODE_AUTO_COMPACT_WINDOW":"500000","CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"35"}}`)
	write(filepath.Join(cwd, ".claude"), "settings.local.json", `{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"42"}}`)
	cfg, err := ReadContextSettings(home, cwd)
	if err != nil {
		t.Fatal(err)
	}
	n := cfg.ForModel("test")
	if n.Window != 500000 || n.Percent != 42 || n.WindowSource != "settings.json" || n.CompactSource != "Project settings.local.json" {
		t.Fatalf("%+v", n)
	}
	for _, test := range []struct {
		p      contextpolicy.Preference
		w, pct string
	}{
		{contextpolicy.Preference{}, "", ""},
		{contextpolicy.Preference{Window: "tokens", Size: 600000}, "600000", ""},
		{contextpolicy.Preference{Compact: "percent", Threshold: 35}, "", "35"},
	} {
		plan := contextpolicy.Resolve("claude", contextpolicy.Limits{Max: 1000000}, n, contextpolicy.Layers{Provider: test.p})
		env := inlineSettingsEnvForCLI(ConfigFromOptions(provider.SessionOptions{Model: "test", Context: &plan}))
		if env[claudeAutoCompactPctEnv] != test.pct || env[claudeAutoCompactWindowEnv] != test.w {
			t.Fatalf("%+v sent %+v", test.p, env)
		}
	}
}

func TestContextPercentWithDefaultExtendedModel(t *testing.T) {
	limits := contextpolicy.Limits{Base: 1000000, Max: 1000000}
	for _, pct := range []int{0, 45, 0} {
		var p contextpolicy.Preference
		if pct > 0 {
			p = contextpolicy.Preference{Compact: "percent", Threshold: pct}
		}
		r := contextpolicy.Resolve("claude", limits, contextpolicy.Native{}, contextpolicy.Layers{Thread: p})
		cfg := ConfigFromOptions(provider.SessionOptions{Model: "claude-opus-4-7", Context: &r, ContextLimits: limits})
		env := ContextEnv(cfg)
		if cfg.Model != "claude-opus-4-7[1m]" || cfg.ExplicitWindow || (pct == 0 && len(env) != 0) || (pct > 0 && (env[claudeAutoCompactWindowEnv] != "1000000" || env[claudeAutoCompactPctEnv] != "45")) {
			t.Fatalf("percent %d: %s %+v", pct, cfg.Model, env)
		}
	}
}
