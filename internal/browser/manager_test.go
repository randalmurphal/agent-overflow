package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Engine selection is provable on every platform without a display, and it is
// what decides what every deployment gets. These tests are deliberately
// tag-free: "windowless means NO engine" is the rule `--connect`, a headless
// serve mode, the harness and `go test` itself all land on, and a rule whose
// only failure mode is a silently launched browser must not live behind a
// platform tag.

func TestSelectEngineWithoutAWindowHasNoEngine(t *testing.T) {
	engine := selectEngine(t.Context(), t.TempDir(), ManagerOptions{}, engineEvents{})
	if _, ok := engine.(unavailableEngine); !ok {
		t.Fatalf("windowless selection = %T, want no engine", engine)
	}
}

func TestSelectEngineTakesTheFakeEngineWhenPinned(t *testing.T) {
	engine := selectEngine(t.Context(), t.TempDir(), ManagerOptions{FakeEngine: true}, engineEvents{})
	if _, ok := engine.(*fakeEngine); !ok {
		t.Fatalf("pinned selection = %T, want the fake engine", engine)
	}
}

// A windowless deployment answers every browser tool with ONE sentence. The
// path under test is the whole of it: the null-object engine refuses at the
// profile boundary, so no Manager path can nil-deref its way past the refusal.
func TestWindowlessDeploymentRefusesBrowserToolsBySentence(t *testing.T) {
	manager := NewManager(t.TempDir(), Config{Enabled: true}, ManagerOptions{})
	if manager.Available() {
		t.Fatal("a windowless deployment reported browser tools as available")
	}
	access := manager.Bind(Caller{ThreadID: "thread", Workspace: t.TempDir()})
	_, err := manager.Open(t.Context(), access, "https://example.test", OpenOptions{})
	if err == nil || !strings.Contains(err.Error(), "not available in this deployment") {
		t.Fatalf("browser tool error = %v, want the unavailable sentence", err)
	}
	// Teardown on a deployment that never had an engine must be silent.
	closeManager(t, manager)
}

// The fake engine carries the Manager's whole policy layer: pages exist, are
// owned by one thread, navigate, and close. It is what the harness renders the
// companion pane against (spec §10), so its liveness is a shipped property.
func TestFakeEngineCarriesPageOwnershipAndNavigation(t *testing.T) {
	manager := NewManager(t.TempDir(), Config{Enabled: true}, ManagerOptions{FakeEngine: true})
	defer closeManager(t, manager)
	workspace := t.TempDir()
	owner := manager.Bind(Caller{ThreadID: "owner", Workspace: workspace})
	info, err := manager.Open(t.Context(), owner, "https://example.test/docs/guide", OpenOptions{})
	if err != nil {
		t.Fatalf("open on the fake engine: %v", err)
	}
	if info.URL != "https://example.test/docs/guide" || info.Title != "guide" {
		t.Fatalf("page info = %#v", info)
	}
	state := manager.CompanionState(owner.Caller())
	if len(state.Pages) != 1 || state.Pages[0].ID != info.ID {
		t.Fatalf("companion state = %#v", state)
	}

	// A page belongs to the thread that opened it, and no other thread can
	// address it. That is Manager policy, and it holds on every engine.
	intruder := manager.Bind(Caller{ThreadID: "intruder", Workspace: workspace})
	if err := manager.ClosePage(t.Context(), intruder, PageID(info.ID)); err == nil {
		t.Fatal("another thread closed a page it does not own")
	}
	if err := manager.ClosePage(t.Context(), owner, PageID(info.ID)); err != nil {
		t.Fatalf("close own page: %v", err)
	}
	if pages := manager.CompanionState(owner.Caller()).Pages; len(pages) != 0 {
		t.Fatalf("closed page survives: %#v", pages)
	}
}

