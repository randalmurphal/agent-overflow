//go:build !windows

package browser_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/browser"
	"agent-overflow/internal/filepreview"
	"agent-overflow/internal/procutil/procutiltest"
)

// TestHeadlessChromiumRealBuiltPage opens a built web app from a workspace in
// a real Chromium: a module script at a root-relative address, a fetch, a
// reload, and back from another page. Another workspace's page sharing the
// cookie jar can neither frame nor fetch it. Gated with
// TestHeadlessChromiumReal.
func TestHeadlessChromiumRealBuiltPage(t *testing.T) {
	if os.Getenv("AO_HEADLESS_CHROMIUM_SMOKE") != "1" {
		t.Skip("set AO_HEADLESS_CHROMIUM_SMOKE=1 to launch this machine's real Chromium")
	}
	t.Setenv("HOME", t.TempDir())
	write := func(dir, name, content string) string {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	resolved := func() string {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	project, other := resolved(), resolved()
	index := write(project, "index.html", `<!doctype html><title>built</title><script type="module" crossorigin src="/assets/app.js"></script><body>`)
	write(project, "assets/app.js", `const r = await fetch("./data.json"); document.body.textContent = "ran " + (await r.json()).ok`)
	write(project, "data.json", `{"ok":"yes"}`)
	second := write(project, "second.html", `<!doctype html><title>second</title><body>second`)
	otherIndex := write(other, "index.html", `<!doctype html><title>other</title><body>other`)

	manager := browser.NewManager(t.TempDir(), browser.Config{Enabled: true}, browser.ManagerOptions{
		HeadlessChromium: &browser.HeadlessChromiumOptions{Reaper: procutiltest.Reaper()},
		Files:            filepreview.NewTabs(),
	})
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	access := manager.Bind(browser.Caller{ThreadID: "built", Workspace: project, ProjectRoot: project, ProjectID: "p"})
	open := func(access browser.Access, file, page string) browser.PageID {
		t.Helper()
		info, err := manager.OpenFile(t.Context(), access, file, browser.OpenOptions{PageID: browser.PageID(page)})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(info.URL, "file://") || !strings.HasSuffix(info.URL, filepath.Base(file)) {
			t.Errorf("the tab shows %q, want the file's address", info.URL)
		}
		return browser.PageID(info.ID)
	}
	ran := func(access browser.Access, page browser.PageID, what, code string) {
		t.Helper()
		value, _, err := manager.Evaluate(t.Context(), access, page, code, nil)
		if err != nil || value != true {
			t.Fatalf("%s: %v, %v", what, value, err)
		}
	}
	const showsApp = `new Promise((done) => { const end = Date.now() + 5000; const look = () => document.body && document.body.textContent === "ran yes" ? done(true) : Date.now() > end ? done(false) : setTimeout(look, 20); look() })`
	page := open(access, index, "")
	ran(access, page, "the built app", showsApp)
	origin, _, err := manager.Evaluate(t.Context(), access, page, `location.origin`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.History(t.Context(), access, page, "reload"); err != nil {
		t.Fatal(err)
	}
	ran(access, page, "the app after a reload", showsApp)
	open(access, second, string(page))
	if _, err := manager.History(t.Context(), access, page, "back"); err != nil {
		t.Fatal(err)
	}
	ran(access, page, "the app after going back", showsApp)

	neighbor := manager.Bind(browser.Caller{ThreadID: "neighbor", Workspace: other, ProjectRoot: project, ProjectID: "p"})
	for _, a := range []browser.Access{neighbor, access} {
		if err := manager.SetJar(t.Context(), a, browser.JarProject, browser.JarSwitchConfirmed); err != nil {
			t.Fatal(err)
		}
	}
	page = open(access, index, string(page))
	ran(access, page, "the app in the shared jar", showsApp)
	from := open(neighbor, otherIndex, "")
	ran(neighbor, from, "the neighbor's fetch being refused", `fetch("`+origin.(string)+`/data.json", {credentials: "include", mode: "no-cors"}).then(() => false, () => true)`)
}
