package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubSite serves the folder of one file at its own origin.
type stubSite struct {
	dir    string
	host   string
	known  Site
	closed chan struct{}
}

func (s *stubSite) Directory() string { return s.dir }
func (s *stubSite) Close()            { close(s.closed) }
func (s *stubSite) Has(name string) bool {
	info, err := os.Stat(filepath.Join(s.dir, name))
	return err == nil && info.Mode().IsRegular()
}

func (s *stubSite) URL(name string) (string, error) {
	return "http://" + s.host + "/" + name + "?ao_preview=once", nil
}

// stubServer opens a stubSite per call, or answers err or nothing.
type stubServer struct {
	err    error
	direct bool
	sites  []*stubSite
}

func (s *stubServer) open(file, _ string, site Site) (ServedPage, error) {
	if s.err != nil || s.direct {
		return nil, s.err
	}
	dir := filepath.Dir(file)
	if site.Directory != "" {
		dir = site.Directory
	}
	served := &stubSite{dir: dir, host: fmt.Sprintf("127.0.0.1:%d", 50001+len(s.sites)), known: site, closed: make(chan struct{})}
	s.sites = append(s.sites, served)
	return served, nil
}

func servedManager(t *testing.T, server *stubServer) (*Manager, *restoreEngine, Access, string) {
	t.Helper()
	manager, engine := newRestoreManager(t, t.TempDir(), ManagerOptions{ServePage: server.open})
	workspace := canonical(t, t.TempDir())
	return manager, engine, manager.Bind(Caller{ThreadID: "served", Workspace: workspace}), workspace
}

