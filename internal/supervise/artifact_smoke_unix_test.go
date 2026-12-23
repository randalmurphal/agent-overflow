//go:build !windows

package supervise_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/localcontrol"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	_ "modernc.org/sqlite"
)

// TestProductionServiceArtifact is an opt-in gate over two actual builds.
// Ordinary go-test never starts a production app. Both versions run against
// the same disposable database and an empty home, with mocked startup probes.
func TestProductionServiceArtifact(t *testing.T) {
	baseline := os.Getenv("AO_SERVICE_SMOKE_BASELINE")
	candidate := os.Getenv("AO_SERVICE_SMOKE_CANDIDATE")
	if baseline == "" && candidate == "" {
		t.Skip("set AO_SERVICE_SMOKE_BASELINE and AO_SERVICE_SMOKE_CANDIDATE to two production artifacts")
	}
	if !filepath.IsAbs(baseline) || !filepath.IsAbs(candidate) {
		t.Fatal("both artifact paths must be absolute")
	}
	isolation := kerneltest.IsolateSpawns(t)
	// No inherited developer PATH, provider homes, agents, tokens or proxy.
	guardBin := t.TempDir()
	for _, name := range []string{"claude", "codex", "agy"} {
		if err := os.Symlink(isolation.PoisonedBinary, filepath.Join(guardBin, name)); err != nil {
			t.Fatal(err)
		}
	}
	// Shell PATH synchronization is part of a real boot. Execute its probe
	// without sourcing system login profiles that could restore a real CLI.
	shell := filepath.Join(guardBin, "isolated-shell")
	mockexec.WriteFile(t, shell, []byte("#!/bin/sh\nexec /bin/sh -c \"$2\"\n"), 0o700)
	guardPath := guardBin + ":/usr/bin:/bin"
	t.Setenv("PATH", guardPath)
	t.Setenv("SHELL", shell)
	env := []string{"PATH=" + guardPath, "SHELL=" + shell, "HOME=" + isolation.Home, "USERPROFILE=" + isolation.Home,
		"XDG_CONFIG_HOME=" + isolation.Home, "XDG_DATA_HOME=" + isolation.Home, "XDG_CACHE_HOME=" + isolation.Home,
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1,localhost"}
	dataRoot := t.TempDir()
	// --data-dir overrides the config ROOT; the app adds agent-overflow.
	data := filepath.Join(dataRoot, appdirs.DirName)
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	providerSettings := kerneltest.ProviderBinarySettings(isolation.PoisonedBinary)
	// Production boot probes Claude discovery, the Codex model catalog, and
	// Antigravity availability. Mock or disable those explicit boundaries; PATH
	// remains poisoned for lost settings.
	providerSettings["claudeBinaryPath"] = testutil.WriteMockClaudeInit(t, t.TempDir(), "")
	providerSettings["codexBinaryPath"] = testutil.WriteMockCodexSession(t, t.TempDir(), map[string]string{
		"initialize": `{"jsonrpc":"2.0","id":%d,"result":{}}`,
		"model/list": `{"jsonrpc":"2.0","id":%d,"result":{"data":[]}}`,
		"":           `{"jsonrpc":"2.0","id":%d,"error":{"code":-32601,"message":"not a startup probe"}}`,
	})
	providerSettings["agyBinaryPath"] = filepath.Join(t.TempDir(), "no-agy")
	settings, err := json.Marshal(providerSettings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	layout, err := supervise.NewLayout(data)
	if err != nil {
		t.Fatal(err)
	}
	oldVersion := stageProductionArtifact(t, layout, baseline)
	newVersion := stageProductionArtifact(t, layout, candidate)
	if oldVersion == newVersion {
		t.Fatal("the artifacts must report distinct versions")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Errorf("close listener: %v", err)
	}
	log, err := os.CreateTemp(t.TempDir(), "service-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := log.Close(); err != nil {
			t.Errorf("close log: %v", err)
		}
	}()
	t.Cleanup(func() {
		if t.Failed() {
			body, _ := os.ReadFile(log.Name())
			t.Logf("isolated backend log:\n%s", body)
		}
	})
	oldBinary, err := layout.VersionBinary(oldVersion)
	if err != nil {
		t.Fatal(err)
	}
	newBinary, err := layout.VersionBinary(newVersion)
	if err != nil {
		t.Fatal(err)
	}
	startSupervisor := func(supervisorBinary, wantVersion string) (string, func()) {
		t.Helper()
		cmd := exec.Command(supervisorBinary, "supervise", "--data-dir", dataRoot, "--listen", address)
		cmd.Env = env
		cmd.Stdout = log
		cmd.Stderr = log
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %s supervise: %v", supervisorBinary, err)
		}
		exited := make(chan struct{})
		var exitErr error
		go func() {
			exitErr = cmd.Wait()
			close(exited)
		}()
		stopped := false
		stop := func() {
			t.Helper()
			if stopped {
				return
			}
			stopped = true
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("signal supervisor %s: %v", supervisorBinary, err)
			}
			select {
			case <-exited:
				if exitErr != nil {
					t.Errorf("supervisor %s exited with error: %v", supervisorBinary, exitErr)
				}
			case <-time.After(15 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-exited
				t.Errorf("supervisor %s did not stop its child", supervisorBinary)
			}
		}
		t.Cleanup(stop)
		identity, err := awaitProductionProcess(address, data, wantVersion, time.Now().Add(productionArtifactWait), exited, &exitErr)
		if err != nil {
			t.Fatal(err)
		}
		return identity, stop
	}

	// 1. Run the real shipped baseline supervisor on the fresh root. It adopts
	// the staged baseline, writes service-state.json, and serves baseline.
	identity, stop := startSupervisor(oldBinary, oldVersion)
	verifyProductionBridge(t, address, data, oldVersion, identity)
	stop()

	// A real SQLite row proves the update preserves existing data; the
	// backend identity above independently proves the install is retained.
	database := filepath.Join(data, "agent-overflow.db")
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE service_smoke_marker (value TEXT NOT NULL); INSERT INTO service_smoke_marker VALUES ('retained across trial')")
	if err := db.Close(); err != nil {
		t.Errorf("close db: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	state, found, err := supervise.LoadState(layout)
	if err != nil || !found {
		t.Fatalf("baseline state: found=%v, err=%v", found, err)
	}
	if state.ActiveVersion != oldVersion {
		t.Fatalf("baseline state active version = %q, want %q", state.ActiveVersion, oldVersion)
	}
	state, err = state.Begin("production-artifact-smoke", newVersion, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := supervise.SaveState(layout, state); err != nil {
		t.Fatal(err)
	}

	// 2. Run the real baseline supervisor again with the pending update: it
	// snapshots SQLite, starts the candidate as a trial over the real IPC
	// channel, commits service-state.json, deletes the snapshot, and keeps
	// serving the candidate.
	updatedIdentity, stop := startSupervisor(oldBinary, newVersion)
	waitfor.Within(t, productionArtifactWait, "durable trial commit", func() bool {
		state, found, err := supervise.LoadState(layout)
		return err == nil && found && state.Update != nil && state.Update.State == supervise.UpdateCommitted
	})
	if _, err := os.Stat(layout.SnapshotDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot directory after commit: err=%v, want not exist", err)
	}
	verifyProductionBridge(t, address, data, newVersion, updatedIdentity)
	stop()

	// 3. Restart under the candidate's own supervisor binary on the committed state.
	restartedIdentity, stop := startSupervisor(newBinary, newVersion)
	verifyProductionBridge(t, address, data, newVersion, restartedIdentity)
	stop()

	if updatedIdentity != identity || restartedIdentity != identity {
		t.Fatal("updating or restarting changed the backend identity")
	}
	db, err = sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	}()
	var marker string
	if err := db.QueryRow("SELECT value FROM service_smoke_marker").Scan(&marker); err != nil || marker != "retained across trial" {
		t.Fatalf("persisted row after update and restart: %q, %v", marker, err)
	}
	var integrity string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("database integrity after update: %q, %v", integrity, err)
	}
	t.Logf("production artifacts: %s → %s; real baseline supervisor committed trial, candidate supervisor restart retained identity and SQLite data", oldVersion, newVersion)
}

func stageProductionArtifact(t *testing.T, layout supervise.Layout, source string) string {
	t.Helper()
	// Work on a copy: extraction must not create files next to the caller's
	// release artifact, which may live in a read-only download directory.
	hash := sha256.New()
	copyPath := mockexec.CopyFile(t, filepath.Join(t.TempDir(), filepath.Base(source)), source, 0o700, hash)
	assetName := filepath.Base(source)
	if strings.HasSuffix(assetName, ".zip") {
		assetName = "agent-overflow-darwin-" + runtime.GOARCH + ".zip"
	}
	artifact, err := supervise.PrepareArtifact(context.Background(), copyPath, assetName, hex.EncodeToString(hash.Sum(nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer artifact.Close()
	answer, err := supervise.PreflightBinary(context.Background(), artifact.Binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervise.CheckPreflight(answer); err != nil {
		t.Fatal(err)
	}
	if err := artifact.Stage(layout, answer.Version); err != nil {
		t.Fatal(err)
	}
	return answer.Version
}

const (
	productionArtifactWait = 40 * time.Second
	productionArtifactPoll = 50 * time.Millisecond
)

// awaitProductionBackend waits until the backend at address runs
// wantVersion and is ready, and returns its identity. /healthz is liveness:
// it answers, with the identity, while the backend migrates. Readiness is
// /bootstrap.json answering 200, which it does once its start finishes and
// answers 503 with the startup progress before. The request presents the
// launch credential the backend publishes in its control file. It spaces
// its probes by productionArtifactPoll: each is an HTTP round trip to a
// backend process that pushes nothing, and its own test drives it from a
// goroutine, where waitfor cannot fail the test.
func awaitProductionBackend(address, data, wantVersion string, deadline time.Time) (string, error) {
	return awaitProductionProcess(address, data, wantVersion, deadline, nil, nil)
}

func awaitProductionProcess(address, data, wantVersion string, deadline time.Time, exited <-chan struct{}, exitErr *error) (string, error) {
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	last := errors.New("no answer yet")
	for time.Now().Before(deadline) {
		identity, err := productionBackendReady(client, address, data, wantVersion)
		if err == nil {
			return identity, nil
		}
		last = err
		if exited != nil {
			select {
			case <-exited:
				if exitErr != nil && *exitErr != nil {
					return "", fmt.Errorf("supervisor exited before %s became ready: %w", wantVersion, *exitErr)
				}
				return "", fmt.Errorf("supervisor exited cleanly before %s became ready", wantVersion)
			case <-time.After(productionArtifactPoll):
			}
		} else {
			time.Sleep(productionArtifactPoll)
		}
	}
	return "", errors.New("timed out waiting for a ready production backend " + wantVersion + ": " + last.Error())
}

// verifyProductionBridge proves a running production backend speaks the HTTP
// /healthz, WebSocket hello, and numeric bridge RPC dialect that the
// candidate's internal/transport contract expects.
func verifyProductionBridge(t *testing.T, address, data, wantVersion, wantIdentity string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()

	var health transport.Health
	if err := productionGet(client, "http://"+address+transport.HealthPath, "", &health); err != nil {
		t.Fatalf("GET %s: %v", transport.HealthPath, err)
	}
	if health.Version != wantVersion || health.BackendID != wantIdentity {
		t.Fatalf("GET %s = {Version:%q BackendID:%q}, want {%q %q}",
			transport.HealthPath, health.Version, health.BackendID, wantVersion, wantIdentity)
	}
	if proto := transport.NormalizeProtocolVersion(health.ProtocolVersion); proto < 1 {
		t.Fatalf("GET %s protocolVersion = %d (raw %d), want >= 1", transport.HealthPath, proto, health.ProtocolVersion)
	}

	endpoint, err := localcontrol.Read(data)
	if err != nil {
		t.Fatalf("read local control endpoint: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + endpoint.Token}}
	conn, _, err := websocket.Dial(ctx, "ws://"+endpoint.Address+transport.WSPath, &websocket.DialOptions{
		HTTPHeader: header,
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("dial %s: %v", transport.WSPath, err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(transport.DefaultReadLimit)

	var hello rpcclient.Hello
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		t.Fatalf("read websocket hello frame: %v", err)
	}
	if hello.Type != "hello" {
		t.Fatalf("first websocket frame type = %q, want %q", hello.Type, "hello")
	}
	if hello.BackendID != wantIdentity {
		t.Fatalf("hello backendId = %q, want %q", hello.BackendID, wantIdentity)
	}
	if hello.LaunchID == "" {
		t.Fatal("hello launchId is empty")
	}
	if proto := transport.NormalizeProtocolVersion(hello.ProtocolVersion); proto < 1 {
		t.Fatalf("hello protocolVersion = %d (raw %d), want >= 1", proto, hello.ProtocolVersion)
	}

	var statusMethod transport.MethodMeta
	var found bool
	for _, meta := range transport.GeneratedMethods {
		if meta.Name == "GetServiceUpdateStatus" {
			statusMethod = meta
			found = true
			break
		}
	}
	if !found || !statusMethod.Bridge {
		t.Fatalf("GetServiceUpdateStatus missing or not marked Bridge in transport.GeneratedMethods: found=%v meta=%+v", found, statusMethod)
	}

	const callID = "smoke-bridge-status"
	req := transport.ClientFrame{Type: "rpc", ID: callID, MethodID: statusMethod.ID}
	if err := wsjson.Write(ctx, conn, req); err != nil {
		t.Fatalf("write GetServiceUpdateStatus bridge frame: %v", err)
	}
	for {
		var frame transport.ServerFrame
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			t.Fatalf("read GetServiceUpdateStatus bridge response: %v", err)
		}
		if frame.Type != "rpc" || frame.ID != callID {
			continue
		}
		if frame.Error != nil {
			t.Fatalf("GetServiceUpdateStatus bridge error: %+v", frame.Error)
		}
		var status struct {
			Supervised     bool   `json:"supervised"`
			CurrentVersion string `json:"currentVersion"`
			Phase          string `json:"phase"`
		}
		if err := json.Unmarshal(frame.Result, &status); err != nil {
			t.Fatalf("decode GetServiceUpdateStatus result %s: %v", string(frame.Result), err)
		}
		if !status.Supervised {
			t.Fatalf("GetServiceUpdateStatus.supervised = false, want true (backend=%s)", wantVersion)
		}
		if status.CurrentVersion != wantVersion {
			t.Fatalf("GetServiceUpdateStatus.currentVersion = %q, want %q", status.CurrentVersion, wantVersion)
		}
		if status.Phase == "" {
			t.Fatalf("GetServiceUpdateStatus.phase is empty (backend=%s)", wantVersion)
		}
		return
	}
}

func productionBackendReady(client *http.Client, address, data, wantVersion string) (string, error) {
	var health transport.Health
	if err := productionGet(client, "http://"+address+transport.HealthPath, "", &health); err != nil {
		return "", err
	}
	if health.Version != wantVersion {
		return "", errors.New("/healthz names version " + health.Version)
	}
	// The control file of a launch that has finished its start. An earlier
	// launch's file holds a token this backend refuses.
	endpoint, err := localcontrol.Read(data)
	if err != nil {
		return "", err
	}
	var manifest transport.Bootstrap
	if err := productionGet(client, "http://"+address+transport.BootstrapPath, endpoint.Token, &manifest); err != nil {
		return "", err
	}
	if manifest.BackendID == "" {
		return "", errors.New("/bootstrap.json names no backend")
	}
	return manifest.BackendID, nil
}

func productionGet(client *http.Client, url, token string, into any) (err error) {
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	if response.StatusCode != http.StatusOK {
		return errors.New(url + " answered " + response.Status)
	}
	return json.NewDecoder(response.Body).Decode(into)
}

// TestAwaitProductionBackendWaitsForReadiness: the smoke stops each backend
// once it counts as up, so one that has not finished starting must not
// count. /healthz answers throughout, as liveness does: first without an
// identity, while the migrations run, then with one once the store opens.
// /bootstrap.json meanwhile refuses the previous launch's token, then
// answers 503 with the startup progress, then 200.
func TestAwaitProductionBackendWaitsForReadiness(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	const version, identity = "0.0.900", "backend-1"
	const (
		migrating = iota
		storeOpen
		ready
	)
	var (
		phase       atomic.Int32
		held        atomic.Int32
		heldEnough  = make(chan struct{})
		stale, live = "previous-launch", "this-launch"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case transport.HealthPath:
			health := transport.Health{Version: version}
			if phase.Load() != migrating {
				health.BackendID = identity
			}
			_ = json.NewEncoder(w).Encode(health)
		case transport.BootstrapPath:
			if r.Header.Get("Authorization") != "Bearer "+live {
				http.NotFound(w, r)
				return
			}
			if phase.Load() != ready {
				if held.Add(1) == 3 {
					close(heldEnough)
				}
				startupprogress.Write(w, startupprogress.Progress{Phase: "app.init_subsystems", Detail: "Starting"})
				return
			}
			_ = json.NewEncoder(w).Encode(transport.Bootstrap{BackendID: identity})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	address := server.Listener.Addr().String()
	if err := localcontrol.Publish(data, address, stale); err != nil {
		t.Fatal(err)
	}
	type result struct {
		identity string
		err      error
	}
	done := make(chan result, 1)
	go func() {
		id, err := awaitProductionBackend(address, data, version, time.Now().Add(30*time.Second))
		done <- result{id, err}
	}()
	// Migrating, with the previous launch's control file.
	select {
	case got := <-done:
		t.Fatalf("the wait ended while the migrations run: %q, %v", got.identity, got.err)
	case <-time.After(10 * productionArtifactPoll):
	}
	// The store is open and /healthz names the identity; this launch's token
	// gets 503 while the start continues.
	phase.Store(storeOpen)
	if err := localcontrol.Publish(data, address, live); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		t.Fatalf("the wait ended before the backend was ready: %q, %v", got.identity, got.err)
	case <-heldEnough:
	}
	select {
	case got := <-done:
		t.Fatalf("the wait ended before the backend was ready: %q, %v", got.identity, got.err)
	default:
	}
	phase.Store(ready)
	select {
	case got := <-done:
		if got.err != nil || got.identity != identity {
			t.Fatalf("a ready backend: %q, %v", got.identity, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the smoke did not count a ready backend up")
	}
	// Ready, but not the version the smoke waits for.
	if id, err := awaitProductionBackend(address, data, "0.0.901", time.Now().Add(5*productionArtifactPoll)); err == nil {
		t.Fatalf("the smoke counted another version up: %q", id)
	}
}