// The fake engine keeps a real session history: navigating truncates only the
// entries AFTER the current one, so back/forward walk the pages actually
// visited. The pane's back/forward buttons drive this in the harness, and a
// history that forgot the previous page would make both dead ends.
func TestFakeEngineHistoryWalksBackAndForward(t *testing.T) {
	manager := NewManager(t.TempDir(), Config{Enabled: true}, ManagerOptions{FakeEngine: true})
	defer closeManager(t, manager)
	access := manager.Bind(Caller{ThreadID: "thread", Workspace: t.TempDir()})
	info, err := manager.Open(t.Context(), access, "https://example.test/first", OpenOptions{})
	if err != nil {
		t.Fatalf("open on the fake engine: %v", err)
	}
	if info.CanGoBack || info.CanGoForward {
		t.Fatalf("first page reports history to walk: %#v", info)
	}
	second, err := manager.Open(t.Context(), access, "https://example.test/second", OpenOptions{PageID: PageID(info.ID)})
	if err != nil {
		t.Fatalf("second navigation: %v", err)
	}
	if !second.CanGoBack || second.CanGoForward {
		t.Fatalf("second page misreports history state: %#v", second)
	}
	back, err := manager.History(t.Context(), access, PageID(info.ID), "back")
	if err != nil || back.URL != "https://example.test/first" {
		t.Fatalf("back = %#v, %v", back, err)
	}
	if back.CanGoBack || !back.CanGoForward {
		t.Fatalf("walked-back page misreports history state: %#v", back)
	}
	forward, err := manager.History(t.Context(), access, PageID(info.ID), "forward")
	if err != nil || forward.URL != "https://example.test/second" {
		t.Fatalf("forward = %#v, %v", forward, err)
	}
	if _, err := manager.History(t.Context(), access, PageID(info.ID), "forward"); err == nil {
		t.Fatal("forward past the newest entry succeeded")
	}
}

// A snapshot and an engine info report carry the page's address and title
// but no back/forward state; neither turns off the pane's Back button, and
// the snapshot the agent gets says what the pane shows.
func TestPageInfoWithoutHistoryKeepsTheHistoryShown(t *testing.T) {
	manager := NewManager(t.TempDir(), Config{Enabled: true}, ManagerOptions{FakeEngine: true})
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	access := manager.Bind(Caller{ThreadID: "thread", Workspace: t.TempDir()})
	first := mustOpen(t, manager, access, "https://example.test/first")
	if _, err := manager.Open(t.Context(), access, "https://example.test/second", OpenOptions{PageID: PageID(first.ID)}); err != nil {
		t.Fatalf("second navigation: %v", err)
	}
	p, _, err := manager.lookupOwnedPage(access, PageID(first.ID))
	if err != nil {
		t.Fatal(err)
	}
	fake := p.driver.(*fakePage)
	fake.mu.Lock()
	fake.snapshot = func(context.Context) (Snapshot, error) {
		// What every engine's snapshot script answers: the address and
		// title, nothing of the session history.
		return Snapshot{PageInfo: PageInfo{URL: "https://example.test/second", Title: "Second"}}, nil
	}
	fake.mu.Unlock()
	backShown := func(state string) {
		t.Helper()
		tab, ok := findTab(manager, access, first.ID)
		if !ok || !tab.CanGoBack || tab.CanGoForward {
			t.Fatalf("%s: the pane's tab is %+v, want Back on and Forward off", state, tab)
		}
	}
	backShown("navigated twice")

	snapshot, err := manager.Snapshot(t.Context(), access, PageID(first.ID))
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	backShown("after a snapshot")
	if !snapshot.CanGoBack || snapshot.Title != "Second" {
		t.Fatalf("the snapshot says %+v, want the title it read and Back on", snapshot.PageInfo)
	}

	manager.updatePageInfo(p.driver.Handle(), "https://example.test/second", "Retitled", 1)
	backShown("after an engine info report")
}

// Content operations REFUSE on the fake engine rather than inventing a page,
// so a test that thinks it is driving a renderer fails loudly.
func TestFakeEngineRefusesPageContentByName(t *testing.T) {
	manager := NewManager(t.TempDir(), Config{Enabled: true}, ManagerOptions{FakeEngine: true})
	defer closeManager(t, manager)
	access := manager.Bind(Caller{ThreadID: "thread", Workspace: t.TempDir()})
	info, err := manager.Open(t.Context(), access, "https://example.test", OpenOptions{})
	if err != nil {
		t.Fatalf("open on the fake engine: %v", err)
	}
	if _, err := manager.Snapshot(t.Context(), access, PageID(info.ID)); err == nil || !strings.Contains(err.Error(), "renders no page content") {
		t.Fatalf("snapshot error = %v, want the fake engine's refusal", err)
	}
}

