package app

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/agyconfig"
	"agent-overflow/internal/attachment"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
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
	home, err := app.threadHome(store.Thread{ID: "test-thread", Provider: string(provider.Claude)}.ProviderRef())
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
	return mustPath(t)(testHome(t, app).ClaudeProjectsDir())
}

// mustPath returns a provider path accessor's answer, failing t on its
// error.
func mustPath(t *testing.T) func(string, error) string {
	return func(path string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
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
	threadHome, err := app.threadHome(store.Thread{ID: "thread-1", Provider: string(provider.Codex)}.ProviderRef())
	if err != nil {
		t.Fatalf("threadHome: %v", err)
	}
	if threadHome != home.Home() {
		t.Fatalf("threadHome = %q, want the canonical home %q", threadHome, home.Home())
	}

	must := mustPath(t)
	for _, tc := range []struct{ name, got string }{
		{"claude config json", must(home.Home().ClaudeConfigJSON())},
		{"claude projects dir", must(threadHome.ClaudeProjectsDir())},
		{"codex home", must(threadHome.CodexDir())},
		{"codex generated images", must(codexGeneratedImagesDir(threadHome))},
		{"codex config toml", must(codexConfigTOMLPath(home.Home()))},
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
		if _, err := app.threadHome(store.Thread{ID: "thread-1", Provider: string(name)}.ProviderRef()); err != nil {
			t.Errorf("threadHome(%s) = %v, want the thread's home", name, err)
		}
	}
	for _, name := range []string{string(provider.Agy), "unknown", ""} {
		if home, err := app.threadHome(store.Thread{ID: "thread-1", Provider: name}.ProviderRef()); !errors.Is(err, errNoThreadHome) || !home.IsZero() {
			t.Errorf("threadHome(%q) = %q, %v; want errNoThreadHome", name, home, err)
		}
	}
}

// A relative home resolves against the working directory the first
// resolution found, as the paths built under it did before, rather than
// refusing the boot. A later change of working directory does not move it.
func TestRelativeProviderHomeResolvesAgainstTheWorkingDirectory(t *testing.T) {
	first := t.TempDir()
	t.Chdir(first)
	t.Setenv("HOME", filepath.Join("relative", "home"))
	t.Setenv("USERPROFILE", filepath.Join("relative", "home"))
	for name, app := range map[string]*App{
		"the OS home":      {},
		"an isolation pin": {credentialHomeOverride: filepath.Join("relative", "pinned")},
	} {
		t.Chdir(first)
		want := filepath.Join(first, "relative", "home")
		if app.credentialHomeOverride != "" {
			want = filepath.Join(first, app.credentialHomeOverride)
		}
		home, err := app.canonicalHome()
		if err != nil {
			t.Fatalf("%s: canonicalHome: %v", name, err)
		}
		if home.Dir() != want {
			t.Fatalf("%s: canonicalHome = %q, want %q", name, home.Dir(), want)
		}
		t.Chdir(t.TempDir())
		again, err := app.canonicalHome()
		if err != nil {
			t.Fatalf("%s: canonicalHome after a working directory change: %v", name, err)
		}
		if again != home {
			t.Fatalf("%s: canonicalHome after a working directory change = %q, want %q", name, again.Dir(), home.Dir())
		}
	}
}

// Agent Overflow's project memory keys a project by its path from the
// user's home as the boot spells it. Under a relative home that is the
// project's whole path, and notes already filed under that key keep
// loading even though provider paths resolve the home to an absolute one.
func TestProjectMemoryKeyKeepsARelativeHomesSpelling(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	app := &App{configDir: t.TempDir(), credentialHomeOverride: filepath.Join("profiles", "main")}
	project := filepath.Join(cwd, "profiles", "main", "work")
	filed := filepath.Join(app.configDir, "memory", "projects", strings.ReplaceAll(filepath.ToSlash(project), "/", "--"))
	if err := os.MkdirAll(filed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filed, "note.md"), []byte("filed earlier\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := app.canonicalHome(); err != nil {
		t.Fatalf("canonicalHome: %v", err)
	}
	dir, err := app.projectMemoryDir(project)
	if err != nil {
		t.Fatalf("projectMemoryDir: %v", err)
	}
	if dir != filed {
		t.Fatalf("projectMemoryDir = %q, want the folder its notes were filed in, %q", dir, filed)
	}
	if _, err := os.Stat(filepath.Join(dir, "note.md")); err != nil {
		t.Fatalf("the filed note does not load: %v", err)
	}
}

// A transferred thread's own provider root is in its own home and every
// other provider root is the main home's. A thread whose provider has no
// thread homes takes every root from the main home, and its home is never
// asked for.
func TestTransferRootsTakeOnlyTheThreadsOwnRootFromItsHome(t *testing.T) {
	t.Parallel()
	mainHome, err := provider.NewUserHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ownHome, err := provider.CanonicalHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := mustPath(t)
	for _, tc := range []struct {
		provider      provider.ProviderKind
		claude, codex provider.Home
		asked         bool
	}{
		{provider.Claude, ownHome, mainHome.Home(), true},
		{provider.ClaudeTUI, ownHome, mainHome.Home(), true},
		{provider.Codex, mainHome.Home(), ownHome, true},
		{provider.Agy, mainHome.Home(), mainHome.Home(), false},
	} {
		thread := store.Thread{ID: "thread-1", Provider: string(tc.provider)}.ProviderRef()
		asked := false
		got, err := transferRoots(thread, mainHome, func(ref store.ThreadProviderRef) (provider.Home, error) {
			asked = true
			if ref != thread {
				t.Errorf("%s: asked for the home of %v, want %v", tc.provider, ref, thread)
			}
			return ownHome, nil
		})
		if err != nil {
			t.Fatalf("%s: transferRoots: %v", tc.provider, err)
		}
		want := map[string]string{
			"claude": must(tc.claude.ClaudeProjectsDir()),
			"codex":  must(tc.codex.CodexDir()),
			"agy":    agyAppDataDirIn(mainHome),
		}
		if !maps.Equal(got, want) || asked != tc.asked {
			t.Errorf("%s: roots = %v (home asked: %v), want %v (home asked: %v)", tc.provider, got, asked, want, tc.asked)
		}
	}
	failing := errors.New("no home")
	thread := store.Thread{ID: "thread-1", Provider: string(provider.Codex)}.ProviderRef()
	if _, err := transferRoots(thread, mainHome, func(store.ThreadProviderRef) (provider.Home, error) {
		return provider.Home{}, failing
	}); !errors.Is(err, failing) {
		t.Fatalf("transferRoots with a home that does not resolve = %v, want its error", err)
	}
}

// The roots are built only from a combination that can be true: a provider
// with thread homes has one, a provider without has none, and the main home
// is known.
func TestRouteTransferRootsRefusesAnImpossibleHome(t *testing.T) {
	t.Parallel()
	mainHome, err := provider.NewUserHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ownHome, err := provider.CanonicalHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		provider provider.ProviderKind
		main     provider.UserHome
		own      provider.Home
	}{
		{"an Antigravity thread with a home of its own", provider.Agy, mainHome, ownHome},
		{"a Codex thread without its home", provider.Codex, mainHome, provider.Home{}},
		{"a Claude thread without its home", provider.Claude, mainHome, provider.Home{}},
		{"no main home", provider.Claude, provider.UserHome{}, ownHome},
	} {
		if roots, err := routeTransferRoots(string(tc.provider), tc.main, tc.own); err == nil {
			t.Errorf("%s: roots = %v, want a refusal", tc.name, roots)
		}
	}
}

