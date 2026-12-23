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
	direct bool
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

func (s *stubServer) open(file, _ string, direct bool) (ServedPage, error) {
	if s.err != nil || s.direct {
		return nil, s.err
	}
	site := &stubSite{dir: filepath.Dir(file), host: fmt.Sprintf("127.0.0.1:%d", 50001+len(s.sites)), direct: direct, closed: make(chan struct{})}
	s.sites = append(s.sites, site)
	return site, nil
}

func servedManager(t *testing.T, server *stubServer) (*Manager, *restoreEngine, Access, string) {
	t.Helper()
	manager, engine := newRestoreManager(t, t.TempDir(), ManagerOptions{ServePage: server.open})
	workspace := canonical(t, t.TempDir())
	return manager, engine, manager.Bind(Caller{ThreadID: "served", Workspace: workspace}), workspace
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
	info, err := manager.OpenFile(t.Context(), access, index, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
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

// Only a site the person opened may load from the network. The choice is the
// site's: going back to the agent's page shows, and saves, the agent's.
func TestServedSiteNetworkFollowsWhoOpenedIt(t *testing.T) {
	server := &stubServer{}
	manager, _, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	info, err := manager.OpenFile(t.Context(), access, index, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	page := PageID(info.ID)
	// Again in the same tab: the site is kept, and the spare one closed.
	if _, err := manager.OpenFile(t.Context(), access, index, OpenOptions{PageID: page}); err != nil {
		t.Fatal(err)
	}
	<-server.sites[1].closed
	if _, err := manager.NavigateCompanion(t.Context(), access, page, index); err != nil {
		t.Fatal(err)
	}
	saved := func() bool {
		t.Helper()
		p, _, err := manager.lookupOwnedPage(access, page)
		if err != nil {
			t.Fatal(err)
		}
		return recordOf(p, p.cachedInfo()).direct
	}
	if server.sites[0].direct || !server.sites[2].direct || !saved() {
		t.Fatal("the person's open did not get a site of its own, direct")
	}
	if _, err := manager.History(t.Context(), access, page, "back"); err != nil {
		t.Fatal(err)
	}
	if saved() {
		t.Fatal("back at the agent's page, the tab saves the person's choice")
	}
}

// An address copied from a served page opens as its file in another tab, which
// serves it for itself.
func TestServedAddressOpensAsItsFile(t *testing.T) {
	server := &stubServer{}
	manager, _, access, workspace := servedManager(t, server)
	index := writeSmokeFile(t, workspace, "index.html", "")
	next := writeSmokeFile(t, workspace, "next.html", "")
	if _, err := manager.OpenFile(t.Context(), access, index, OpenOptions{}); err != nil {
		t.Fatal(err)
	}
	info, err := manager.Open(t.Context(), access, "http://127.0.0.1:50001/next.html", OpenOptions{})
	if err != nil || info.URL != smokeFileURL(next) || len(server.sites) != 2 {
		t.Fatalf("opened %q, %v, %d sites; want the file, served again", info.URL, err, len(server.sites))
	}
}

// A restart brings the person's tab back with the network it had.
func TestServedPageStaysDirectAcrossARestart(t *testing.T) {
	config, workspace := t.TempDir(), canonical(t, t.TempDir())
	index := writeSmokeFile(t, workspace, "index.html", "")
	caller := Caller{ThreadID: "served", Workspace: workspace}
	first, _ := newRestoreManager(t, config, ManagerOptions{ServePage: (&stubServer{}).open})
	info, err := first.NewPage(t.Context(), first.Bind(caller))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.NavigateCompanion(t.Context(), first.Bind(caller), PageID(info.ID), index); err != nil {
		t.Fatal(err)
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
	if len(server.sites) != 1 || !server.sites[0].direct {
		t.Fatalf("sites = %+v; want one, direct", server.sites)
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
			if _, err := manager.OpenFile(t.Context(), access, file, OpenOptions{}); err != nil {
				t.Fatal(err)
			}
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
	if _, err := manager.OpenFile(t.Context(), access, index, OpenOptions{}); err != nil {
		t.Fatal(err)
	}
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
