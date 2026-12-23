package filepreview

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/transport"
)

func TestReadLinks(t *testing.T) {
	links, err := readLinks(strings.NewReader(`<!doctype html>
		<link rel=icon href="/vite.svg?v=1"><link href="../../css/a.css"><a href="#top">x</a>
		<script type=module crossorigin src="/assets/app.js"></script>
		<script src="https://cdn.test/x.js"></script><script src="//cdn.test/y.js"></script>
		<img src="data:image/png;base64,/9j/"><img src="a/../../b.png">`))
	if want := []string{"vite.svg", "assets/app.js"}; err != nil || !slices.Equal(links.rooted, want) || links.up != 2 || !links.module {
		t.Fatalf("links = %+v; want %v, up 2, a module", links, want)
	}
	for _, page := range []string{
		`<script type=module>import x from "https://cdn.test/x.js"</script>`,
		`<script type=module src="https://cdn.test/x.js"></script>`,
		`<script src="./a.js"></script>`,
		`<base href="https://cdn.test/"><script type=module src="x.js"></script>`,
	} {
		if links, err := readLinks(strings.NewReader(page)); err != nil || links.module {
			t.Errorf("%s runs from its file, and reads as needing an origin", page)
		}
	}
}

// A tab is served exactly when its page needs an origin, from the folder its
// addresses are written against and no more.
func TestOpenTabChoosesTheSite(t *testing.T) {
	const module = `<script type="module" src="./app.js"></script>`
	for name, tt := range map[string]struct {
		page, content string
		files         []string
		want          string
		direct        bool
	}{
		"a build in dist":             {page: "dist/index.html", content: `<script src="/assets/app.js"></script>`, files: []string{"dist/assets/app.js"}, want: "dist"},
		"a nested page of a build":    {page: "dist/docs/a/index.html", content: `<link href="/main.css">`, files: []string{"dist/main.css"}, want: "dist"},
		"a build in .evidence":        {page: ".evidence/app/index.html", content: `<script src="/app.js"></script>`, files: []string{".evidence/app/app.js"}, want: ".evidence/app"},
		"a module beside its page":    {page: "demo/index.html", content: module, want: "demo"},
		"a module above its page":     {page: "demo/pages/index.html", content: `<script type="module" src="../app.js"></script>`, want: "demo"},
		"reaching above the match":    {page: "a/b/index.html", content: `<script src="/x.js"></script><img src="../y.png">`, files: []string{"a/b/x.js", "a/x.js"}, want: "a"},
		"module above .evidence":      {page: ".evidence/index.html", content: `<script type="module" src="../app.js"></script>`, want: ".evidence"},
		"every file over the nearest": {page: "docs/index.html", content: `<link href="/favicon.ico"><script src="/app.js"></script>`, files: []string{"docs/favicon.ico", "favicon.ico", "app.js"}, want: "."},
		"a link to a document":        {page: "index.html", content: `<a href="/README.html">read</a>`, files: []string{"README.html"}, want: "."},
		"relative files only":         {page: "docs/index.html", content: `<script src="app.js"></script><img src="../a.png">`, files: []string{"docs/app.js", "a.png"}, want: "."},
		"a fetch in the page":         {page: "index.html", content: `<script>fetch("./data.json")</script>`, want: "."},
		"a fetch in .evidence":        {page: ".evidence/a/index.html", content: `<script>fetch("../data.json")</script>`, want: ".evidence"},
		"a file address in a script":  {page: "index.html", content: `<script>show("File:///tmp/a.png")</script>`, direct: true},
		"a hidden file":               {page: "index.html", content: `<img src=".shots/a.png">`, files: []string{".shots/a.png"}, direct: true},
		"a link to a hidden page":     {page: "index.html", content: `<a href=".evidence/report.html">report</a>`, files: []string{".evidence/report.html"}, direct: true},
		"a script beside that link":   {page: "index.html", content: `<a href=".evidence/report.html">report</a><script>fetch("a.json")</script>`, files: []string{".evidence/report.html"}, want: "."},
		"a file above .evidence":      {page: ".evidence/index.html", content: `<img src="../a.png">`, files: []string{"a.png"}, direct: true},
		"a build naming a file":       {page: "dist/index.html", content: `<script src="/app.js"></script><img src="file:///tmp/a.png">`, files: []string{"dist/app.js"}, want: "dist"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			file := writePage(t, workspace, tt.page, tt.content)
			for _, name := range tt.files {
				writePage(t, workspace, name, "x")
			}
			tab, err := OpenTab(file, workspace, "")
			if err != nil {
				t.Fatal(err)
			}
			if tab == nil {
				if !tt.direct {
					t.Fatal("not served")
				}
				return
			}
			t.Cleanup(tab.Close)
			if want := filepath.Join(workspace, tt.want); tt.direct || tab.Directory() != want {
				t.Fatalf("serves %s, want %s (direct %v)", tab.Directory(), want, tt.direct)
			}
		})
	}
}

