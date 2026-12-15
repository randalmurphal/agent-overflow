package claude

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// A Claude session refuses a config that names no provider home before
// anything is spawned, and so does a home with no Claude directory (a
// dedicated Codex home): the binary below does not exist, so a launch that
// went ahead would fail with a spawn error instead.
func TestNewSessionRefusesAConfigWithNoClaudeHome(t *testing.T) {
	t.Parallel()
	codexHome, err := provider.DedicatedHome(provider.Codex, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		home provider.Home
		want error
	}{
		"no home":      {provider.Home{}, provider.ErrNoHome},
		"a Codex home": {codexHome, provider.ErrNotInHome},
	} {
		_, err := NewSession(t.Context(), testThread, Config{
			Home:    tc.home,
			Binary:  filepath.Join(t.TempDir(), "must-not-spawn"),
			WorkDir: t.TempDir(),
			Reaper:  procutiltest.Reaper(),
			Cleanup: CleanupDays(0),
		}, func(provider.ProviderEvent) {})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: NewSession error = %v, want %v", name, err, tc.want)
		}
	}
}

// The CLI inherits its home from the environment: Config.Home chooses where
// Agent Overflow reads and writes the session's files, not the home the
// process runs under. In an ordinary boot the two are one directory; in a
// keep-home boot HOME stays elsewhere and the child follows HOME. A later
// change that launches the child on Config.Home changes this on purpose.
func TestSessionChildInheritsHOME(t *testing.T) {
	filesDir := t.TempDir()
	filesHome, err := provider.CanonicalHome(filesDir)
	if err != nil {
		t.Fatal(err)
	}
	for name, processHome := range map[string]string{
		"ordinary boot":  filesDir,
		"keep-home boot": t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", processHome)
			// The launch clears a config home this process has, so the child
			// never sees one Agent Overflow did not choose.
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "sentinel"))
			capture := filepath.Join(t.TempDir(), "child-home")
			s, err := NewSession(t.Context(), testThread, Config{
				Home:    filesHome,
				Binary:  mockexec.Write(t, filepath.Join(t.TempDir(), "claude"), childHomeScript),
				WorkDir: t.TempDir(),
				Reaper:  procutiltest.Reaper(),
				Cleanup: CleanupDays(0),
				Env:     provider.EnvInput{Custom: map[string]string{"CAPTURE_FILE": capture}},
			}, func(provider.ProviderEvent) {})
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

// childHomeScript reports the home a launched child received, then waits
// for its input to close.
const childHomeScript = `#!/bin/sh
printf '%s|%s\n' "$HOME" "${CLAUDE_CONFIG_DIR-unset}" > "$CAPTURE_FILE.tmp" && mv "$CAPTURE_FILE.tmp" "$CAPTURE_FILE"
cat >/dev/null
`

// dedicatedMirror is a dedicated home and its mirror, for a new workspace,
// of a main home that loads two plugins and holds one user-scope MCP server.
func dedicatedMirror(t *testing.T) (home provider.Home, mirror claudeconfig.Mirror, workspace string) {
	t.Helper()
	workspace = t.TempDir()
	home, mirror = dedicatedMirrorFor(t, workspace)
	return home, mirror, workspace
}

// dedicatedMirrorFor is dedicatedMirror for workspace, in a new dedicated
// home.
func dedicatedMirrorFor(t *testing.T, workspace string) (home provider.Home, mirror claudeconfig.Mirror) {
	t.Helper()
	mainRoot, dir := t.TempDir(), t.TempDir()
	mainDir := filepath.Join(mainRoot, ".claude")
	for path, body := range map[string]string{
		filepath.Join(mainDir, "settings.json"):                     `{"enabledPlugins": {"on@market": true, "two@market": true}}`,
		filepath.Join(mainDir, "plugins", "installed_plugins.json"): `{"plugins": {"on@market": [{"scope": "user", "installPath": "/plugins/on"}], "two@market": [{"scope": "user", "installPath": "/plugins/two"}]}}`,
		filepath.Join(mainRoot, ".claude.json"):                     `{"mcpServers": {"main-user": {"command": "u"}}}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	home, err := provider.DedicatedHome(provider.Claude, dir)
	if err != nil {
		t.Fatal(err)
	}
	main, err := claudeconfig.New(filepath.Join(mainRoot, ".claude.json"), mainDir)
	if err != nil {
		t.Fatal(err)
	}
	into, err := claudeconfig.New(filepath.Join(dir, ".claude.json"), dir)
	if err != nil {
		t.Fatal(err)
	}
	if mirror, err = main.MirrorInto(into, workspace, provider.ClaudeOtherLogins.Covers); err != nil {
		t.Fatal(err)
	}
	return home, mirror
}

// A session in a dedicated home starts only with that home's mirror of the
// main home, and a mirror in any other home is refused, before anything is
// spawned.
func TestNewSessionRefusesAMirrorOfAnotherHome(t *testing.T) {
	t.Parallel()
	home, mirror, workspace := dedicatedMirror(t)
	_, other := dedicatedMirrorFor(t, workspace)
	for name, tc := range map[string]struct {
		home    provider.Home
		mirror  claudeconfig.Mirror
		workDir string
	}{
		"a dedicated home without a mirror":         {home, claudeconfig.Mirror{}, workspace},
		"a dedicated home with another mirror":      {home, other, workspace},
		"a dedicated home with another workspace's": {home, mirror, t.TempDir()},
		"the canonical home with a mirror":          {providertest.Home(), mirror, workspace},
	} {
		_, err := NewSession(t.Context(), testThread, Config{
			Home:           tc.home,
			MainHomeMirror: tc.mirror,
			Binary:         filepath.Join(t.TempDir(), "must-not-spawn"),
			WorkDir:        tc.workDir,
			Reaper:         procutiltest.Reaper(),
			Cleanup:        CleanupDays(0),
		}, func(provider.ProviderEvent) {})
		if err == nil || !strings.Contains(err.Error(), "mirror") {
			t.Errorf("%s: NewSession error = %v, want the mirror refused", name, err)
		}
	}
}

// A mirror's plugins reach argv as one --plugin-dir each, and its servers
// join the session's own in the --mcp-config file; a mirrored server with
// the name of one of the session's own is refused.
func TestASessionCarriesItsMirror(t *testing.T) {
	t.Parallel()
	home, mirror, workspace := dedicatedMirror(t)
	cfg := Config{Home: home, WorkDir: workspace, MainHomeMirror: mirror, MCPServers: map[string]any{"ao-own": map[string]any{"url": "http://127.0.0.1/mcp"}}}
	args := strings.Join(sessionArgs(cfg, "", "", ""), " ")
	for _, want := range []string{"--plugin-dir /plugins/on", "--plugin-dir /plugins/two"} {
		if !strings.Contains(args, want) {
			t.Errorf("argv %q lacks %q", args, want)
		}
	}
	servers, err := sessionMCPServers(cfg)
	if err != nil || servers["ao-own"] == nil || servers["main-user"] == nil || len(servers) != 2 {
		t.Errorf("session servers = %v, %v; want the session's own and the mirrored one", servers, err)
	}
	cfg.MCPServers = map[string]any{"main-user": map[string]any{"url": "http://127.0.0.1/mcp"}}
	if _, err := sessionMCPServers(cfg); err == nil {
		t.Error("a mirrored server took the name of one of the session's own")
	}
}
