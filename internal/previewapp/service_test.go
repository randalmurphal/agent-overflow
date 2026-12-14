package previewapp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/devscan"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/transport"
)

// Nothing here scans the machine. A real scan reads this host's socket
// tables and then dials every candidate port on loopback, which on a
// developer's box means their own work; currentScanner refuses to build one
// inside a test binary, and these fixtures install their own.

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

// testService is a Service over fixture dependencies: a temporary settings
// service, a transport server a test wires with serve, a Wanted answer it
// sets, and a record of every published list.
type testService struct {
	*Service
	settings *settings.Service
	server   atomic.Pointer[transport.Server]
	wanted   atomic.Bool
	owners   []devscan.Owner
	// life is the owner's context; a test replaces it before Start.
	life context.Context

	mu        sync.Mutex
	published []devscan.DevServerList
}

func newTestService(t *testing.T, scanner Scanner) *testService {
	t.Helper()
	f := &testService{settings: settings.NewService(t.TempDir()), life: context.Background()}
	var opts []Option
	if scanner != nil {
		opts = append(opts, WithScanner(scanner))
	}
	f.Service = New(Deps{
		Context:  func() context.Context { return f.life },
		Settings: func() *settings.Service { return f.settings },
		Server:   f.server.Load,
		Sources: func(*transport.Server) []transport.PreviewListenerSource {
			return []transport.PreviewListenerSource{nowhereSource{}}
		},
		Owners: func() []devscan.Owner { return f.owners },
		Wanted: f.wanted.Load,
		Publish: func(list devscan.DevServerList) {
			f.mu.Lock()
			f.published = append(f.published, list)
			f.mu.Unlock()
		},
	}, opts...)
	return f
}

// serve wires a running transport server, which is what lets a gateway be
// built.
func (f *testService) serve(t *testing.T) {
	t.Helper()
	srv, err := transport.New(transport.Config{
		Dispatcher: transport.NewDispatcher(),
		EventBus:   transport.NewEventBus(8),
		Token:      "test-preview-token",
	})
	if err != nil {
		t.Fatalf("transport.New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("transport.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	f.server.Store(srv)
}

// publishes returns every list published so far.
func (f *testService) publishes() []devscan.DevServerList {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.published)
}

// nowhereSource is a backend bound to loopback with no tailnet: it has no
// address to serve a preview on, so every port in the set lands as a note.
type nowhereSource struct{}

func (nowhereSource) PreviewHost() string { return "" }

func (nowhereSource) ListenPreview(int) (net.Listener, error) {
	return nil, errors.New("no address to serve previews on")
}

// The refusal is the DEFAULT, not something a fixture opts into: a test
// that forgets to install a scanner must fail loudly rather than probe
// the developer's own ports.
func TestScannerRefusesToScanInsideATestBinary(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, nil)

	if _, err := svc.List(context.Background()); err == nil {
		t.Fatal("List scanned this machine from a test binary")
	}
}

// An isolated boot is the production binary, so testing.Testing() does
// not protect it: its scope decides. The scope is always this backend's
// own tree, which holds its providers and terminals, plus any valid pids
// it was given.
func TestScopeScanBuildsAScopedScanner(t *testing.T) {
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
			svc := newTestService(t, nil)
			if got := svc.ScanScope(); got != nil {
				t.Fatalf("scan scope = %v before ScopeScan, want nil", got)
			}
			svc.ScopeScan(tc.scope)
			if got := svc.ScanScope(); !slices.Equal(got, tc.wantRoots) {
				t.Fatalf("scan scope = %v, want %v", got, tc.wantRoots)
			}
		})
	}
}

