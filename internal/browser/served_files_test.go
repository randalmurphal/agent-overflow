package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubSite serves the folder of one file at its own origin.
type stubSite struct {
	meet   chan struct{}
	dir    string
	host   string
	known  string
	disk   int
	closed chan struct{}
}

func (s *stubSite) Directory() string { return s.dir }
func (s *stubSite) Close()            { close(s.closed) }
func (s *stubSite) Same(other ServedPage) bool {
	site, ok := other.(*stubSite)
	return ok && s.dir == site.dir && s.disk == site.disk
}
func (s *stubSite) Has(name string) bool {
	info, err := os.Stat(filepath.Join(s.dir, name))
	return err == nil && info.Mode().IsRegular()
}

func (s *stubSite) URL(name string) (string, error) {
	if s.meet != nil {
		select {
		case s.meet <- struct{}{}:
		case <-s.meet:
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "http://" + s.host + "/" + name + "?ao_preview=once", nil
}

// stubServer opens a stubSite per call, or answers err or nothing.
type stubServer struct {
	err    error
	direct bool
	sites  []*stubSite
	// meet, when set, holds each open that found no live site until another
	// has too, or for a moment.
	meet chan struct{}
	mu   sync.Mutex
	// disk numbers the checkout at the path, which a new one replaces.
	disk int
}

func (s *stubServer) open(file, _, site string) (ServedPage, error) {
	if s.err != nil || s.direct {
		return nil, s.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Dir(file)
	if site != "" {
		dir = site
	}
	served := &stubSite{meet: s.meet, dir: dir, host: fmt.Sprintf("127.0.0.1:%d", 50001+len(s.sites)), known: site, disk: s.disk, closed: make(chan struct{})}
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
	await(t, server.sites[0].closed, "the site to close")
	restored, _, err := manager.resolvePage(t.Context(), access, PageID(info.ID), false)
	if err != nil || restored.cachedInfo().URL != smokeFileURL(index) {
		t.Fatalf("restore = %v; want the tab back at its file", err)
	}
	if len(server.sites) != 2 {
		t.Fatalf("%d sites; want a new one for the restored tab", len(server.sites))
	}
}

// A page an agent opens is served as a person's is: the same tab, opened either
// way, keeps one site, and saves it.
func TestAgentPagesAreServed(t *testing.T) {
	server := &stubServer{}
	manager, engine, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	info, err := manager.OpenFile(t.Context(), access, index, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := engineAddress(t, engine); info.URL != smokeFileURL(index) || !strings.HasPrefix(got, "http://127.0.0.1:50001/") {
		t.Fatalf("an agent's page shows %q and loaded %q; want its file, served", info.URL, got)
	}
	page := PageID(info.ID)
	personOpens(t, manager, access, page, index)
	await(t, server.sites[1].closed, "the site to close") // The tab keeps the site it has.
	p, _, err := manager.lookupOwnedPage(access, page)
	if err != nil {
		t.Fatal(err)
	}
	if site := recordOf(p, p.cachedInfo()).site; site != workspace {
		t.Fatalf("the page is saved as served from %q", site)
	}
}

// Two tabs of one site are of one origin, which lasts while either is open.
func TestTabsShareTheirSite(t *testing.T) {
	server := &stubServer{}
	manager, _, access, workspace := servedManager(t, server)
	first := PageID(personOpens(t, manager, access, "", writeSmokeFile(t, workspace, "a.html", "")).ID)
	second := PageID(personOpens(t, manager, access, "", writeSmokeFile(t, workspace, "b.html", "")).ID)
	await(t, server.sites[1].closed, "the site to close")
	for i, page := range []PageID{first, second} {
		select {
		case <-server.sites[0].closed:
			t.Fatalf("the site ended before tab %d closed", i)
		default:
		}
		if err := manager.CloseCompanionPage(t.Context(), access, page); err != nil {
			t.Fatal(err)
		}
	}
	await(t, server.sites[0].closed, "the site to close")
}

// A checkout made again at the path of one a tab still shows is another site.
func TestARecreatedCheckoutIsServedItself(t *testing.T) {
	server := &stubServer{}
	manager, engine, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	personOpens(t, manager, access, "", index)
	server.disk = 1
	info := personOpens(t, manager, access, "", index)
	if got := engineAddress(t, engine); info.URL != smokeFileURL(index) || !strings.HasPrefix(got, "http://127.0.0.1:50002/") {
		t.Fatalf("the new checkout's page shows %q and loaded %q; want its own server", info.URL, got)
	}
}

// A site opened by two tabs at once has one origin.
func TestASiteOpenedTwiceAtOnceIsOne(t *testing.T) {
	server := &stubServer{meet: make(chan struct{})}
	manager, _, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	pages := make([]PageID, 2)
	for i := range pages {
		info, err := manager.NewPage(t.Context(), access)
		if err != nil {
			t.Fatal(err)
		}
		pages[i] = PageID(info.ID)
	}
	var opening sync.WaitGroup
	for _, page := range pages {
		opening.Go(func() {
			if _, err := manager.NavigateCompanion(t.Context(), access, page, index); err != nil {
				t.Error(err)
			}
		})
	}
	opening.Wait()
	manager.served.mu.Lock()
	defer manager.served.mu.Unlock()
	if len(manager.served.origins) != 1 {
		t.Fatalf("%d origins; want one", len(manager.served.origins))
	}
}

// A tab saved before its page was served is served once it comes back.
func TestUnservedTabIsServedAfterARestart(t *testing.T) {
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
	if _, _, err := second.resolvePage(t.Context(), second.Bind(caller), page, false); err != nil {
		t.Fatal(err)
	}
	if len(server.sites) != 1 {
		t.Fatalf("%d sites; want the restored page served", len(server.sites))
	}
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
	if info.URL != smokeFileURL(next) || len(server.sites) != 2 || server.sites[1].known != workspace {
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
		if len(server.sites) != count || server.sites[count-1].known != workspace {
			t.Fatalf("%s: %d sites, the last known as %q; want %d and the workspace", what, len(server.sites), server.sites[len(server.sites)-1].known, count)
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
	await(t, server.sites[0].closed, "the site to close")
}

// A restart brings the person's tab back served from the same site.
func TestServedPageKeepsItsSiteAcrossARestart(t *testing.T) {
	config, workspace := t.TempDir(), canonical(t, t.TempDir())
	index := writeSmokeFile(t, workspace, "index.html", "")
	caller := Caller{ThreadID: "served", Workspace: workspace}
	first, _ := newRestoreManager(t, config, ManagerOptions{ServePage: (&stubServer{}).open})
	info := personOpens(t, first, first.Bind(caller), "", index)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	server := &stubServer{}
	second, _ := newRestoreManager(t, config, ManagerOptions{ServePage: server.open})
	restored, _, err := second.resolvePage(t.Context(), second.Bind(caller), PageID(info.ID), false)
	if err != nil || restored.cachedInfo().URL != smokeFileURL(index) {
		t.Fatalf("restore = %v; want the tab back at its file", err)
	}
	if len(server.sites) != 1 || server.sites[0].known != workspace {
		t.Fatalf("%d sites; want one, of the folder it was served from", len(server.sites))
	}
}

func TestPagesLoadedFromTheirFileAddress(t *testing.T) {
	for name, tt := range map[string]struct {
		file    string
		outside bool
		server  *stubServer
	}{
		"needs no origin":       {file: "a.html", server: &stubServer{direct: true}},
		"cannot be served":      {file: "a.html", server: &stubServer{err: errors.New("hidden")}},
		"not HTML":              {file: "a.png", server: &stubServer{}},
		"outside the workspace": {file: "a.html", outside: true, server: &stubServer{}},
	} {
		t.Run(name, func(t *testing.T) {
			manager, engine, access, dir := servedManager(t, tt.server)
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
