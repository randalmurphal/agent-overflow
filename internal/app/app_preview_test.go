package app

import (
	"context"
	"os"
	"slices"
	"testing"

	"agent-overflow/internal/devscan"
	"agent-overflow/internal/previewapp"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/terminal"
	"agent-overflow/internal/transport"
)

// The preview service's own behavior is tested in internal/previewapp.
// These tests cover the App's wiring of it: the owners, the off-machine
// gate, the sources, the published channel, isolation and shutdown.

// fakeScanner records what it was asked and answers what it was told to.
type fakeScanner struct {
	servers []devscan.DevServer
	err     error

	calls   int
	owners  []devscan.Owner
	allowed []int
}

func (f *fakeScanner) Scan(_ context.Context, owners []devscan.Owner, allowed []int) ([]devscan.DevServer, error) {
	f.calls++
	f.owners = owners
	f.allowed = allowed
	if f.err != nil {
		return nil, f.err
	}
	return f.servers, nil
}

// newPreviewTestApp builds an App whose preview service scans with scanner.
func newPreviewTestApp(t *testing.T, scanner previewapp.Scanner) *App {
	t.Helper()
	app := &App{}
	app.setSettingsService(settings.NewService(t.TempDir()))
	app.previewOnce.Do(func() {
		app.preview = previewapp.New(app.previewDeps(), previewapp.WithScanner(scanner))
	})
	return app
}

// An isolated boot is the production binary, so testing.Testing() does
// not protect it: its scope decides. The scope is always this backend's
// own tree, which holds its providers and terminals, plus any valid pids
// it was given.
func TestConfigureIsolationScopesTheDevServerScan(t *testing.T) {
	t.Parallel()
	self := os.Getpid()
	for _, tc := range []struct {
		name      string
		scope     []int
		wantRoots []int
	}{
		{"no scope", nil, []int{self}},
		{"only non-positive pids", []int{0, -3}, []int{self}},
		{"a scope", []int{4242, 0}, []int{4242, self}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &App{}
			ConfigureIsolation(app, IsolationConfig{ScanScopePIDs: tc.scope})
			if got := app.previewApplication().ScanScope(); !slices.Equal(got, tc.wantRoots) {
				t.Fatalf("scan scope = %v, want %v", got, tc.wantRoots)
			}
		})
	}
}

// ConfigureIsolation builds the preview service before Start installs the
// settings service and transport server, so the service must read them
// when used rather than capture what existed when it was built.
func TestThePreviewServiceReadsDependenciesInstalledAfterItWasBuilt(t *testing.T) {
	t.Parallel()
	app := &App{}
	ConfigureIsolation(app, IsolationConfig{})
	app.setSettingsService(settings.NewService(t.TempDir()))
	app.SetTransportServer(startTestTransportServer(t))
	t.Cleanup(func() { _ = app.closePreviewGateway() })

	if app.previewGateway() == nil {
		t.Fatal("the preview service did not see the transport server installed after it was built")
	}
	if _, err := app.previewApplication().AllowPort(context.Background(), 70000); err == nil ||
		err.Error() == "settings service unavailable" {
		t.Fatalf("AllowPort = %v, want the settings service's own refusal", err)
	}
}