// A page that names a file by its full path on this computer loads from its own
// address, where that path means the file.
func TestOpenTabLeavesFullPathsToTheFile(t *testing.T) {
	workspace := t.TempDir()
	image := writePage(t, t.TempDir(), "a.png", "x")
	tab, err := OpenTab(writePage(t, workspace, "index.html", `<img src="`+image+`">`), workspace, "")
	if err != nil || tab != nil {
		t.Fatalf("OpenTab = %v, %v; want the page's own address", tab, err)
	}
}

// A site opened again has the origin it had, where a browser keeps its storage.
func TestTabKeepsItsOrigin(t *testing.T) {
	workspace := t.TempDir()
	file := writePage(t, workspace, "index.html", "")
	var ports []int
	for range 2 {
		tab, err := OpenTab(file, workspace, "")
		if err != nil || tab == nil {
			t.Fatalf("OpenTab = %v, %v", tab, err)
		}
		ports = append(ports, tab.port)
		tab.Close()
	}
	if ports[0] != ports[1] {
		t.Fatalf("ports %v; want one", ports)
	}
}

// The page's <base> moves its relative addresses, on another device too.
func TestSiteFollowsTheBase(t *testing.T) {
	for _, tt := range []struct{ page, base, module, site string }{
		{"dist/pages/index.html", "/", "dist/main.js", "dist"},
		{"demo/pages/index.html", "../", "demo/main.js", "demo"},
	} {
		workspace := t.TempDir()
		file := writePage(t, workspace, tt.page, `<base href="`+tt.base+`"><script type="module" src="main.js"></script>`)
		writePage(t, workspace, tt.module, "ran")
		tab, err := OpenTab(file, workspace, "")
		if err != nil || tab == nil {
			t.Fatalf("OpenTab = %v, %v", tab, err)
		}
		t.Cleanup(tab.Close)
		if want := filepath.Join(workspace, tt.site); tab.Directory() != want || !tab.Has("main.js") {
			t.Errorf("%s with base %q serves %s, want %s", tt.page, tt.base, tab.Directory(), want)
		}
		m := New(transport.PreviewGatewayConfig{})
		t.Cleanup(m.Close)
		if _, err := m.Open(file, workspace, "", true); err != nil {
			t.Fatal(err)
		}
		for _, e := range m.entries {
			if err := e.check("main.js"); err != nil {
				t.Errorf("another device opening %s misses its script: %v", tt.page, err)
			}
		}
	}
}

