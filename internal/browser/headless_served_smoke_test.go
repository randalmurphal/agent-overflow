//go:build !windows

package browser_test

import (
	"fmt"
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
// cookie jar cannot load its files. Gated with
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
	index := write(project, "dist/index.html", `<!doctype html><title>built</title><script type="module" crossorigin src="/assets/app.js"></script><body><a id="next" href="second.html">next</a><img src="dot.svg">`)
	write(project, "dist/assets/app.js", `const r = await fetch("/data.json"); const up = await fetch("/../config.json"); document.querySelector("body").dataset.app = "ran " + (await r.json()).ok + " " + up.status`)
	write(project, "dist/dot.svg", `<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"/>`)
	write(project, "dist/data.json", `{"ok":"yes"}`)
	write(project, "config.json", `{"secret":true}`)
	second := write(project, "dist/second.html", `<!doctype html><title>second</title><body>second`)
	otherIndex := write(other, "index.html", `<!doctype html><title>other</title><script type="module" src="/other.js"></script><body>other`)
	write(other, "other.js", "")

	manager := browser.NewManager(t.TempDir(), browser.Config{Enabled: true}, browser.ManagerOptions{
		HeadlessChromium: &browser.HeadlessChromiumOptions{Reaper: procutiltest.Reaper()},
		ServePage: func(file, workspace string, direct bool) (browser.ServedPage, error) {
			tab, err := filepreview.OpenTab(file, workspace, direct)
			if tab == nil || err != nil {
				return nil, err
			}
			return tab, nil
		},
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
	const showsApp = `new Promise((done) => { const end = Date.now() + 5000; const look = () => document.body && document.body.dataset.app === "ran yes 404" ? done(true) : Date.now() > end ? done(false) : setTimeout(look, 20); look() })`
	page := open(access, index, "")
	ran(access, page, "the built app", showsApp)
	ran(access, page, "an agent's page being kept off the network", `new Promise((done) => { document.addEventListener("securitypolicyviolation", () => done(true)); fetch("http://127.0.0.1:9/").catch(() => setTimeout(() => done(false), 1000)) })`)
	if _, err := manager.History(t.Context(), access, page, "reload"); err != nil {
		t.Fatal(err)
	}
	ran(access, page, "the app after a reload", showsApp)
	snapshot, err := manager.Snapshot(t.Context(), access, page)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Elements) != 1 || snapshot.URL != "file://"+index || snapshot.Elements[0].Href != "file://"+second {
		t.Errorf("snapshot of %s links %+v; want the files' addresses", snapshot.URL, snapshot.Elements)
	}
	assets, err := manager.Assets(t.Context(), access, browser.AssetOptions{PageID: page, Action: "list"})
	if err != nil {
		t.Fatal(err)
	}
	if listed := fmt.Sprintf("%+v", assets); !strings.Contains(listed, "file://"+project+"/dist/dot.svg") || strings.Contains(listed, "127.0.0.1") {
		t.Errorf("assets = %s; want the files' addresses", listed)
	}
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
	origin, _, err := manager.Evaluate(t.Context(), access, page, `location.origin`, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The neighbor's page is served on the same host, so its requests carry
	// the cookie, and the person opened it, so its own policy allows them.
	blank, err := manager.NewPage(t.Context(), neighbor)
	if err != nil {
		t.Fatal(err)
	}
	from := browser.PageID(blank.ID)
	if _, err := manager.NavigateCompanion(t.Context(), neighbor, from, otherIndex); err != nil {
		t.Fatal(err)
	}
	ran(neighbor, from, "the neighbor being on the same host", `location.hostname === "127.0.0.1"`)
	ran(neighbor, from, "the neighbor's fetch being refused", `fetch("`+origin.(string)+`/data.json", {credentials: "include", mode: "no-cors"}).then(() => false, () => true)`)
}
