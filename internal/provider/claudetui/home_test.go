package claudetui

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/testutil/waitfor"
)

// A terminal session refuses a config that names no provider home before
// anything is spawned: the binary below does not exist, so a launch that
// went ahead would fail with a spawn error instead.
func TestNewSessionRefusesAConfigWithNoHome(t *testing.T) {
	t.Parallel()
	_, err := NewSession(t.Context(), testThread, Config{
		Binary:    filepath.Join(t.TempDir(), "must-not-spawn"),
		WorkDir:   t.TempDir(),
		Reaper:    procutiltest.Reaper(),
		Retention: claude.UserHomeRetention(0),
	}, func(provider.ProviderEvent) {})
	if !errors.Is(err, provider.ErrNoHome) {
		t.Fatalf("NewSession error = %v, want provider.ErrNoHome", err)
	}
}

// The terminal CLI inherits its home from the environment: Config.Home
// chooses where Agent Overflow reads and writes the session's files, not the
// home the process runs under. In an ordinary boot the two are one
// directory; in a keep-home boot HOME stays elsewhere and the child follows
// HOME. A later change that launches the child on Config.Home changes this
// on purpose.
func TestTerminalChildInheritsHOME(t *testing.T) {
	filesHome, err := provider.CanonicalHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, processHome := range map[string]string{
		"ordinary boot":  filesHome.Dir(),
		"keep-home boot": t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", processHome)
			// The launch clears a config home this process has, so the child
			// never sees one Agent Overflow did not choose.
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "sentinel"))
			capture := filepath.Join(t.TempDir(), "child-home")
			cfg := tuiExitConfig(t, `#!/bin/sh
printf '%s|%s\n' "$HOME" "${CLAUDE_CONFIG_DIR-unset}" > "$CAPTURE_FILE.tmp" && mv "$CAPTURE_FILE.tmp" "$CAPTURE_FILE"
read line
`, t.TempDir())
			cfg.Home = filesHome
			cfg.Env = provider.EnvInput{Custom: map[string]string{"CAPTURE_FILE": capture}}
			s, err := NewSession(t.Context(), testThread, cfg, func(provider.ProviderEvent) {})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			var got []byte
			waitfor.Until(t, "the child to report its home", func() bool {
				got, err = os.ReadFile(capture)
				return err == nil
			})
			if want := processHome + "|unset\n"; string(got) != want {
				t.Fatalf("child HOME|CLAUDE_CONFIG_DIR = %q, want %q", got, want)
			}
		})
	}
}