// The scanner an isolated boot builds is confined to its scope. A page this
// process serves on loopback is listed under the scope ScopeScan builds
// (this process), and an empty scope sees nothing at all. Nothing outside
// this process is dialled unless scoping is broken. Serial, because a scan
// scoped to this process probes every listener the package's parallel tests
// hold, and the probe budget per scan is bounded.
func TestTheIsolatedScannerSeesOnlyItsScope(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><title>page</title>"))
	}))
	t.Cleanup(page.Close)
	port := page.Listener.Addr().(*net.TCPAddr).Port

	scan := func(scope []int) []devscan.DevServer {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		servers, err := newScanner(scope, false).Scan(ctx, nil, nil)
		if errors.Is(err, devscan.ErrUnsupported) {
			t.Skipf("dev-server discovery is unsupported here: %v", err)
		}
		if err != nil {
			t.Fatalf("scan scoped to %v: %v", scope, err)
		}
		return servers
	}

	svc := newTestService(t, nil)
	svc.ScopeScan(nil)
	scoped := scan(svc.ScanScope())
	if !slices.ContainsFunc(scoped, func(row devscan.DevServer) bool { return row.Port == port }) {
		t.Fatalf("a scan scoped to this process did not list its page on port %d: %+v", port, scoped)
	}
	if empty := scan([]int{}); len(empty) != 0 {
		t.Fatalf("a scan with an empty scope listed %+v, want nothing", empty)
	}
}

// A test binary refuses whatever it configured, and only an ordinary
// process that is not isolated scans the whole machine. Nothing here
// calls Scan on a real scanner.
func TestNewScannerRefusesInEveryTestBinary(t *testing.T) {
	t.Parallel()
	for _, scope := range [][]int{nil, {os.Getpid()}, {4242, os.Getpid()}} {
		scanner := newScanner(scope, true)
		if _, ok := scanner.(refusingScanner); !ok {
			t.Errorf("scope %v in a test binary built %#v, want the refusal", scope, scanner)
		}
	}
	if _, ok := newScanner(nil, false).(*devscan.Scanner); !ok {
		t.Error("an ordinary process did not get the real scanner")
	}
}

func TestListScansOnDemand(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}}
	svc := newTestService(t, scanner)

	list, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if scanner.calls != 1 {
		t.Fatalf("scans = %d, want 1: the loop is idle here, so List must scan itself", scanner.calls)
	}
	if len(list.Servers) != 1 || list.Servers[0].Port != 5173 {
		t.Fatalf("servers = %+v", list.Servers)
	}
	// Loopback bind, no tailnet: there is no address to share a preview
	// on, and the empty string is what the client renders its own
	// sentence for.
	if list.PreviewHost != "" {
		t.Fatalf("PreviewHost = %q, want empty on a loopback-only backend", list.PreviewHost)
	}
}

// The machine saying it cannot be looked at is an ANSWER, and it must
// reach the caller. An empty list would read as "nothing is listening",
// which is a different sentence.
func TestListSurfacesAHaltedScan(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{err: devscan.ErrUnsupported}
	svc := newTestService(t, scanner)

	if _, err := svc.List(context.Background()); !errors.Is(err, devscan.ErrUnsupported) {
		t.Fatalf("error = %v, want the platform refusal verbatim", err)
	}
	// And it is remembered rather than re-asked.
	if _, err := svc.List(context.Background()); !errors.Is(err, devscan.ErrUnsupported) {
		t.Fatalf("second call: error = %v", err)
	}
	if scanner.calls != 1 {
		t.Fatalf("scans = %d, want 1: a machine that already said no is not asked again", scanner.calls)
	}
}

func TestAllowAndDisallowPortMoveTheStoredSet(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	scanner := &fakeScanner{}
	svc := newTestService(t, scanner)
	ctx := context.Background()

	ports, err := svc.AllowPort(ctx, 5173)
	if err != nil {
		t.Fatalf("AllowPort: %v", err)
	}
	if !slices.Equal(ports, []int{5173}) {
		t.Fatalf("ports = %v, want [5173]", ports)
	}
	if _, err := svc.AllowPort(ctx, 3000); err != nil {
		t.Fatalf("AllowPort: %v", err)
	}
	// Allowing a port twice is the same request, not a duplicate row.
	ports, err = svc.AllowPort(ctx, 5173)
	if err != nil {
		t.Fatalf("AllowPort repeat: %v", err)
	}
	if !slices.Equal(ports, []int{3000, 5173}) {
		t.Fatalf("ports = %v, want the sorted set [3000 5173]", ports)
	}

	// The scan sees the new set, so the list refreshes in the same act
	// rather than on a tick that may never come.
	if !slices.Equal(scanner.allowed, []int{3000, 5173}) {
		t.Fatalf("the scan was handed allowed = %v", scanner.allowed)
	}

	ports, err = svc.DisallowPort(ctx, 3000)
	if err != nil {
		t.Fatalf("DisallowPort: %v", err)
	}
	if !slices.Equal(ports, []int{5173}) {
		t.Fatalf("ports = %v, want [5173]", ports)
	}

	// Emptying the set answers with a list, not null: a client should not
	// have to coalesce one absent value per read.
	ports, err = svc.DisallowPort(ctx, 5173)
	if err != nil {
		t.Fatalf("DisallowPort: %v", err)
	}
	if ports == nil || len(ports) != 0 {
		t.Fatalf("ports = %v, want an empty list", ports)
	}
	if stored := svc.network().PreviewPorts; len(stored) != 0 {
		t.Fatalf("stored previewPorts = %v, want none", stored)
	}
}