// A generated image is imported from the home of the thread the store has.
// A thread the store cannot read is refused at that lookup, before any
// directory is chosen.
func TestGeneratedImageImportRefusesAThreadItCannotRead(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	attStore, err := attachment.NewStore(attachment.Config{RootDir: filepath.Join(t.TempDir(), "attachments")}, app.store)
	if err != nil {
		t.Fatalf("attachment.NewStore: %v", err)
	}
	app.attachments = attStore
	_, err = app.importCodexGeneratedImage("no-such-thread", filepath.Join(t.TempDir(), "image.png"))
	if err == nil || !strings.Contains(err.Error(), "read thread no-such-thread") {
		t.Fatalf("importCodexGeneratedImage = %v, want the thread lookup's error", err)
	}
}

// claudeConfigStore reads each file where the home's layout puts it: in a
// dedicated home, `.claude.json` and settings.json are both inside the
// configuration directory, and nothing beside or above it is read. The
// decoy files sit where the other layout would look.
func TestClaudeConfigStoreReadsTheHomesOwnLayout(t *testing.T) {
	t.Parallel()
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const off = `{"env": {"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"}}`
	const on = `{"env": {"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "0"}}`

	user := t.TempDir()
	write(filepath.Join(user, ".claude.json"), off)
	write(filepath.Join(user, ".claude", ".claude.json"), on)
	canonical, err := provider.CanonicalHome(user)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "dedicated")
	write(filepath.Join(dir, ".claude.json"), off)
	write(filepath.Join(filepath.Dir(dir), ".claude.json"), on)
	write(filepath.Join(filepath.Dir(dir), ".claude", "settings.json"), on)
	dedicated, err := provider.DedicatedHome(provider.Claude, dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, home := range map[string]provider.Home{"canonical": canonical, "dedicated": dedicated} {
		config, err := claudeConfigStore(home)
		if err != nil {
			t.Fatalf("%s: claudeConfigStore: %v", name, err)
		}
		if got, err := config.AutoMemoryOn("", false); err != nil || got {
			t.Errorf("%s: AutoMemoryOn = %v, %v; want the home's own .claude.json, which turns it off", name, got, err)
		}
	}

	write(filepath.Join(dir, ".claude.json"), `{}`)
	write(filepath.Join(dir, "settings.json"), `{"autoMemoryEnabled": false}`)
	config, err := claudeConfigStore(dedicated)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := config.AutoMemoryOn("", false); err != nil || got {
		t.Errorf("dedicated: AutoMemoryOn = %v, %v; want the settings.json inside the configuration directory", got, err)
	}

	codex, err := provider.DedicatedHome(provider.Codex, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claudeConfigStore(codex); !errors.Is(err, provider.ErrNotInHome) {
		t.Errorf("claudeConfigStore(a Codex home) = %v, want ErrNotInHome", err)
	}
}
