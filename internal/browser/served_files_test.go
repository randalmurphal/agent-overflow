package browser

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// stubFiles serves the workspace at one origin and counts what it is asked.
type stubFiles struct {
	err    error
	opened []string
	closed bool
}

func (s *stubFiles) Open(file, workspace string) (string, string, error) {
	if s.err != nil {
		return "", "", s.err
	}
	s.opened = append(s.opened, file)
	rel, err := filepath.Rel(workspace, file)
	return "http://127.0.0.1:50001/" + filepath.ToSlash(rel) + "?ao_preview=once", workspace, err
}

func (s *stubFiles) Close() { s.closed = true }

func servedManager(t *testing.T, files *stubFiles) (*Manager, *restoreEngine, Access, string) {
	t.Helper()
	manager, engine := newRestoreManager(t, t.TempDir(), ManagerOptions{Files: files})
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

// The engine loads a workspace page over HTTP while the tab keeps the file's
// own address, so a suspended tab comes back from a server that is gone.
func TestWorkspacePageIsServedUnderItsFileAddress(t *testing.T) {
	files := &stubFiles{}
	manager, engine, access, workspace := servedManager(t, files)
	index := writeSmokeFile(t, workspace, "index.html", `<script type="module" src="/app.js"></script>`)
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
		"http://127.0.0.1:50001/":                       smokeFileURL(index),
		"http://127.0.0.1:50001/b.html?q=1#x":           smokeFileURL(filepath.Join(workspace, "b.html")) + "?q=1#x",
		"http://127.0.0.1:50001/settings":               smokeFileURL(index),
		"http://127.0.0.1:50001" + workspace + "/c.png": smokeFileURL(filepath.Join(workspace, "c.png")),
		"http://127.0.0.1:50002/":                       "http://127.0.0.1:50002/",
	} {
		if got := p.shownLocation(pageLocation{URL: raw}, smokeFileURL(index)).URL; got != want {
			t.Errorf("%s shows as %s, want %s", raw, got, want)
		}
	}
	if err := manager.SuspendThread(context.Background(), access.ThreadID()); err != nil {
		t.Fatal(err)
	}
	restored, _, err := manager.resolvePage(t.Context(), access, PageID(info.ID), false)
	if err != nil || restored.cachedInfo().URL != smokeFileURL(index) {
		t.Fatalf("restore = %v; want the tab back at its file", err)
	}
	if len(files.opened) != 2 {
		t.Fatalf("served %v; want the restored tab served again", files.opened)
	}
	if err := manager.Close(); err != nil || !files.closed {
		t.Fatalf("Close = %v, server closed %v", err, files.closed)
	}
}

// Pages only their own file address can show keep loading from it.
func TestPagesLoadedFromTheirFileAddress(t *testing.T) {
	for name, tt := range map[string]struct {
		file, content string
		outside       bool
		refuse        error
	}{
		"names file addresses":  {file: "a.html", content: `<img src="file:///tmp/a.png">`},
		"not HTML":              {file: "a.png"},
		"outside the workspace": {file: "a.html", outside: true},
		"refused by the server": {file: "a.html", refuse: errors.New("hidden")},
	} {
		t.Run(name, func(t *testing.T) {
			files := &stubFiles{err: tt.refuse}
			manager, engine, access, dir := servedManager(t, files)
			if tt.outside {
				dir = canonical(t, t.TempDir())
				manager.mu.Lock()
				manager.config.AllowOutsideWorkspace = true
				manager.mu.Unlock()
			}
			file := writeSmokeFile(t, dir, tt.file, tt.content)
			if _, err := manager.OpenFile(t.Context(), access, file, OpenOptions{}); err != nil {
				t.Fatal(err)
			}
			if got := engineAddress(t, engine); got != smokeFileURL(file) || len(files.opened) != 0 {
				t.Fatalf("engine loaded %q, served %v; want the file's address", got, files.opened)
			}
		})
	}
}

// Workspaces share a cookie jar, never their files: only a workspace's own
// pages may navigate to its served origin.
func TestServedOriginBelongsToItsWorkspace(t *testing.T) {
	manager, _, access, workspace := servedManager(t, &stubFiles{})
	index := writeSmokeFile(t, workspace, "index.html", "")
	if _, err := manager.OpenFile(t.Context(), access, index, OpenOptions{}); err != nil {
		t.Fatal(err)
	}
	served := (&url.URL{Scheme: "http", Host: "127.0.0.1:50001", Path: "/index.html"}).String()
	for name, tt := range map[string]struct {
		caller Caller
		want   bool
	}{
		"its workspace":     {access.Caller(), true},
		"another workspace": {Caller{Workspace: t.TempDir()}, false},
		"no workspace":      {Caller{}, false},
	} {
		if got := manager.navigationAllowed(tt.caller, served); got != tt.want {
			t.Errorf("%s: allowed %v, want %v", name, got, tt.want)
		}
	}
	if !manager.navigationAllowed(Caller{}, "http://127.0.0.1:3000/") {
		t.Error("refused a dev server")
	}
}