// An impossible port is refused by the one settings write path, and the
// refusal names the value rather than losing it silently.
func TestAllowPortRefusesAnImpossiblePort(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, &fakeScanner{})

	if _, err := svc.AllowPort(context.Background(), 70000); err == nil {
		t.Fatal("a port outside the range was accepted")
	}
	if stored := svc.network().PreviewPorts; len(stored) != 0 {
		t.Fatalf("a refused write still persisted %v", stored)
	}
}

// Nothing below binds a preview listener. A gateway on a loopback-only
// backend with no tailnet has no address to serve on, so every port in
// the set lands as a note, which is exactly the state these assert.

// A backend nobody wired a transport server into serves no previews, and
// says so rather than handing back a link to nowhere.
func TestMintURLRefusesWithNoTransportServer(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, &fakeScanner{})

	if svc.Gateway() != nil {
		t.Fatal("a gateway was built with no transport server behind it")
	}
	if _, err := svc.MintURL(context.Background(), transport.PreviewDirect, "thread-a", 5173, "/"); err == nil {
		t.Fatal("a preview URL was minted on a backend serving no previews")
	}
	// The thread is what routes the call, so a call without one is a bug
	// in the caller and is named as such.
	if _, err := svc.MintURL(context.Background(), transport.PreviewDirect, "", 5173, "/"); err == nil {
		t.Fatal("a preview URL was minted for no thread")
	}
}

// One gateway per App: the listeners and the grants are its state, so a
// second one would serve a set nobody reconciles and hand out cookies
// nobody honours.
func TestThePreviewGatewayIsBuiltOnceAndClosedOnce(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, &fakeScanner{})
	svc.serve(t)

	first := svc.Gateway()
	if first == nil {
		t.Fatal("no gateway was built with a transport server wired")
	}
	if second := svc.Gateway(); second != first {
		t.Fatal("a second gateway was built")
	}
	if !svc.Built() {
		t.Fatal("Built said no after one was built")
	}

	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if svc.Built() {
		t.Fatal("the gateway survived its close")
	}
}

// The list may only call a port shareable when a listener is actually
// serving it. Here nothing can be: no tailnet, loopback bind, so the row
// comes back refused with the gateway's own sentence on it.
func TestAllowedPortsWithNowhereToServeThemComeBackRefused(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}}
	svc := newTestService(t, scanner)
	svc.serve(t)
	t.Cleanup(func() { _ = svc.Close() })

	list, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list.Servers) != 1 {
		t.Fatalf("servers = %+v", list.Servers)
	}
	row := list.Servers[0]
	if row.Allowed {
		t.Fatal("a port with no listener behind it was published as shareable")
	}
	if row.Note == "" {
		t.Fatal("a refused row carries no sentence saying why")
	}
	// And the mint agrees with the list: one refusal, not two answers.
	if _, err := svc.MintURL(context.Background(), transport.PreviewDirect, "thread-a", 5173, "/"); err == nil {
		t.Fatal("a URL was minted for a port the list refused")
	}
}

// PreviewHost is the sources' answer, not a second derivation of it. With
// no transport server, or with sources that cannot serve, the host is empty
// and the client renders its own sentence.
func TestPreviewHostIsEmptyWhenNoSourceCanServe(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, &fakeScanner{})
	if host := svc.PreviewHost(); host != "" {
		t.Fatalf("PreviewHost = %q with no transport server", host)
	}

	svc.serve(t)
	if host := svc.PreviewHost(); host != "" {
		t.Fatalf("PreviewHost = %q with no source able to serve", host)
	}
}