// GetDevServers scans with the App's owners and the persisted set, and a
// changed list is announced on its channel. The owner is a running thread
// terminal, so an Owners dependency that dropped the App's processes fails.
func TestGetDevServersScansTheAppsOwnersAndPublishes(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}}
	app := newPreviewTestApp(t, scanner)
	app.terminals = terminal.NewManager(nil, nil)
	t.Cleanup(func() { _ = app.terminals.Shutdown() })
	term, err := app.terminals.Open("thread-a", terminal.SessionOptions{
		Reaper: procutiltest.Reaper(), Shell: "/bin/sh", Args: []string{"-c", "sleep 30"}, Cwd: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	var emitted []devscan.DevServerList
	app.setTestEmitHook(func(name string, data any) {
		if name == "devserver:list" {
			if list, ok := data.(devscan.DevServerList); ok {
				emitted = append(emitted, list)
			}
		}
	})

	list, err := app.GetDevServers(context.Background())
	if err != nil {
		t.Fatalf("GetDevServers: %v", err)
	}
	wantOwners := []devscan.Owner{{ThreadID: "thread-a", PID: term.PID, PGID: term.PID}}
	if scanner.calls != 1 || !slices.Equal(scanner.owners, wantOwners) || len(scanner.allowed) != 0 {
		t.Fatalf("scan calls = %d owners = %+v allowed = %v, want one scan with owners %+v and no allowed ports",
			scanner.calls, scanner.owners, scanner.allowed, wantOwners)
	}
	if len(list.Servers) != 1 || list.Servers[0].Port != 5173 {
		t.Fatalf("servers = %+v", list.Servers)
	}
	if len(emitted) != 1 || len(emitted[0].Servers) != 1 {
		t.Fatalf("devserver:list emits = %+v, want the one changed list", emitted)
	}
}

// The whole reason the loop has a gate: on an install nobody is watching
// this machine from, discovery must not run at all.
func TestDevServerScansAreGatedOnAnOffMachineViewer(t *testing.T) {
	t.Parallel()
	app := newPreviewTestApp(t, &fakeScanner{})

	if app.devServerScanWanted() {
		t.Fatal("a scan was wanted with no event bus at all")
	}

	bus := transport.NewEventBus(8)
	defer bus.Close()
	app.SetEventBus(bus)
	if app.devServerScanWanted() {
		t.Fatal("a scan was wanted with nobody subscribed")
	}

	// The webview in front of the machine is not a reason to scan.
	local := bus.Subscribe()
	defer local.Close()
	local.SetOriginLoopback(true)
	if app.devServerScanWanted() {
		t.Fatal("the local webview alone made the backend scan")
	}
}

// A backend with no sessions and no terminals owns nothing, so nothing
// can be attributed to a thread. The nil managers are the shape every
// fixture that never called Start has, and the owner walk must read them
// as "no owners" rather than dereference them.
func TestDevServerOwnersAreEmptyWithNothingRunning(t *testing.T) {
	t.Parallel()
	app := newPreviewTestApp(t, &fakeScanner{})
	if owners := app.devServerOwners(); len(owners) != 0 {
		t.Fatalf("owners = %+v, want none", owners)
	}
}

// The preview host is the sources' answer. On a loopback-only backend with
// no tailnet neither source can serve, so the host is empty and the client
// renders its own sentence.
func TestPreviewHostIsEmptyWhenNoSourceCanServe(t *testing.T) {
	t.Parallel()
	app := newPreviewTestApp(t, &fakeScanner{})
	if host := app.previewApplication().PreviewHost(); host != "" {
		t.Fatalf("PreviewHost = %q with no transport server", host)
	}

	app.SetTransportServer(startTestTransportServer(t))
	if host := app.previewApplication().PreviewHost(); host != "" {
		t.Fatalf("PreviewHost = %q on a loopback-only backend with no tailnet", host)
	}
	if len(app.previewSources(app.transportServer.Load())) != 2 {
		t.Fatal("the source order is the whole address policy; both must be present")
	}
}

// Shutdown closes the gateway, and nothing builds another after it. Serial:
// newFullyWiredTestApp sets the environment.
func TestShutdownClosesThePreviewGatewayForGood(t *testing.T) {
	app, _ := newFullyWiredTestApp(t)
	app.SetTransportServer(startTestTransportServer(t))
	app.startDevServerPreviews()
	if app.previewGateway() == nil {
		t.Fatal("no gateway was built with a transport server wired")
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if app.previewGatewayBuilt() || app.previewGateway() != nil {
		t.Fatal("a preview gateway outlived Shutdown")
	}
}