func TestTabServesItsSiteUntilClosed(t *testing.T) {
	workspace := t.TempDir()
	index := writePage(t, workspace, "dist/index.html", `<script type="module" src="/app.js"></script>`)
	writePage(t, workspace, "dist/app.js", "one")
	writePage(t, workspace, "config.json", "SECRET")
	writePage(t, workspace, "dist/.env", "SECRET")
	for link, target := range map[string]string{"plain.js": "app.js", "env.txt": ".env", "up.json": "../config.json"} {
		if err := os.Symlink(target, filepath.Join(workspace, "dist", link)); err != nil {
			t.Fatal(err)
		}
	}
	tab, err := OpenTab(index, workspace, "")
	if err != nil || tab == nil {
		t.Fatalf("OpenTab = %v, %v", tab, err)
	}
	t.Cleanup(tab.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	get := func(client *http.Client, address string) (*http.Response, string) {
		t.Helper()
		res, err := client.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return res, string(body)
	}
	address, err := tab.URL("index.html")
	if err != nil {
		t.Fatal(err)
	}
	res, _ := get(client, address)
	if policy := res.Header.Get("Content-Security-Policy"); policy != "frame-ancestors 'self'" {
		t.Errorf("a person's page has the policy %q", policy)
	}
	origin := (&url.URL{Scheme: "http", Host: res.Request.URL.Host}).String()
	for name, want := range map[string]int{
		"/app.js": 200, "/plain.js": 200, "/.env": 404, "/env.txt": 404, "/up.json": 404, "/config.json": 404, "/dist/app.js": 404,
	} {
		res, body := get(client, origin+name)
		if res.StatusCode != want || strings.Contains(body, "SECRET") || tab.Has(strings.TrimPrefix(name, "/")) != (want == 200) {
			t.Errorf("GET %s = %d %q, Has %v; want %d", name, res.StatusCode, body, tab.Has(strings.TrimPrefix(name, "/")), want)
		}
		if want == 200 && res.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("GET %s may be embedded by another origin", name)
		}
	}
	if res, _ := get(http.DefaultClient, origin+"/app.js"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a client with no grant got %d", res.StatusCode)
	}

	// A build deletes its folder and writes it again.
	if err := os.RemoveAll(filepath.Join(workspace, "dist")); err != nil {
		t.Fatal(err)
	}
	writePage(t, workspace, "dist/app.js", "two")
	if res, body := get(client, origin+"/app.js"); res.StatusCode != 200 || body != "two" {
		t.Errorf("the rebuilt site answered %d %q", res.StatusCode, body)
	}
	// Its path pointed at another folder is not the site that was opened.
	if err := os.RemoveAll(filepath.Join(workspace, "dist")); err != nil {
		t.Fatal(err)
	}
	writePage(t, workspace, "private/app.js", "SECRET")
	if err := os.Symlink("private", filepath.Join(workspace, "dist")); err != nil {
		t.Fatal(err)
	}
	if res, body := get(client, origin+"/app.js"); res.StatusCode != 404 {
		t.Errorf("a replaced site answered %d %q", res.StatusCode, body)
	}
	tab.Close()
	if res, err := client.Get(origin + "/app.js"); err == nil {
		_ = res.Body.Close()
		t.Error("served after Close")
	}
}

// A page reached by a link does not say its site; the tab that knows it does.
func TestOpenTabKeepsAKnownSite(t *testing.T) {
	workspace := t.TempDir()
	page := writePage(t, workspace, "dist/docs/report.html", `<script type="module" src="./report.js"></script>`)
	at := func(name string) string { return filepath.Join(workspace, name) }
	for known, want := range map[string]string{
		"":                      at("dist/docs"),
		at("dist"):              at("dist"),
		workspace:               workspace,
		at("other"):             at("dist/docs"),
		at("dist/doc"):          at("dist/docs"),
		filepath.Dir(workspace): at("dist/docs"),
	} {
		tab, err := OpenTab(page, workspace, known)
		if err != nil || tab == nil {
			t.Fatalf("OpenTab = %v, %v", tab, err)
		}
		if tab.Directory() != want {
			t.Errorf("known as %q serves %s, want %s", known, tab.Directory(), want)
		}
		tab.Close()
	}
}