// A port this process is itself listening on is never proxied. Several
// of this backend's own loopback listeners answer a GET like a page, so
// the scan offers them as candidates; the list must refuse them by name
// rather than bind a preview listener that points at this app.
func TestAPortThisBackendHoldsIsNeverShared(t *testing.T) {
	t.Parallel()
	self := os.Getpid()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 4173, PID: self, Allowed: true, Source: devscan.SourceAllowed, Listening: true},
	}}
	svc := newTestService(t, scanner)
	svc.serve(t)
	t.Cleanup(func() { _ = svc.Close() })

	list, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list.Servers) != 1 {
		t.Fatalf("servers = %+v", list.Servers)
	}
	row := list.Servers[0]
	if row.Allowed {
		t.Fatal("this backend's own port was published as shareable")
	}
	if row.Note != selfPortSentence(4173) {
		t.Fatalf("note = %q, want the self-port sentence", row.Note)
	}
	// The mint agrees with the list, and says which port and why rather
	// than the generic sentence for a port nobody shared.
	_, err = svc.MintURL(context.Background(), transport.PreviewDirect, "thread-a", 4173, "/")
	if err == nil {
		t.Fatal("a URL was minted for a port this backend holds itself")
	}
	if err.Error() != selfPortSentence(4173) {
		t.Fatalf("mint error = %q, want the self-port sentence", err)
	}
}

// Naming one by hand is refused before the set is written, so the
// setting never holds a choice that can only come back refused.
func TestNamingAPortThisBackendHoldsIsRefused(t *testing.T) {
	t.Parallel()
	self := os.Getpid()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 4173, PID: self, Source: devscan.SourceSeen, Listening: true, Scheme: "http"},
	}}
	svc := newTestService(t, scanner)

	_, err := svc.AllowPort(context.Background(), 4173)
	if err == nil {
		t.Fatal("this backend's own port was accepted into the preview set")
	}
	if err.Error() != selfPortSentence(4173) {
		t.Fatalf("error = %q, want the self-port sentence", err)
	}
	if stored := svc.network().PreviewPorts; len(stored) != 0 {
		t.Fatalf("a refused write still persisted %v", stored)
	}
}

// Only this process's own ports. Another process holding a port is the
// ordinary case the whole feature exists for.
func TestOnlyThisProcessesOwnPortsAreRefused(t *testing.T) {
	t.Parallel()
	self := os.Getpid()
	rows := refuseOwnPorts([]devscan.DevServer{
		{Port: 5173, PID: self + 1, Allowed: true},
		{Port: 4173, PID: self, Allowed: true},
	}, self)

	if !rows[0].Allowed || rows[0].Note != "" {
		t.Fatalf("another process's port was refused: %+v", rows[0])
	}
	if rows[1].Allowed || rows[1].Note == "" {
		t.Fatalf("this process's port survived: %+v", rows[1])
	}
}

