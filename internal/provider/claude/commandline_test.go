package claude

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

// withTestRetention answers with no period in a test home when cfg, in a
// test that does not exercise retention, gives no answer.
func withTestRetention(cfg Config) Config {
	if cfg.Cleanup == (Cleanup{}) {
		cfg.Cleanup = CleanupDays(0)
	}
	if cfg.Home.IsZero() {
		cfg.Home = providertest.Home()
	}
	return cfg
}

// buildArgs is the session argv for tests that do not exercise retention or MCP files.
func buildArgs(cfg Config, systemPromptPath, appendSystemPromptPath string) []string {
	return buildArgsWithMCP(cfg, systemPromptPath, appendSystemPromptPath, "")
}

func buildArgsWithMCP(cfg Config, systemPromptPath, appendSystemPromptPath, mcpConfigPath string) []string {
	line, err := sessionCommandLine(withTestRetention(cfg), systemPromptPath, appendSystemPromptPath, mcpConfigPath)
	if err != nil {
		panic(err)
	}
	return line.Args()
}

func TestNewCommandLineRefusesAnUnansweredRetention(t *testing.T) {
	if _, err := NewCommandLine(Retention{}, "", "doctor"); !errors.Is(err, errNoRetention) {
		t.Fatalf("NewCommandLine(zero) error = %v, want errNoRetention", err)
	}
	if _, err := NewCommandLine(HomeRetention(provider.Home{}, 0), ""); !errors.Is(err, provider.ErrNoHome) {
		t.Fatalf("a launch in no home = %v, want ErrNoHome", err)
	}
	codexHome, err := provider.DedicatedHome(provider.Codex, "/tmp/x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewCommandLine(HomeRetention(codexHome, 0), ""); !errors.Is(err, provider.ErrNotInHome) {
		t.Fatalf("a launch in a home with no Claude directory = %v, want ErrNotInHome", err)
	}
}

// Every Claude launch path refuses to start without a Retention, before it
// starts anything.
func TestClaudeLaunchesRefuseAnUnansweredRetention(t *testing.T) {
	ctx := context.Background()
	if _, err := NewSession(ctx, "thread", Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Binary: "/nonexistent/claude", WorkDir: t.TempDir()}, func(provider.ProviderEvent) {}); !errors.Is(err, errNoRetention) {
		t.Errorf("NewSession error = %v, want errNoRetention", err)
	}
	if _, err := ProbeAccount(ctx, ProbeConfig{Reaper: procutiltest.Reaper(), Binary: "/nonexistent/claude", WorkDir: t.TempDir()}); !errors.Is(err, errNoRetention) {
		t.Errorf("ProbeAccount error = %v, want errNoRetention", err)
	}
}

func TestNewCommandLinePutsTheSettingsBlockFirst(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention Retention
		settings  string
		want      []string
	}{
		{"period alone", UserHomeRetention(90), "", []string{"--settings", `{"cleanupPeriodDays":90}`, "doctor"}},
		{"no period, no block", UserHomeRetention(0), "", []string{"doctor"}},
		{"negative period sends none", UserHomeRetention(-3), "", []string{"doctor"}},
		{"after the launch's own keys", UserHomeRetention(90), `{"fastMode":true}`, []string{"--settings", `{"fastMode":true,"cleanupPeriodDays":90}`, "doctor"}},
		{"own keys alone", UserHomeRetention(0), `{"fastMode":true}`, []string{"--settings", `{"fastMode":true}`, "doctor"}},
		{"an empty object sends none", UserHomeRetention(0), `{}`, []string{"doctor"}},
		{"no sweep carries none", NoSweepRetention(), "", []string{"doctor"}},
		{"a sign-in's home carries none", HomeRetention(namedHome("/tmp/x"), 0), "", []string{"doctor"}},
		{"a home carries its period", HomeRetention(namedHome("/tmp/x"), 90), "", []string{"--settings", `{"cleanupPeriodDays":90}`, "doctor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, err := NewCommandLine(tc.retention, tc.settings, "doctor")
			if err != nil {
				t.Fatalf("NewCommandLine: %v", err)
			}
			if got := line.Args(); !slices.Equal(got, tc.want) {
				t.Fatalf("Args = %q, want %q", got, tc.want)
			}
		})
	}
}

// Only the Retention sets the period: a block that names it is refused, as
// is one that is not a JSON object.
func TestNewCommandLineRefusesASettingsBlockItDoesNotOwn(t *testing.T) {
	for _, settings := range []string{`{"cleanupPeriodDays":7}`, `[1]`, `not json`} {
		if _, err := NewCommandLine(UserHomeRetention(90), settings); err == nil {
			t.Errorf("NewCommandLine(%q) built a command line", settings)
		}
	}
}

// Every launch clears the config-home, cross-session and task-list
// variables; a launch in a home that names its configuration directory pins
// that directory over the cleared one, and a launch in the canonical home
// pins nothing.
func TestNewCommandLineEnvironment(t *testing.T) {
	want := []provider.ReservedEnv{
		provider.ClaudeConfigDirEnv,
		provider.ClaudeSecureStorageConfigDirEnv,
		provider.ClaudeCrossSessionGateEnv,
		provider.ClaudePeerSessionNameEnv,
		provider.ClaudeTaskListIDEnv,
	}
	custom := map[string]string{"A": "1"}
	canonical, err := provider.CanonicalHome("/home/someone")
	if err != nil {
		t.Fatal(err)
	}
	for _, retention := range []Retention{UserHomeRetention(90), NoSweepRetention(), HomeRetention(namedHome("/tmp/x"), 0), HomeRetention(canonical, 90)} {
		line, err := NewCommandLine(retention, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := line.Env(provider.EnvInput{Custom: custom}); !slices.Equal(got.Clears, want) || got.Custom["A"] != "1" {
			t.Errorf("%+v Env = %+v, want the custom environment with clears %v", retention, got, want)
		}
	}
	user, _ := NewCommandLine(UserHomeRetention(0), "")
	if got := user.Env(provider.EnvInput{}); got.Pins != nil {
		t.Errorf("user-home Env pins %v, want none", got.Pins)
	}
	inCanonical, _ := NewCommandLine(HomeRetention(canonical, 90), "")
	if got := inCanonical.Env(provider.EnvInput{}); got.Pins != nil {
		t.Errorf("canonical-home Env pins %v, want none", got.Pins)
	}
	named, _ := NewCommandLine(HomeRetention(namedHome("/tmp/x"), 0), "")
	if got := named.Env(provider.EnvInput{}); len(got.Pins) != 1 || got.Pins[provider.ClaudeConfigDirEnv] != "/tmp/x" {
		t.Errorf("named-home Env pins %v, want CLAUDE_CONFIG_DIR=/tmp/x", got.Pins)
	}
	if strings.Contains(strings.Join(named.Args(), " "), "--settings") {
		t.Error("a sign-in's home sent a settings block")
	}
}

// namedHome is the Claude home whose configuration directory is dir.
func namedHome(dir string) provider.Home {
	home, err := provider.DedicatedHome(provider.Claude, dir)
	if err != nil {
		panic(err)
	}
	return home
}