func TestAuthorizeFileStaysWithinGrantedRoots(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "index.html")
	if err := os.WriteFile(inside, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{config: Config{}, scopes: make(map[jarKey]*jarScope), engine: newFakeEngine()}
	access := manager.Bind(Caller{ThreadID: "t", Workspace: root})
	wantInside, _ := filepath.EvalSymlinks(inside)
	if got, err := manager.authorizeFile(access.Caller(), inside); err != nil || got != wantInside {
		t.Fatalf("inside = %q, %v", got, err)
	}
	if got, err := manager.authorizeFile(access.Caller(), "index.html"); err != nil || got != wantInside {
		t.Errorf("workspace-relative file = %q, %v", got, err)
	}
	if _, err := manager.authorizeFile(access.Caller(), outside); err == nil {
		t.Fatal("outside file unexpectedly allowed")
	}
	manager.config.AllowOutsideWorkspace = true
	if got, err := manager.authorizeFile(access.Caller(), "index.html"); err != nil || got != wantInside {
		t.Errorf("workspace-relative file with outside access = %q, %v", got, err)
	}
	wantOutside, _ := filepath.EvalSymlinks(outside)
	if got, err := manager.authorizeFile(access.Caller(), outside); err != nil || got != wantOutside {
		t.Fatalf("outside with grant = %q, %v", got, err)
	}
}

// A path outside the granted roots is refused before it is looked at: a
// file, a directory and a missing path there all get the same answer, so
// the refusal cannot probe the host's files. Inside the roots, and with
// outside access on, the file itself is checked.
func TestAuthorizeFileRefusesOutsideBeforeLookingAtIt(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{config: Config{}, scopes: make(map[jarKey]*jarScope), engine: newFakeEngine()}
	caller := manager.Bind(Caller{ThreadID: "t", Workspace: root}).Caller()

	var refusals []string
	for _, path := range []string{outsideFile, outsideDir, filepath.Join(outsideDir, "missing.txt")} {
		_, err := manager.authorizeFile(caller, path)
		if err == nil {
			t.Fatalf("%s outside the workspace was allowed", path)
		}
		refusals = append(refusals, err.Error())
	}
	if refusals[1] != refusals[0] || refusals[2] != refusals[0] {
		t.Fatalf("refusals differ by what exists outside the workspace: %q", refusals)
	}

	for path, want := range map[string]string{
		filepath.Join(root, "missing.txt"): "open file",
		filepath.Join(root, "dir"):         "not a regular file",
	} {
		if _, err := manager.authorizeFile(caller, path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s inside the workspace = %v, want %q", path, err, want)
		}
	}
	manager.config.AllowOutsideWorkspace = true
	if _, err := manager.authorizeFile(caller, filepath.Join(outsideDir, "missing.txt")); err == nil || !strings.Contains(err.Error(), "open file") {
		t.Errorf("a missing outside file with outside access = %v, want it reported missing", err)
	}
}