// A listener exists because a scan put its port in the served set, and a
// scan is the only thing that ever takes one back out. So every path
// that stops scanning has to hand the set back, or the last pass's
// listeners stay bound with nobody reading the list they were reconciled
// against.
//
// Both stop paths are asserted through scanTick, which is why
// the tick is a method: the loop's own body has no test.
func TestStoppingTheScanReleasesThePreviewListeners(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}}
	svc := newTestService(t, scanner)
	svc.serve(t)
	t.Cleanup(func() { _ = svc.Close() })

	if _, err := svc.List(context.Background()); err != nil {
		t.Fatalf("List: %v", err)
	}
	gateway := svc.Gateway()
	if gateway == nil {
		t.Fatal("no gateway was built with a transport server wired")
	}
	// This backend can bind nothing (loopback, no tailnet), so the port's
	// presence in the served set shows up as its note rather than as a
	// listener. Either way it is state the reconcile put there and only a
	// reconcile can remove.
	if len(gateway.Notes())+len(gateway.Ports()) == 0 {
		t.Fatal("a scan with an allowed port left the gateway holding nothing")
	}

	// Stop path one: nobody off this machine can read the list. The loop
	// keeps ticking, so the gateway must survive; only its ports go.
	if !svc.scanTick(context.Background()) {
		t.Fatal("the tick stopped the loop when the list simply had no readers")
	}
	if len(gateway.Ports()) != 0 || len(gateway.Notes()) != 0 {
		t.Fatalf("ports = %v, notes = %v after the last reader went", gateway.Ports(), gateway.Notes())
	}
	if !svc.Built() {
		t.Fatal("the gateway was closed by an idle tick; only shutdown may do that")
	}

	// Stop path two: the machine says it cannot be looked at. The halt is
	// permanent, so nothing will ever reconcile the set again, and it is
	// reached by the on-demand List as well as by the loop, which is why the
	// release sits where the halt is recorded. The rows are restated
	// because the reconcile edits the ones it was handed.
	scanner.servers = []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}
	if _, err := svc.List(context.Background()); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(gateway.Notes())+len(gateway.Ports()) == 0 {
		t.Fatal("the second scan left the gateway holding nothing to release")
	}
	scanner.err = devscan.ErrUnsupported
	if _, err := svc.List(context.Background()); !errors.Is(err, devscan.ErrUnsupported) {
		t.Fatalf("List error = %v, want the platform refusal", err)
	}
	if len(gateway.Ports()) != 0 || len(gateway.Notes()) != 0 {
		t.Fatalf("ports = %v, notes = %v after discovery halted", gateway.Ports(), gateway.Notes())
	}
}

// Releasing must not BUILD a gateway. A backend that never served a
// preview has no listeners to hand back, and constructing one to give it
// an empty set would bind the transport server into a path it never took.
func TestReleasingListenersNeverBuildsAGateway(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, &fakeScanner{})
	svc.serve(t)

	svc.releaseListeners()
	if svc.Built() {
		t.Fatal("releasing listeners built a gateway that had never existed")
	}
}

func TestScanSuppressesUnchangedPublishes(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}}
	svc := newTestService(t, scanner)

	if _, err := svc.Scan(context.Background()); err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if _, err := svc.Scan(context.Background()); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if emits := len(svc.publishes()); emits != 1 {
		t.Fatalf("publishes after identical scan = %d, want 1", emits)
	}

	scanner.servers = []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
		{Port: 3000, ThreadID: "thread-b", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}
	if _, err := svc.Scan(context.Background()); err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if emits := len(svc.publishes()); emits != 2 {
		t.Fatalf("publishes after changed scan = %d, want 2", emits)
	}
}

func TestTransientScanErrorDoesNotHaltDiscoveryAndRecovers(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}}
	svc := newTestService(t, scanner)
	svc.wanted.Store(true)
	svc.serve(t)
	t.Cleanup(func() { _ = svc.Close() })

	// First tick succeeds and populates the preview gateway.
	if !svc.scanTick(context.Background()) {
		t.Fatal("initial tick halted unexpectedly")
	}
	if scanner.calls != 1 {
		t.Fatalf("calls = %d, want 1", scanner.calls)
	}
	gateway := svc.Gateway()
	if len(gateway.Notes())+len(gateway.Ports()) == 0 {
		t.Fatal("initial scan did not populate preview gateway")
	}

	// Transient timeout error must NOT permanently halt discovery or release listeners.
	scanner.err = context.DeadlineExceeded
	if !svc.scanTick(context.Background()) {
		t.Fatal("transient timeout permanently halted the scan loop")
	}
	if svc.haltedErr() != nil {
		t.Fatalf("haltedErr = %v, want nil on transient error", svc.haltedErr())
	}
	if len(gateway.Notes())+len(gateway.Ports()) == 0 {
		t.Fatal("transient error tore down live preview listeners")
	}
	if scanner.calls != 2 {
		t.Fatalf("calls = %d, want 2", scanner.calls)
	}

	// Next tick is skipped due to 1-tick backoff after the first transient error.
	if !svc.scanTick(context.Background()) {
		t.Fatal("backoff tick halted the loop")
	}
	if scanner.calls != 2 {
		t.Fatalf("calls = %d during backoff tick, want 2", scanner.calls)
	}

	// Transient condition clears: the following tick retries and succeeds.
	scanner.err = nil
	scanner.servers = []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}
	if !svc.scanTick(context.Background()) {
		t.Fatal("recovery tick halted the loop")
	}
	if scanner.calls != 3 {
		t.Fatalf("calls = %d after recovery tick, want 3", scanner.calls)
	}

	// Backoff is reset after recovery, so the very next tick scans immediately.
	if !svc.scanTick(context.Background()) {
		t.Fatal("post-recovery tick halted the loop")
	}
	if scanner.calls != 4 {
		t.Fatalf("calls = %d after post-recovery tick, want 4", scanner.calls)
	}

	// Permanent ErrUnsupported still halts the loop and releases listeners.
	scanner.err = devscan.ErrUnsupported
	if svc.scanTick(context.Background()) {
		t.Fatal("ErrUnsupported did not stop the scan loop")
	}
	if !errors.Is(svc.haltedErr(), devscan.ErrUnsupported) {
		t.Fatalf("haltedErr = %v, want ErrUnsupported", svc.haltedErr())
	}
	if len(gateway.Ports()) != 0 || len(gateway.Notes()) != 0 {
		t.Fatalf("ports = %v, notes = %v after ErrUnsupported", gateway.Ports(), gateway.Notes())
	}
}

