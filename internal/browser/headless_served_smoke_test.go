//go:build !windows

package browser_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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
		ServePage: func(file, workspace, site string) (browser.ServedPage, error) {
			tab, err := filepreview.OpenTab(file, workspace, site)
			if tab == nil || err != nil {
				return nil, err
			}
			return servedTab{tab}, nil
		},
	})
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	access := manager.Bind(browser.Caller{ThreadID: "built", Workspace: project, ProjectRoot: project, ProjectID: "p"})
	open := func(access browser.Access, page browser.PageID, file string) browser.PageID {
		t.Helper()
		if page == "" {
			info, err := manager.NewPage(t.Context(), access)
			if err != nil {
				t.Fatal(err)
			}
			page = browser.PageID(info.ID)
		}
		info, err := manager.NavigateCompanion(t.Context(), access, page, file)
		if err != nil {
			t.Fatal(err)
		}
		if info.URL != "file://"+file {
			t.Errorf("the tab shows %q, want the file's address", info.URL)
		}
		return page
	}
	ran := func(access browser.Access, page browser.PageID, what, code string) {
		t.Helper()
		value, _, err := manager.Evaluate(t.Context(), access, page, code, nil)
		if err != nil || value != true {
			t.Fatalf("%s: %v, %v", what, value, err)
		}
	}
	const showsApp = `new Promise((done) => { const end = Date.now() + 5000; const look = () => document.body && document.body.dataset.app === "ran yes 404" ? done(true) : Date.now() > end ? done(false) : setTimeout(look, 20); look() })`
	page := open(access, "", index)
	ran(access, page, "the built app", showsApp)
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
	open(access, page, second)
	if _, err := manager.History(t.Context(), access, page, "back"); err != nil {
		t.Fatal(err)
	}
	ran(access, page, "the app after going back", showsApp)

	// The same build opened by an agent runs, and reaches other servers, as in
	// any browser.
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		_, _ = w.Write([]byte("answered"))
	}))
	defer elsewhere.Close()
	agents, err := manager.OpenFile(t.Context(), access, index, browser.OpenOptions{})
	if err != nil || agents.URL != "file://"+index {
		t.Fatalf("an agent's open shows %q, %v", agents.URL, err)
	}
	ran(access, browser.PageID(agents.ID), "the app an agent opened", showsApp)
	ran(access, browser.PageID(agents.ID), "its request to another server", `fetch("`+elsewhere.URL+`/").then((r) => r.text()).then((answer) => answer === "answered")`)

	// So does a plain page whose own script fetches its data, and what it stores
	// is there when it is opened again.
	plain := write(project, "report.html", `<!doctype html><title>report</title><body><script>fetch("./report.json").then((r) => r.json()).then((d) => { document.body.dataset.app = d.ok; document.body.dataset.before = localStorage.getItem("seen") || ""; localStorage.setItem("seen", "yes") })</script>`)
	write(project, "report.json", `{"ok":"data"}`)
	for _, before := range []string{"", "yes"} {
		report, err := manager.OpenFile(t.Context(), access, plain, browser.OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ran(access, browser.PageID(report.ID), "the report with its data", `new Promise((done) => { const end = Date.now() + 5000; const look = () => "before" in document.body.dataset ? done(document.body.dataset.app === "data" && document.body.dataset.before === "`+before+`") : Date.now() > end ? done(false) : setTimeout(look, 20); look() })`)
		if err := manager.ClosePage(t.Context(), access, browser.PageID(report.ID)); err != nil {
			t.Fatal(err)
		}
	}

	neighbor := manager.Bind(browser.Caller{ThreadID: "neighbor", Workspace: other, ProjectRoot: project, ProjectID: "p"})
	for _, a := range []browser.Access{neighbor, access} {
		if err := manager.SetJar(t.Context(), a, browser.JarProject, browser.JarSwitchConfirmed); err != nil {
			t.Fatal(err)
		}
	}
	page = open(access, page, index)
	ran(access, page, "the app in the shared jar", showsApp)
	origin, _, err := manager.Evaluate(t.Context(), access, page, `location.origin`, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The neighbor's page is served on the same host, so its requests carry
	// the cookie.
	from := open(neighbor, "", otherIndex)
	ran(neighbor, from, "the neighbor being on the same host", `location.hostname === "127.0.0.1"`)
	ran(neighbor, from, "the neighbor's fetch being refused", `fetch("`+origin.(string)+`/data.json", {credentials: "include", mode: "no-cors"}).then(() => false, () => true)`)
}

type servedTab struct{ *filepreview.Tab }

func (t servedTab) Same(other browser.ServedPage) bool {
	tab, ok := other.(servedTab)
	return ok && t.Tab.Same(tab.Tab)
}
