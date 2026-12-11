package app

import (
	"os"
	"strings"
	"testing"

	"agent-overflow/internal/agyconfig"
	"agent-overflow/internal/provider"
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

// testHome is the provider home app resolves for its threads.
func testHome(t *testing.T, app *App) provider.Home {
	t.Helper()
	account, err := app.threadAccount("test-thread")
	if err != nil {
		t.Fatalf("resolve test provider home: %v", err)
	}
	return account.Home
}

// testProviderProjectsDir is the Claude projects tree app resolves for its
// threads. App fixtures point credentialHomeOverride at their own temp home,
// so this is never the developer's real `~/.claude/projects`.
func testProviderProjectsDir(t *testing.T, app *App) string {
	t.Helper()
	return claudeProjectsDir(testHome(t, app))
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

	home, err := app.canonicalHome()
	if err != nil {
		t.Fatalf("canonicalHome: %v", err)
	}
	if home.Dir() != pinned {
		t.Fatalf("canonicalHome = %q, want the override %q", home.Dir(), pinned)
	}
	account, err := app.threadAccount("thread-1")
	if err != nil {
		t.Fatalf("threadAccount: %v", err)
	}
	if account.Home != home {
		t.Fatalf("threadAccount home = %q, want the canonical home %q", account.Home.Dir(), home.Dir())
	}

	for _, tc := range []struct{ name, got string }{
		{"claude config json", claudeConfigJSONPath(home)},
		{"claude projects dir", claudeProjectsDir(account.Home)},
		{"codex home", codexHomeDir(account.Home)},
		{"codex generated images", codexGeneratedImagesDir(account.Home)},
		{"codex config toml", codexConfigTOMLPath(home)},
		{"agy mcp config json", agyconfig.PathForHome(home.Dir())},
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
	got, err := (&App{}).canonicalHome()
	if err != nil {
		t.Fatalf("canonicalHome: %v", err)
	}
	if got.Dir() != want {
		t.Fatalf("canonicalHome = %q, want the OS home %q", got.Dir(), want)
	}
}