// A link in the workspace is checked by where it leads, whether or not
// its target exists: to anything outside it is refused alike, so the
// refusal cannot tell an outside target that exists, is missing or cannot
// be looked into apart, and to a missing file inside it the file is
// reported missing.
func TestAuthorizeFileFollowsLinksToMissingTargets(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outsideDir := filepath.Join(base, "outside")
	for _, dir := range []string{root, outsideDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// inside.txt exists in the workspace and beside it, so a ".." applied
	// before the link before it would land on the workspace's.
	for _, file := range []string{filepath.Join(outsideDir, "secret.txt"), filepath.Join(root, "inside.txt"), filepath.Join(base, "inside.txt")} {
		if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	locked := filepath.Join(outsideDir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	links := map[string]string{
		"to-outside-file":     filepath.Join(outsideDir, "secret.txt"),
		"to-outside-missing":  filepath.Join(outsideDir, "missing.txt"),
		"to-outside-dir":      outsideDir,
		"to-missing-parent":   filepath.Join(outsideDir, "missing", "file.txt"),
		"to-link-to-outside":  filepath.Join(root, "to-outside-missing"),
		"to-relative-outside": filepath.Join("..", "outside", "missing.txt"),
		"to-inside-missing":   "missing.txt",
		"to-unreadable":       filepath.Join(locked, "file.txt"),
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	manager := &Manager{config: Config{}, scopes: make(map[jarKey]*jarScope), engine: newFakeEngine()}
	caller := manager.Bind(Caller{ThreadID: "t", Workspace: root}).Caller()

	for name := range links {
		_, err := manager.authorizeFile(caller, filepath.Join(root, name))
		if name == "to-inside-missing" {
			if err == nil || !strings.Contains(err.Error(), "open file") {
				t.Errorf("%s = %v, want the missing file inside reported", name, err)
			}
		} else if !errors.Is(err, errFileOutsideWorkspace) {
			t.Errorf("%s = %v, want the outside refusal", name, err)
		}
	}
	// A ".." applies to where the link before it leads, as the kernel
	// looks a path up, existing target or missing.
	sep := string(filepath.Separator)
	for _, path := range []string{
		"to-outside-dir" + sep + ".." + sep + "inside.txt",
		root + sep + "to-outside-dir" + sep + ".." + sep + "inside.txt",
		root + sep + "to-missing-parent" + sep + ".." + sep + "inside.txt",
	} {
		if _, err := manager.authorizeFile(caller, path); !errors.Is(err, errFileOutsideWorkspace) {
			t.Errorf("%s = %v, want the outside refusal", path, err)
		}
	}
	if _, err := manager.authorizeFile(caller, root+sep+"to-inside-missing"+sep+".."+sep+"inside.txt"); err != nil {
		t.Errorf("a link inside followed by .. to a file inside = %v", err)
	}
}

// A workspace reached through a linked ancestor directory, as macOS's
// /var is a link to /private/var, holds its files under either spelling,
// the missing ones included.
func TestAuthorizeFileUnderALinkedAncestor(t *testing.T) {
	real := t.TempDir()
	if err := os.MkdirAll(filepath.Join(real, "ws"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "ws", "index.html"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "var")
	if err := os.Symlink(real, linked); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	manager := &Manager{config: Config{}, scopes: make(map[jarKey]*jarScope), engine: newFakeEngine()}
	for _, workspace := range []string{filepath.Join(linked, "ws"), filepath.Join(real, "ws")} {
		caller := manager.Bind(Caller{ThreadID: "t", Workspace: workspace}).Caller()
		for _, base := range []string{linked, real} {
			if _, err := manager.authorizeFile(caller, filepath.Join(base, "ws", "index.html")); err != nil {
				t.Errorf("workspace %s, file under %s: %v", workspace, base, err)
			}
			_, err := manager.authorizeFile(caller, filepath.Join(base, "ws", "missing.txt"))
			if err == nil || !strings.Contains(err.Error(), "open file") {
				t.Errorf("workspace %s, missing file under %s = %v, want it reported missing", workspace, base, err)
			}
		}
	}
}

// Clearing site data deletes the AO-owned profile tree (spec §4). There is no
// checkpoint left to clear, so for an engine that keeps its data under that
// tree the directory IS the site data; an engine whose store lives elsewhere
// clears its own through engineSiteData, which needs the real platform.
func TestClearSiteDataRemovesTheProfileTree(t *testing.T) {
	configDir := t.TempDir()
	manager := NewManager(configDir, Config{Enabled: true}, ManagerOptions{FakeEngine: true})
	defer closeManager(t, manager)
	if err := os.MkdirAll(filepath.Join(manager.profileDir, "workspace"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := manager.ClearSiteData(context.Background()); err != nil {
		t.Fatalf("clear site data: %v", err)
	}
	if _, err := os.Stat(manager.profileDir); !os.IsNotExist(err) {
		t.Fatalf("profile tree survives clear: %v", err)
	}
}

// Old encrypted checkpoints are deleted on the first boot of this code (spec
// §4). They were keyed by a per-install secret nothing reads any more, so
// leaving them behind would leave undecryptable cookies on disk forever.
func TestBootPrunesTheEncryptedCheckpointsFromTheDeletedStateStore(t *testing.T) {
	configDir := t.TempDir()
	stateDir := filepath.Join(configDir, "browser-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "workspace.json"), []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(configDir, "browser-state.key")
	if err := os.WriteFile(keyFile, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(configDir, Config{}, ManagerOptions{})
	defer closeManager(t, manager)
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("encrypted checkpoint directory survives boot: %v", err)
	}
	if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
		t.Fatalf("checkpoint key file survives boot: %v", err)
	}
}

// closeManager closes m and fails the test if its close reports an error.
func closeManager(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.Close(); err != nil {
		t.Errorf("close the browser manager: %v", err)
	}
}