func TestListRetriesAfterTransientError(t *testing.T) {
	t.Parallel()
	scanner := &fakeScanner{err: context.DeadlineExceeded}
	svc := newTestService(t, scanner)

	if _, err := svc.List(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first List error = %v, want DeadlineExceeded", err)
	}
	if svc.haltedErr() != nil {
		t.Fatalf("haltedErr = %v, want nil after transient error", svc.haltedErr())
	}

	scanner.err = nil
	scanner.servers = []devscan.DevServer{
		{Port: 3000, ThreadID: "thread-b", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}
	list, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("second List: %v", err)
	}
	if scanner.calls != 2 || len(list.Servers) != 1 || list.Servers[0].Port != 3000 {
		t.Fatalf("calls = %d, servers = %+v", scanner.calls, list.Servers)
	}
}

func TestDisallowPortRetiresRemovedPortOnTransientScanFailure(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, Allowed: true, Source: devscan.SourceAllowed, Listening: true, Scheme: "http"},
		{Port: 3000, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true, Scheme: "http"},
	}}
	svc := newTestService(t, scanner)
	svc.serve(t)
	source := &listeningPreviewSource{}
	gateway := transport.NewPreviewGateway(transport.PreviewGatewayConfig{
		Sources:     []transport.PreviewListenerSource{source},
		SessionLive: func(string) bool { return true },
	})
	t.Cleanup(gateway.Close)
	svc.mu.Lock()
	svc.gateway = gateway
	svc.mu.Unlock()

	ctx := context.Background()
	if _, err := svc.AllowPort(ctx, 5173); err != nil {
		t.Fatalf("AllowPort: %v", err)
	}
	if !slices.Contains(gateway.Ports(), 5173) || !slices.Contains(gateway.Ports(), 3000) {
		t.Fatalf("gateway ports before disallow = %v, want 5173 and 3000", gateway.Ports())
	}
	if _, err := svc.MintURL(ctx, transport.PreviewDirect, "thread-a", 5173, "/"); err != nil {
		t.Fatalf("MintURL(5173) before disallow: %v", err)
	}

	// Follow-up scan after DisallowPort times out transiently.
	scanner.err = context.DeadlineExceeded
	ports, err := svc.DisallowPort(ctx, 5173)
	if err != nil {
		t.Fatalf("DisallowPort: %v", err)
	}
	if len(ports) != 0 {
		t.Fatalf("remaining allowed ports = %v, want empty", ports)
	}
	// The explicitly disallowed port must stop serving and stop minting immediately.
	if slices.Contains(gateway.Ports(), 5173) {
		t.Fatalf("gateway still serves disallowed port 5173: %v", gateway.Ports())
	}
	if _, err := svc.MintURL(ctx, transport.PreviewDirect, "thread-a", 5173, "/"); err == nil {
		t.Fatal("MintURL(5173) succeeded after DisallowPort with transient scan failure")
	}
	// Unrelated attributed preview must stay live.
	if !slices.Contains(gateway.Ports(), 3000) {
		t.Fatalf("unrelated preview port 3000 was dropped: %v", gateway.Ports())
	}
	if _, err := svc.MintURL(ctx, transport.PreviewDirect, "thread-a", 3000, "/"); err != nil {
		t.Fatalf("MintURL(3000) after disallowing 5173: %v", err)
	}
	svc.mu.Lock()
	cached := append([]devscan.DevServer(nil), svc.last...)
	svc.mu.Unlock()
	var saw5173, saw3000 bool
	for _, row := range cached {
		switch row.Port {
		case 5173:
			saw5173 = true
			if row.Allowed {
				t.Fatalf("cached list marks retired port 5173 allowed: %+v", cached)
			}
		case 3000:
			saw3000 = true
			if !row.Allowed {
				t.Fatalf("cached list dropped Allowed on live port 3000: %+v", cached)
			}
		}
	}
	if !saw5173 || !saw3000 {
		t.Fatalf("cached list missing expected ports: %+v", cached)
	}
}

