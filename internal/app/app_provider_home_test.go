package app

import (
	"os"
	"strings"
	"testing"
)

// testProviderHome is the provider home the App resolves: the fixture's own
// temp directory (isolateE2EProviderSpawns), never the shared process home.
func testProviderHome(t *testing.T, app *App) string {
	t.Helper()
	if app.credentialHomeOverride == "" {
		t.Fatal("App has no provider home of its own; build it with an isolated fixture")
	}
	return app.credentialHomeOverride
}

// testProviderProjectsDir is the Claude projects tree app resolves, where
// production passes App.claudeProjectsDir(). App fixtures point
// credentialHomeOverride at their own temp home, so this is never the
// developer's real `~/.claude/projects`.
func testProviderProjectsDir(t *testing.T, app *App) string {
	t.Helper()
	dir, err := app.claudeProjectsDir()
	if err != nil {
		t.Fatalf("resolve test Claude projects dir: %v", err)
	}
	return dir
}

// TestProviderHomeSeamPinsEveryProviderPathUnderTheOverride is the BEHAVIOR
// half of the rule internal/treecheck's
// AppLayerResolvesProviderHomesThroughOneSeam enforces structurally.
//
// It stands in for a keep-home boot: `$HOME` is a real, populated directory
// that is NOT the harness's, exactly as `AO_HARNESS_KEEP_HOME=1` leaves it,
// while `credentialHomeOverride` holds `<dataRoot>/home`. Every provider path
// the backend builds must come out under the override — the credential home,
// the Claude projects tree a fork/relocate/leaf-scan reads and WRITES, the
// `~/.claude.json` the MCP adapter rewrites, and the `~/.codex/config.toml`
// its Codex twin rewrites. Before the seam, the last three resolved through
// `$HOME` and an isolated boot mutated the developer's real provider state.
func TestProviderHomeSeamPinsEveryProviderPathUnderTheOverride(t *testing.T) {
	realHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("USERPROFILE", realHome)

	pinned := t.TempDir()
	app := &App{credentialHomeOverride: pinned}

	home, err := app.providerHome()
	if err != nil {
		t.Fatalf("providerHome: %v", err)
	}
	if home != pinned {
		t.Fatalf("providerHome = %q, want the override %q", home, pinned)
	}

	claudeJSON, err := app.claudeConfigJSONPath()
	if err != nil {
		t.Fatalf("claudeConfigJSONPath: %v", err)
	}
	projects, err := app.claudeProjectsDir()
	if err != nil {
		t.Fatalf("claudeProjectsDir: %v", err)
	}
	codexTOML, err := app.codexConfigTOMLPath()
	if err != nil {
		t.Fatalf("codexConfigTOMLPath: %v", err)
	}
	agyMCPJSON, err := app.agyMCPConfigJSONPath()
	if err != nil {
		t.Fatalf("agyMCPConfigJSONPath: %v", err)
	}

	for _, tc := range []struct{ name, got string }{
		{"claude config json", claudeJSON},
		{"claude projects dir", projects},
		{"codex config toml", codexTOML},
		{"agy mcp config json", agyMCPJSON},
	} {
		if !strings.HasPrefix(tc.got, pinned+string(os.PathSeparator)) {
			t.Errorf("%s = %q, want it under the pinned home %q", tc.name, tc.got, pinned)
		}
		if strings.HasPrefix(tc.got, realHome+string(os.PathSeparator)) {
			t.Errorf("%s = %q resolved through the real $HOME %q", tc.name, tc.got, realHome)
		}
	}
}

// TestProviderHomeFallsBackToTheOSHomeWithoutAnOverride pins the other
// direction: a normal desktop boot sets no override and must still resolve the
// user's own provider home. The seam is an INDIRECTION, not a redirect.
func TestProviderHomeFallsBackToTheOSHomeWithoutAnOverride(t *testing.T) {
	realHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("USERPROFILE", realHome)

	want, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("resolve os home: %v", err)
	}
	got, err := (&App{}).providerHome()
	if err != nil {
		t.Fatalf("providerHome: %v", err)
	}
	if got != want {
		t.Fatalf("providerHome = %q, want the OS home %q", got, want)
	}
}
