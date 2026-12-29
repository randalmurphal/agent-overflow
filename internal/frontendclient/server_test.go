package frontendclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/uitrace"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestFrontendOpensAndManagesItsComputersWithoutContactingThem(t *testing.T) {
	kerneltest.IsolateSpawns(t)
	var requests atomic.Int32
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "computer unavailable", http.StatusServiceUnavailable)
	}))
	defer remote.Close()
	profiles := t.TempDir()
	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
		if err := deviceclient.SaveSession(profiles, deviceclient.Session{BackendID: id, BackendName: id,
			Endpoint: remote.URL, SessionID: "fixture-session", Credential: "fixture-credential", RefreshSecret: "fixture-refresh"}); err != nil {
			t.Fatal(err)
		}
	}
	sshHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(sshHome, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshHome, ".ssh", "config"), []byte("Host nexus\n  HostName 10.0.0.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Profiles: profiles, ConfigDir: t.TempDir(), ClientID: "fixture-client", ComputerID: "11111111-1111-4111-8111-111111111111",
		Assets: fstest.MapFS{"index.html": {Data: []byte("frontend fixture")}}, Version: "test",
		SSHConfigHome: sshHome, SSHConfigIsolated: true, LoopbackOnly: true}
	var painted atomic.Uint32
	cfg.SetWindowBackground = func(r, g, b uint8) error {
		painted.Store(uint32(r)<<16 | uint32(g)<<8 | uint32(b))
		return nil
	}
	configured := 0
	cfg.ConfigureUpdater = func(service *appupdate.Service) {
		if service == nil {
			t.Fatal("missing frontend updater")
		}
		configured++
	}
	s, err := Serve(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	page, err := url.Parse(s.AppURL())
	if err != nil {
		t.Fatal(err)
	}
	if page.Query().Get("mode") != "frontend" || page.Query().Get("computer") != cfg.ComputerID || page.Query().Get("cid") != cfg.ClientID {
		t.Fatalf("wrong frontend page identity: %s", page)
	}
	bootstrap := func() transport.Bootstrap {
		t.Helper()
		ticket, err := s.MintPageTicket()
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.Get("http://" + s.Addr() + "/bootstrap.json?t=" + url.QueryEscape(ticket))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := res.Body.Close(); err != nil {
				t.Errorf("close bootstrap body: %v", err)
			}
		}()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("bootstrap: %d", res.StatusCode)
		}
		var manifest transport.Bootstrap
		if err := json.NewDecoder(res.Body).Decode(&manifest); err != nil {
			t.Fatal(err)
		}
		return manifest
	}
	manifest := bootstrap()
	if manifest.BackendID != "" || manifest.ReplicaGeneration != "" || len(manifest.Backends) != 2 {
		t.Fatalf("controller claimed an execution store or lost computers: %+v", manifest)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+s.Addr()+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + s.transport.Token()}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close websocket: %v", err)
		}
	}()
	call := func(method string, args ...any) transport.ServerFrame {
		t.Helper()
		params := make([]json.RawMessage, len(args))
		for i, arg := range args {
			params[i], _ = json.Marshal(arg)
		}
		if err := wsjson.Write(ctx, conn, transport.ClientFrame{Type: "rpc", ID: "call", Method: method, Params: params}); err != nil {
			t.Fatal(err)
		}
		for {
			var frame transport.ServerFrame
			if err := wsjson.Read(ctx, conn, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.ID == "call" {
				return frame
			}
		}
	}
	if result := call("SetWindowBackgroundColor", "#fdf6e3"); result.Error != nil || painted.Load() != 0xfdf6e3 {
		t.Fatalf("local window paint: %+v, color=%x", result, painted.Load())
	}
	if result := call("ListBackends"); result.Error != nil || !strings.Contains(string(result.Result), cfg.ComputerID) {
		t.Fatalf("computer list: %+v", result)
	}
	if result := call("CheckForUpdate"); result.Error != nil || !strings.Contains(string(result.Result), `"supported":false`) || configured != 1 {
		t.Fatalf("local updater boot/status: %+v, configured=%d", result, configured)
	}
	if result := call("GetUpdaterStatus"); result.Error != nil || !strings.Contains(string(result.Result), `"phase":""`) {
		t.Fatalf("updater status: %+v", result)
	}
	if result := call("CancelRestartToUpdate"); result.Error != nil {
		t.Fatalf("cancel restart: %+v", result)
	}
	if result := call("RequestWebviewMemoryTrim", true); result.Error != nil || string(result.Result) != `"unsupported"` {
		t.Fatalf("webview memory trim: %+v", result)
	}
	if result := call("AppendUIRenderTraceBatch", []string{`{"event":"test"}`}); result.Error != nil || string(result.Result) == `""` {
		t.Fatalf("ui render trace append: %+v", result)
	}
	if result := call("BookmarkUIRenderTrace"); result.Error != nil || string(result.Result) == `""` {
		t.Fatalf("ui render trace bookmark: %+v", result)
	}
	ticket := call("MintDesktopDownloadTicket", "pair.txt", "text/plain", 4)
	if !buildvariant.RemoteAccess {
		for _, reply := range []transport.ServerFrame{ticket, call("OpenSSHWorkspace", "nexus", "/repo", "", 0, 0, "no-editor")} {
			if reply.Error == nil || !strings.Contains(reply.Error.Message, buildvariant.ErrRemoteAccessUnavailable.Error()) {
				t.Fatalf("noremote desktop action: %+v", reply)
			}
		}
	} else {
		var endpoint string
		if ticket.Error != nil || json.Unmarshal(ticket.Result, &endpoint) != nil {
			t.Fatalf("desktop ticket: %+v", ticket)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+s.Addr()+endpoint, strings.NewReader("test"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "downloads", "pair.txt"))
		if err != nil || string(data) != "test" || resp.StatusCode != http.StatusOK {
			t.Fatalf("standalone download: status %d, data %q, err %v", resp.StatusCode, data, err)
		}
	}
	sshHosts := call("ListSSHConfigHosts")
	if buildvariant.RemoteAccess {
		if sshHosts.Error != nil || string(sshHosts.Result) != `["nexus"]` {
			t.Fatalf("ssh config hosts: %+v", sshHosts)
		}
	} else {
		if sshHosts.Error == nil || sshHosts.Error.Code != transport.ErrCodeMethodError || !strings.Contains(sshHosts.Error.Message, buildvariant.ErrRemoteAccessUnavailable.Error()) {
			t.Fatalf("noremote ssh config hosts: %+v", sshHosts)
		}
	}
	if result := call("HighlightCode", map[string]string{"lang": "go", "source": "func answer() int { return 42 }"}); result.Error != nil || !strings.Contains(string(result.Result), `"lang":"go"`) || !strings.Contains(string(result.Result), `"r":`) {
		t.Fatalf("local stateless highlighting: %+v", result)
	}
	if result := call("GetClientPreferences"); result.Error != nil || string(result.Result) != `""` {
		t.Fatalf("initial client preferences: %+v", result)
	}
	if result := call("SetClientPreferences", `{"fontSize":15,"paneDensity":"compact"}`); result.Error != nil {
		t.Fatalf("set client preferences: %+v", result)
	}
	if result := call("GetClientPreferences"); result.Error != nil || string(result.Result) != `"{\"fontSize\":15,\"paneDensity\":\"compact\"}"` {
		t.Fatalf("round-tripped client preferences: %+v", result)
	}
	if result := call("SetClientPreferences", `[]`); result.Error == nil {
		t.Fatalf("expected error for non-object client preferences: %+v", result)
	}
	if result := call("GetThread", "irrelevant"); result.Error == nil || result.Error.Code != transport.ErrCodeMethodNotFound {
		t.Fatalf("controller exposed execution: %+v", result)
	}
	if result := call("RemoveBackend", cfg.ComputerID, false); result.Error != nil {
		t.Fatalf("remove: %+v", result)
	}
	if len(bootstrap().Backends) != 1 {
		t.Fatal("removing the launch target lost another computer")
	}
	if requests.Load() != 0 {
		t.Fatalf("opening/managing the frontend contacted a computer %d times", requests.Load())
	}
	// The local root contains presentation files, never an execution history DB.
	matches, err := filepath.Glob(filepath.Join(cfg.ConfigDir, "*.db"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("unexpected local database: %v %v", matches, err)
	}
	res, err := http.Get("http://" + s.Addr() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	if err := res.Body.Close(); err != nil {
		t.Fatalf("close assets body: %v", err)
	}
	if err != nil || string(body) != "frontend fixture" {
		t.Fatalf("assets: %q %v", body, err)
	}
}

func TestListSSHConfigHostsIsolatedEmptyReturnsEmptySlice(t *testing.T) {
	s := &service{cfg: Config{SSHConfigIsolated: true}}
	hosts, err := s.ListSSHConfigHosts(t.Context())
	if err != nil {
		t.Fatalf("ListSSHConfigHosts: %v", err)
	}
	if hosts == nil || len(hosts) != 0 {
		t.Fatalf("hosts = %#v, want empty non-nil slice", hosts)
	}
}

func TestServePrunesStaleUITraceBookmarks(t *testing.T) {
	kerneltest.IsolateSpawns(t)
	configDir := t.TempDir()
	bookmarksDir := filepath.Join(configDir, uitrace.DirName, uitrace.BookmarkSubdir)
	if err := os.MkdirAll(bookmarksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(bookmarksDir, "bug-report-old.jsonl")
	freshPath := filepath.Join(bookmarksDir, "bug-report-fresh.jsonl")
	for _, path := range []string{oldPath, freshPath} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().AddDate(0, 0, -45)
	if err := os.Chtimes(oldPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	s, err := Serve(Config{
		Profiles:          t.TempDir(),
		ConfigDir:         configDir,
		ClientID:          "prune-client",
		Assets:            fstest.MapFS{"index.html": {Data: []byte("ok")}},
		Version:           "test",
		LoopbackOnly:      true,
		SSHConfigIsolated: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})

	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale bookmark %s still exists (err=%v)", oldPath, err)
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Fatalf("fresh bookmark %s missing: %v", freshPath, err)
	}
}
