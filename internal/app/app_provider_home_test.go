package app

import (
	"errors"
	"os"
	"path/filepath"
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
	home, err := app.threadHome("test-thread", string(provider.Claude))
	if err != nil {
		t.Fatalf("resolve test provider home: %v", err)
	}
	return home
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
	threadHome, err := app.threadHome("thread-1", string(provider.Codex))
	if err != nil {
		t.Fatalf("threadHome: %v", err)
	}
	if threadHome != home {
		t.Fatalf("threadHome = %q, want the canonical home %q", threadHome.Dir(), home.Dir())
	}

	for _, tc := range []struct{ name, got string }{
		{"claude config json", claudeConfigJSONPath(home)},
		{"claude projects dir", claudeProjectsDir(threadHome)},
		{"codex home", codexHomeDir(threadHome)},
		{"codex generated images", codexGeneratedImagesDir(threadHome)},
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

// Only Claude, its terminal mode and Codex threads have a provider home of
// their own. Antigravity is single-account and stays on the main home, so
// any path that asks for an Antigravity thread's home is refused.
func TestThreadHomeIsOnlyForClaudeAndCodexThreads(t *testing.T) {
	t.Parallel()
	app := &App{credentialHomeOverride: t.TempDir()}
	for _, name := range []provider.ProviderKind{provider.Claude, provider.ClaudeTUI, provider.Codex} {
		if _, err := app.threadHome("thread-1", string(name)); err != nil {
			t.Errorf("threadHome(%s) = %v, want the thread's home", name, err)
		}
	}
	for _, name := range []string{string(provider.Agy), "unknown", ""} {
		if home, err := app.threadHome("thread-1", name); !errors.Is(err, errNoThreadHome) || !home.IsZero() {
			t.Errorf("threadHome(%q) = %q, %v; want errNoThreadHome", name, home.Dir(), err)
		}
	}
}

// A relative home resolves against the working directory, as the paths
// built under it did before, rather than refusing the boot.
func TestRelativeProviderHomeResolvesAgainstTheWorkingDirectory(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join("relative", "home"))
	t.Setenv("USERPROFILE", filepath.Join("relative", "home"))
	for name, app := range map[string]*App{
		"the OS home":      {},
		"an isolation pin": {credentialHomeOverride: filepath.Join("relative", "pinned")},
	} {
		home, err := app.canonicalHome()
		if err != nil {
			t.Fatalf("%s: canonicalHome: %v", name, err)
		}
		want := filepath.Join(cwd, "relative", "home")
		if app.credentialHomeOverride != "" {
			want = filepath.Join(cwd, app.credentialHomeOverride)
		}
		if home.Dir() != want {
			t.Fatalf("%s: canonicalHome = %q, want %q", name, home.Dir(), want)
		}
	}
}