// .evidence is one bundle: a report in a folder of it, whose tags name only its
// own module, still finds what the module asks the bundle's root for.
func TestEvidenceStaysOneSite(t *testing.T) {
	workspace := t.TempDir()
	file := writePage(t, workspace, ".evidence/pages/report.html", `<script type="module" src="./report.js"></script>`)
	writePage(t, workspace, ".evidence/data.json", "the bundle's")
	writePage(t, workspace, ".evidence/pages/data.json", "the page's")
	tab, err := OpenTab(file, workspace, "")
	if err != nil || tab == nil {
		t.Fatalf("OpenTab = %v, %v", tab, err)
	}
	t.Cleanup(tab.Close)
	m := New(transport.PreviewGatewayConfig{})
	t.Cleanup(m.Close)
	paired, err := m.Open(file, workspace, "", true)
	if err != nil {
		t.Fatal(err)
	}
	own, err := tab.URL("pages/report.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{own, paired} {
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Jar: jar}
		page, err := client.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		_ = page.Body.Close()
		data, err := client.Get("http://" + page.Request.URL.Host + "/data.json")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(data.Body)
		_ = data.Body.Close()
		if err != nil || string(body) != "the bundle's" {
			t.Errorf("%s answered /data.json with %q, %v", page.Request.URL, body, err)
		}
	}
}

// A known site keeps a page whose own folder has as many of the files it names,
// and loses it to a folder that has more.
func TestOpenTabPrefersAKnownSiteOnEqualTerms(t *testing.T) {
	workspace := t.TempDir()
	page := writePage(t, workspace, "dist/docs/report.html", `<img src="/logo.svg"><script src="/report.js"></script>`)
	for _, name := range []string{"dist/logo.svg", "dist/docs/logo.svg"} {
		writePage(t, workspace, name, "x")
	}
	for _, want := range []string{"dist", "dist/docs"} {
		tab, err := OpenTab(page, workspace, filepath.Join(workspace, "dist"))
		if err != nil || tab == nil {
			t.Fatalf("OpenTab = %v, %v", tab, err)
		}
		if got := filepath.Join(workspace, want); tab.Directory() != got {
			t.Errorf("serves %s, want %s", tab.Directory(), got)
		}
		tab.Close()
		writePage(t, workspace, "dist/docs/report.js", "x")
	}
}

// Tabs are of one site only while its checkout is the same one.
func TestTabSameFollowsTheCheckout(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "checkout")
	open := func() *Tab {
		t.Helper()
		tab, err := OpenTab(writePage(t, workspace, "index.html", ""), workspace, "")
		if err != nil || tab == nil {
			t.Fatalf("OpenTab = %v, %v", tab, err)
		}
		t.Cleanup(tab.Close)
		return tab
	}
	first := open()
	if !first.Same(open()) {
		t.Error("two tabs of one checkout are two sites")
	}
	if err := os.Rename(workspace, workspace+"-old"); err != nil {
		t.Fatal(err)
	}
	if first.Same(open()) {
		t.Error("a checkout made again is the one it replaced")
	}
}

// Another device opens a build the same way, and again after a rebuild.
func TestManagerServesABuildFromItsOwnFolder(t *testing.T) {
	for _, folder := range []string{"dist", ".evidence"} {
		t.Run(folder, func(t *testing.T) { rebuildAndOpen(t, folder) })
	}
}

// rebuildAndOpen opens a page whose module asks for "/app.js", which the page's
// own tags do not name.
func rebuildAndOpen(t *testing.T, folder string) {
	t.Helper()
	workspace := t.TempDir()
	writePage(t, workspace, "app.js", "the workspace's")
	m := New(transport.PreviewGatewayConfig{})
	t.Cleanup(m.Close)
	for _, body := range []string{"one", "two"} {
		if err := os.RemoveAll(filepath.Join(workspace, folder)); err != nil {
			t.Fatal(err)
		}
		index := writePage(t, workspace, folder+"/index.html", `<script type="module" src="./app.js"></script>`)
		writePage(t, workspace, folder+"/app.js", body)
		address, err := m.Open(index, workspace, "", true)
		if err != nil {
			t.Fatal(err)
		}
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Jar: jar}
		res, err := client.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		app, err := client.Get("http://" + res.Request.URL.Host + "/app.js")
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(app.Body)
		_ = app.Body.Close()
		if err != nil || string(got) != body {
			t.Fatalf("app.js = %q, %v; want %q", got, err, body)
		}
	}
}