// personOpens opens file in page, a new one when it is empty, from the address
// bar's entry point, which a chat link uses too.
func personOpens(t *testing.T, manager *Manager, access Access, page PageID, file string) PageInfo {
	t.Helper()
	if page == "" {
		info, err := manager.NewPage(t.Context(), access)
		if err != nil {
			t.Fatal(err)
		}
		page = PageID(info.ID)
	}
	info, err := manager.NavigateCompanion(t.Context(), access, page, file)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// engineAddress is the address the engine's newest page holds.
func engineAddress(t *testing.T, engine *restoreEngine) string {
	t.Helper()
	address, _, err := engine.lastPage.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// The engine loads a page over HTTP while everything AO shows and saves names
// the file, so a suspended tab comes back after its server is gone.
func TestServedPageKeepsItsFileAddress(t *testing.T) {
	server := &stubServer{}
	manager, engine, access, workspace := servedManager(t, server)
	dist := filepath.Join(workspace, "dist")
	if err := os.Mkdir(dist, 0o700); err != nil {
		t.Fatal(err)
	}
	index := writeSmokeFile(t, dist, "index.html", "")
	writeSmokeFile(t, dist, "b.html", "")
	info := personOpens(t, manager, access, "", index)
	if info.URL != smokeFileURL(index) || strings.Contains(info.Title, "127.0.0.1") {
		t.Fatalf("tab shows %q, %q; want the file's address", info.URL, info.Title)
	}
	if got := engineAddress(t, engine); !strings.HasPrefix(got, "http://127.0.0.1:50001/index.html") {
		t.Fatalf("engine loaded %q; want the served address", got)
	}
	p, _, err := manager.lookupOwnedPage(access, PageID(info.ID))
	if err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]string{
		"http://127.0.0.1:50001/":             smokeFileURL(index),
		"http://127.0.0.1:50001/b.html?q=1#x": smokeFileURL(filepath.Join(dist, "b.html")) + "?q=1#x",
		"http://127.0.0.1:50001/settings":     smokeFileURL(index),
		"http://127.0.0.1:50001/settings/":    smokeFileURL(index),
		"http://127.0.0.1:50009/":             "http://127.0.0.1:50009/",
	} {
		if got := p.fileLocation(pageLocation{URL: raw}).URL; got != want {
			t.Errorf("a tab at %s shows %s, want %s", raw, got, want)
		}
	}
	image := "http://127.0.0.1:50001/a%20b.png"
	if got, want := p.fileAddress(image), smokeFileURL(filepath.Join(dist, "a b.png")); got != want {
		t.Errorf("%s is reported as %s, want %s", image, got, want)
	}
	p.appendLog(ConsoleLog{URL: image})
	if got := p.logs[len(p.logs)-1].URL; !strings.HasPrefix(got, "file://") {
		t.Errorf("a console entry names %s", got)
	}

	if err := manager.SuspendThread(context.Background(), access.ThreadID()); err != nil {
		t.Fatal(err)
	}
	<-server.sites[0].closed
	restored, _, err := manager.resolvePage(t.Context(), access, PageID(info.ID), false)
	if err != nil || restored.cachedInfo().URL != smokeFileURL(index) {
		t.Fatalf("restore = %v; want the tab back at its file", err)
	}
	if len(server.sites) != 2 {
		t.Fatalf("%d sites; want a new one for the restored tab", len(server.sites))
	}
}

// A page an agent opens is served as a person's is, and its site alone is kept
// off the network. The choice is the page's: going back, duplicating, and a
// restore each bring back the one it had.
func TestAgentPagesAreServedOffTheNetwork(t *testing.T) {
	server := &stubServer{}
	manager, engine, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	info, err := manager.OpenFile(t.Context(), access, index, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	page := PageID(info.ID)
	if got := engineAddress(t, engine); info.URL != smokeFileURL(index) || !strings.HasPrefix(got, "http://127.0.0.1:50001/") {
		t.Fatalf("an agent's page shows %q and loaded %q; want its file, served", info.URL, got)
	}
	last := func(what string, count int, want Site) {
		t.Helper()
		if len(server.sites) != count || server.sites[count-1].known != want {
			t.Fatalf("%s: %d sites, the last asked for as %+v; want %d and %+v", what, len(server.sites), server.sites[len(server.sites)-1].known, count, want)
		}
	}
	last("the agent's open", 1, Site{Offered: true})
	personOpens(t, manager, access, page, index)
	last("the person's open", 2, Site{})
	personOpens(t, manager, access, page, index)
	<-server.sites[2].closed // The tab keeps the site it has.
	p, _, err := manager.lookupOwnedPage(access, page)
	if err != nil {
		t.Fatal(err)
	}
	if got := recordOf(p, p.cachedInfo()).site; got != (Site{Directory: workspace}) {
		t.Fatalf("the person's page is saved as %+v", got)
	}
	for range 2 {
		if _, err := manager.History(t.Context(), access, page, "back"); err != nil {
			t.Fatal(err)
		}
	}
	agents := Site{Directory: workspace, Offered: true}
	if got := recordOf(p, p.cachedInfo()).site; got != agents {
		t.Fatalf("back at the agent's page, it is saved as %+v", got)
	}
	if err := manager.DuplicateCompanionPage(t.Context(), access, page); err != nil {
		t.Fatal(err)
	}
	last("a duplicate", 4, agents)
	if err := manager.SuspendThread(context.Background(), access.ThreadID()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.resolvePage(t.Context(), access, page, false); err != nil {
		t.Fatal(err)
	}
	last("a restore", 5, agents)
}

// An address copied from a served page opens as its file in another tab, from
// the site the file is of and not its own folder.
func TestServedAddressOpensAsItsFile(t *testing.T) {
	server := &stubServer{}
	manager, _, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	docs := filepath.Join(workspace, "docs")
	if err := os.Mkdir(docs, 0o700); err != nil {
		t.Fatal(err)
	}
	next := writeSmokeFile(t, docs, "next.html", "")
	personOpens(t, manager, access, "", index)
	info := personOpens(t, manager, access, "", "http://127.0.0.1:50001/docs/next.html")
	if info.URL != smokeFileURL(next) || len(server.sites) != 2 || server.sites[1].known != (Site{Directory: workspace}) {
		t.Fatalf("opened %q from %d sites; want the file, served again from its site", info.URL, len(server.sites))
	}
}

// A page reached by a link inside a site does not say which folder it is of, so
// a duplicate and a reopened tab take it from the tab they came from, a
// suspended one included.
func TestDuplicateAndReopenKeepTheSite(t *testing.T) {
	server := &stubServer{}
	manager, _, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	page := PageID(personOpens(t, manager, access, "", index).ID)
	sites := func(count int, what string) {
		t.Helper()
		if len(server.sites) != count || server.sites[count-1].known != (Site{Directory: workspace}) {
			t.Fatalf("%s: %d sites, the last known as %+v; want %d and the workspace", what, len(server.sites), server.sites[len(server.sites)-1].known, count)
		}
	}
	if err := manager.DuplicateCompanionPage(t.Context(), access, page); err != nil {
		t.Fatal(err)
	}
	sites(2, "duplicate")
	if err := manager.SuspendThread(context.Background(), access.ThreadID()); err != nil {
		t.Fatal(err)
	}
	if err := manager.CloseCompanionPage(t.Context(), access, page); err != nil {
		t.Fatal(err)
	}
	if err := manager.ReopenClosedTab(t.Context(), access); err != nil {
		t.Fatal(err)
	}
	sites(3, "reopen")
}

// A popup is of the site it opened at, whatever its opener shows by the time it
// is adopted, and holds the site after its opener ends.
func TestPopupHoldsTheSiteItOpenedAt(t *testing.T) {
	server := &stubServer{}
	manager, _, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	page := PageID(personOpens(t, manager, access, "", index).ID)
	opener, _, err := manager.lookupOwnedPage(access, page)
	if err != nil {
		t.Fatal(err)
	}
	if host, _ := manager.served.popupSite(opener, "https://example.test/popup"); host != "" {
		t.Fatalf("a popup of another site was counted at %s", host)
	}
	blank, blankSite := manager.served.popupSite(opener, "about:blank")
	if blank != "127.0.0.1:50001" {
		t.Fatalf("a blank popup was counted at %q; want its opener's site", blank)
	}
	manager.served.release(blank, blankSite)
	personOpens(t, manager, access, page, "https://example.test/")
	host, site := manager.served.popupSite(opener, "http://127.0.0.1:50001/detail.html")
	if host != "127.0.0.1:50001" || site == nil {
		t.Fatalf("popup of %q; want the served site", host)
	}
	if err := manager.SuspendThread(context.Background(), access.ThreadID()); err != nil {
		t.Fatal(err)
	}
	<-opener.ctx.Done()
	if !manager.served.allowed(host, workspace) || manager.served.allowed(host, "") {
		t.Fatal("the site ended while its popup held it")
	}
	manager.served.release(host, site)
	<-server.sites[0].closed
}

// A restart brings each tab back served from the same site, on the network only
// when the person opened it. A tab saved before its page was served says neither.
func TestServedPageKeepsItsSiteAcrossARestart(t *testing.T) {
	for name, tt := range map[string]struct {
		before stubServer
		agent  bool
		want   func(workspace string) Site
	}{
		"a person's": {want: func(w string) Site { return Site{Directory: w} }},
		"an agent's": {agent: true, want: func(w string) Site { return Site{Directory: w, Offered: true} }},
		"not served": {before: stubServer{direct: true}, want: func(string) Site { return Site{Offered: true} }},
	} {
		t.Run(name, func(t *testing.T) {
			config, workspace := t.TempDir(), canonical(t, t.TempDir())
			index := writeSmokeFile(t, workspace, "index.html", "")
			caller := Caller{ThreadID: "served", Workspace: workspace}
			first, _ := newRestoreManager(t, config, ManagerOptions{ServePage: tt.before.open})
			var info PageInfo
			if tt.agent {
				var err error
				if info, err = first.OpenFile(t.Context(), first.Bind(caller), index, OpenOptions{}); err != nil {
					t.Fatal(err)
				}
			} else {
				info = personOpens(t, first, first.Bind(caller), "", index)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			server := &stubServer{}
			second, _ := newRestoreManager(t, config, ManagerOptions{ServePage: server.open})
			restored, _, err := second.resolvePage(t.Context(), second.Bind(caller), PageID(info.ID), false)
			if err != nil || restored.cachedInfo().URL != smokeFileURL(index) {
				t.Fatalf("restore = %v; want the tab back at its file", err)
			}
			if want := tt.want(workspace); len(server.sites) != 1 || server.sites[0].known != want {
				t.Fatalf("%d sites, the first asked for as %+v; want one, %+v", len(server.sites), server.sites[0].known, want)
			}
		})
	}
}

// A saved tab that was never served gets no network by being duplicated, or
// closed and reopened, before it is first restored.
func TestUnservedTabComesBackOffTheNetwork(t *testing.T) {
	config, workspace := t.TempDir(), canonical(t, t.TempDir())
	index := writeSmokeFile(t, workspace, "index.html", "")
	caller := Caller{ThreadID: "served", Workspace: workspace}
	first, _ := newRestoreManager(t, config, ManagerOptions{ServePage: (&stubServer{direct: true}).open})
	page := PageID(personOpens(t, first, first.Bind(caller), "", index).ID)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	server := &stubServer{}
	second, _ := newRestoreManager(t, config, ManagerOptions{ServePage: server.open})
	access := second.Bind(caller)
	for i, step := range []func() error{
		func() error { return second.DuplicateCompanionPage(t.Context(), access, page) },
		func() error {
			return errors.Join(second.CloseCompanionPage(t.Context(), access, page), second.ReopenClosedTab(t.Context(), access))
		},
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
		if len(server.sites) != i+1 || server.sites[i].known != (Site{Offered: true}) {
			t.Fatalf("step %d: %d sites; want one more, off the network", i, len(server.sites))
		}
	}
}

func TestPagesLoadedFromTheirFileAddress(t *testing.T) {
	for name, tt := range map[string]struct {
		file    string
		outside bool
		server  stubServer
	}{
		"needs no origin":       {file: "a.html", server: stubServer{direct: true}},
		"cannot be served":      {file: "a.html", server: stubServer{err: errors.New("hidden")}},
		"not HTML":              {file: "a.png"},
		"outside the workspace": {file: "a.html", outside: true},
	} {
		t.Run(name, func(t *testing.T) {
			manager, engine, access, dir := servedManager(t, &tt.server)
			if tt.outside {
				dir = canonical(t, t.TempDir())
				manager.mu.Lock()
				manager.config.AllowOutsideWorkspace = true
				manager.mu.Unlock()
			}
			file := writeSmokeFile(t, dir, tt.file, "")
			personOpens(t, manager, access, "", file)
			if got := engineAddress(t, engine); got != smokeFileURL(file) || len(tt.server.sites) != 0 {
				t.Fatalf("engine loaded %q, sites %d; want the file's address", got, len(tt.server.sites))
			}
		})
	}
}

// Workspaces can share a cookie jar, never their files.
func TestServedOriginBelongsToItsWorkspace(t *testing.T) {
	manager, _, access, workspace := servedManager(t, &stubServer{})
	index := writeSmokeFile(t, workspace, "index.html", "")
	personOpens(t, manager, access, "", index)
	for name, tt := range map[string]struct {
		caller Caller
		host   string
		want   bool
	}{
		"its workspace":     {access.Caller(), "127.0.0.1:50001", true},
		"another workspace": {Caller{Workspace: t.TempDir()}, "127.0.0.1:50001", false},
		"no workspace":      {Caller{}, "127.0.0.1:50001", false},
		"a dev server":      {Caller{}, "127.0.0.1:3000", true},
	} {
		if got := manager.navigationAllowed(tt.caller, "http://"+tt.host+"/index.html"); got != tt.want {
			t.Errorf("%s: allowed %v, want %v", name, got, tt.want)
		}
	}
}