func TestDisallowPortOnTransientFailureDoesNotReopenIdleReleasedListeners(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, Allowed: true, Source: devscan.SourceAllowed, Listening: true, Scheme: "http"},
		{Port: 3000, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true, Scheme: "http"},
	}}
	svc := newTestService(t, scanner)
	svc.serve(t)
	source := &listeningPreviewSource{}
	gateway := transport.NewPreviewGateway(transport.PreviewGatewayConfig{
		Sources:     []transport.PreviewListenerSource{source},
		SessionLive: func(string) bool { return true },
	})
	t.Cleanup(gateway.Close)
	svc.mu.Lock()
	svc.gateway = gateway
	svc.mu.Unlock()

	ctx := context.Background()
	if _, err := svc.AllowPort(ctx, 5173); err != nil {
		t.Fatalf("AllowPort: %v", err)
	}
	if !slices.Contains(gateway.Ports(), 5173) || !slices.Contains(gateway.Ports(), 3000) {
		t.Fatalf("gateway ports before idle release = %v, want 5173 and 3000", gateway.Ports())
	}

	// Idle tick releases both ports while preview.last still caches them.
	if !svc.scanTick(ctx) {
		t.Fatal("idle tick stopped scan loop")
	}
	if got := gateway.Ports(); len(got) != 0 {
		t.Fatalf("gateway ports after idle release = %v, want empty", got)
	}

	// Disallowing 5173 while scan fails transiently must NOT re-bind idle-released port 3000.
	scanner.err = context.DeadlineExceeded
	if _, err := svc.DisallowPort(ctx, 5173); err != nil {
		t.Fatalf("DisallowPort: %v", err)
	}
	if got := gateway.Ports(); len(got) != 0 {
		t.Fatalf("gateway ports after disallow on failed scan = %v, want empty (idle-released port 3000 must stay closed)", got)
	}
	svc.mu.Lock()
	cached := append([]devscan.DevServer(nil), svc.last...)
	svc.mu.Unlock()
	var saw5173, saw3000 bool
	for _, row := range cached {
		switch row.Port {
		case 5173:
			saw5173 = true
			if row.Allowed {
				t.Fatalf("cached list still marks disallowed port 5173 allowed: %+v", cached)
			}
		case 3000:
			saw3000 = true
			if row.Allowed {
				t.Fatalf("cached list advertises idle-released closed port 3000 as allowed: %+v", cached)
			}
		}
	}
	if !saw5173 || !saw3000 {
		t.Fatalf("cached list missing expected ports: %+v", cached)
	}
}

func TestConcurrentAllowPortWinsOverStaleDisallowFailureReconcile(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, Allowed: true, Source: devscan.SourceAllowed, Listening: true, Scheme: "http"},
	}}
	svc := newTestService(t, scanner)
	svc.serve(t)
	source := &listeningPreviewSource{}
	gateway := transport.NewPreviewGateway(transport.PreviewGatewayConfig{
		Sources:     []transport.PreviewListenerSource{source},
		SessionLive: func(string) bool { return true },
	})
	t.Cleanup(gateway.Close)
	svc.mu.Lock()
	svc.gateway = gateway
	svc.mu.Unlock()

	ctx := context.Background()
	if _, err := svc.AllowPort(ctx, 5173); err != nil {
		t.Fatalf("initial AllowPort: %v", err)
	}

	// Gate DisallowPort right after its failed scan and before
	// reconcileRemovedPorts acquires scan.Lock().
	reachedReconcile := make(chan struct{})
	releaseReconcile := make(chan struct{})
	svc.beforeReconcileRemoved = func() {
		close(reachedReconcile)
		<-releaseReconcile
	}
	scanner.err = context.DeadlineExceeded

	disallowErr := make(chan error, 1)
	go func() {
		_, err := svc.DisallowPort(ctx, 5173)
		disallowErr <- err
	}()

	<-reachedReconcile

	// Concurrent AllowPort re-enables 5173 and its scan succeeds before
	// the stale disallow's reconcile runs.
	scanner.err = nil
	scanner.servers = []devscan.DevServer{
		{Port: 5173, Allowed: true, Source: devscan.SourceAllowed, Listening: true, Scheme: "http"},
	}
	if _, err := svc.AllowPort(ctx, 5173); err != nil {
		t.Fatalf("concurrent AllowPort: %v", err)
	}
	if !slices.Contains(gateway.Ports(), 5173) {
		t.Fatalf("gateway ports after concurrent allow = %v, want 5173", gateway.Ports())
	}

	close(releaseReconcile)
	if err := <-disallowErr; err != nil {
		t.Fatalf("DisallowPort: %v", err)
	}

	// The stale disallow reconcile must see 5173 is allowed again and keep it live.
	if !slices.Contains(gateway.Ports(), 5173) {
		t.Fatalf("stale disallow retired concurrently re-allowed port 5173: %v", gateway.Ports())
	}
	if _, err := svc.MintURL(ctx, transport.PreviewDirect, "thread-a", 5173, "/"); err != nil {
		t.Fatalf("MintURL(5173) failed after concurrent re-allow: %v", err)
	}
}

func TestDisallowPortOnTransientFailureAfterResetNetworkClearsAllowed(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	scanner := &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, Allowed: true, Source: devscan.SourceAllowed, Listening: true, Scheme: "http"},
		{Port: 3000, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true, Scheme: "http"},
	}}
	svc := newTestService(t, scanner)
	svc.serve(t)

	source := &listeningPreviewSource{}
	gateway := transport.NewPreviewGateway(transport.PreviewGatewayConfig{
		Sources:     []transport.PreviewListenerSource{source},
		SessionLive: func(string) bool { return true },
	})
	t.Cleanup(gateway.Close)
	svc.mu.Lock()
	svc.gateway = gateway
	svc.mu.Unlock()

	ctx := context.Background()
	if _, err := svc.AllowPort(ctx, 5173); err != nil {
		t.Fatalf("AllowPort: %v", err)
	}
	// AllowPort publishes (its self-port check and its write each scan).
	before := len(svc.publishes())
	if before == 0 {
		t.Fatal("expected an initial dev-server list publish")
	}

	// Simulate a concurrent network policy reset clearing the gateway to nil
	// in the gap between the failed scan and reconcileRemovedPorts.
	svc.beforeReconcileRemoved = func() {
		svc.ResetNetwork()
	}
	scanner.err = context.DeadlineExceeded
	if _, err := svc.DisallowPort(ctx, 5173); err != nil {
		t.Fatalf("DisallowPort: %v", err)
	}
	if svc.Built() {
		t.Fatal("reconcileRemovedPorts built a new gateway after ResetNetwork")
	}

	published := svc.publishes()
	if len(published) != before+1 {
		t.Fatalf("publishes = %d, want the fallback list after %d", len(published), before)
	}
	emitted := published[len(published)-1]
	var saw5173, saw3000 bool
	for _, row := range emitted.Servers {
		switch row.Port {
		case 5173:
			saw5173 = true
			if row.Allowed {
				t.Fatalf("emitted list marks disallowed port 5173 allowed: %+v", emitted.Servers)
			}
		case 3000:
			saw3000 = true
			if row.Allowed {
				t.Fatalf("emitted list advertises port 3000 allowed after ResetNetwork cleared gateway: %+v", emitted.Servers)
			}
		}
	}
	if !saw5173 || !saw3000 {
		t.Fatalf("emitted list missing expected ports: %+v", emitted.Servers)
	}
}
