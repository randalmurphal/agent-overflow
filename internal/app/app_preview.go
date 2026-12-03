package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/devscan"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/filepreview"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/transport"
)

// The dev-server list: which loopback ports on this machine are serving
// pages, which thread each belongs to, and which of them a preview URL
// can be minted for (docs/specs/remote-access.md §7, the port gateway).
//
// The scan itself lives in internal/devscan, which reads and nothing
// else. This file is the two things the App owns around it: WHO the
// owners are — the live provider sessions and thread terminals a
// listener can descend from — and WHEN a scan is worth doing at all.
//
// The "when" is the whole reason there is a gate here rather than a
// plain ticker. Discovery exists to serve a person looking at this
// machine's dev servers from ANOTHER device; on a desktop-only install
// nobody ever reads the list, and a poll that scanned regardless would
// walk /proc and dial loopback ports every three seconds forever for an
// answer nothing consumes. So the loop scans only while a session that
// is both off this machine and granted `preview:open` is attached, and
// GetDevServers scans on demand for everyone else.

const (
	// devServerScanInterval is the published cadence. Fast enough that a
	// dev server an agent just started shows up while the person is still
	// reading the message that mentioned it; slow enough that the probe's
	// 15s verdict memo absorbs nearly every tick without a dial.
	devServerScanInterval = 3 * time.Second

	// devServerScanTimeout bounds one whole scan. The enumerator is file
	// reads and the probe has its own per-candidate bound, so this is the
	// backstop for a machine with a great many candidates at once, and it
	// stays under the cadence so passes cannot pile up.
	devServerScanTimeout = 2 * time.Second
)

// previewState is everything the scan loop and the RPCs share. Its zero
// value is an App with no loop running and no scanner, which is what
// every fixture that never calls Start gets.
type previewState struct {
	// scan serializes scans. The loop and an on-demand GetDevServers can
	// both want one; the scanner is safe for concurrent use, but two
	// overlapping passes would each see half of the other's grace
	// bookkeeping, and one at a time costs nothing at this cadence.
	scan sync.Mutex

	mu sync.Mutex
	// scanner is nil until the loop or the first RPC builds one. One per
	// App, because the probe memo and the grace deadlines are its state.
	// A fixture may install its own; see previewScanner.
	scanner devServerScanner
	// scanWanted overrides devServerScanWanted in tests that exercise
	// devServerScanTick without standing up a remote-scoped transport session.
	scanWanted func() bool
	// beforeReconcileRemoved is a test-only synchronization gate invoked right
	// before reconcileRemovedPreviewPorts acquires scan.Lock().
	beforeReconcileRemoved func()
	// scanScope is an isolated boot's scan roots, set only by
	// ConfigureIsolation (IsolationConfig.ScanScopePIDs). Nil outside an
	// isolated boot.
	scanScope []int
	// halted is set only when discovery is permanently unsupported on this
	// platform (devscan.ErrUnsupported). Transient scan failures (such as
	// lsof/ps timeouts under load) back off and retry on subsequent ticks
	// instead of halting discovery for the process lifetime.
	halted error
	// consecutiveFailures and backoffTicks pace retries after transient scan
	// failures in the periodic scan loop without adding another timer.
	consecutiveFailures int
	backoffTicks        int
	// last is the newest published list, so a caller that arrives between
	// ticks is answered without a scan of its own.
	last      []devscan.DevServer
	lastHost  string
	published bool
	// gateway holds this machine's preview listeners. Built on first use
	// from the running transport server, and nil in every fixture that
	// never called Start, which is what makes discovery work on its own
	// with nothing served behind it.
	gateway *transport.PreviewGateway
	files   *filepreview.Manager
}

// startDevServerPreviews starts the discovery loop. Called from Start;
// exits when the life context is cancelled.
func (a *App) startDevServerPreviews() {
	ctx := a.lifeCtx()
	a.bgLoops.Go(func() {
		ticker := time.NewTicker(devServerScanInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				a.releasePreviewListeners()
				return
			case <-ticker.C:
				if !a.devServerScanTick(ctx) {
					return
				}
			}
		}
	})
}

// devServerScanTick runs one pass and reports whether the loop goes on.
// Idle discovery retains independently opened previews; permanent unsupported
// errors halt the loop and retire listeners, while transient errors back off
// and retry on later ticks. Keeping this outside the goroutine makes every
// path testable.
func (a *App) devServerScanTick(ctx context.Context) bool {
	if !a.devServerScanWanted() {
		// The app's connection may disappear after handing a preview to a
		// browser. Stop scanning, but let that browser retain its own grant.
		a.preview.mu.Lock()
		gateway := a.preview.gateway
		a.preview.consecutiveFailures = 0
		a.preview.backoffTicks = 0
		a.preview.mu.Unlock()
		if gateway != nil {
			gateway.ReleaseIdlePorts()
		}
		return true
	}
	a.preview.mu.Lock()
	skip := a.preview.backoffTicks > 0
	if skip {
		a.preview.backoffTicks--
	}
	a.preview.mu.Unlock()
	if skip {
		return true
	}
	if _, err := a.scanDevServers(ctx); err != nil {
		if errors.Is(err, devscan.ErrUnsupported) {
			log.Printf("devscan: dev-server discovery stopped: %v", err)
			return false
		}
		// Transient failure (e.g. lsof/ps timeout under load): back off
		// exponentially (1, 2, 4, 8 skipped ticks) and keep the loop alive so
		// discovery recovers once the transient error clears.
		a.preview.mu.Lock()
		a.preview.consecutiveFailures++
		skipTicks := 1 << min(a.preview.consecutiveFailures-1, 3)
		a.preview.backoffTicks = skipTicks
		failures := a.preview.consecutiveFailures
		a.preview.mu.Unlock()
		log.Printf("devscan: transient dev-server scan error (attempt %d, retrying in %s): %v",
			failures, time.Duration(skipTicks+1)*devServerScanInterval, err)
		return true
	}
	return true
}

// releasePreviewListeners retires every listener the last pass bound.
//
// A halted enumerator or ending life context invalidates the discovery set.
// This releases its ports while preserving the gateway. Merely losing the
// app's remote readers uses ReleaseIdlePorts instead: an external browser's
// ticket or grant has an independent lifetime. Shutdown is closePreviewGateway,
// which retires the grants too.
//
// Nothing is built here. A gateway that was never constructed has no
// listeners to release, and building one to hand it an empty set would
// bind the transport server into a backend that served no preview.
func (a *App) releasePreviewListeners() {
	if !a.previewGatewayBuilt() {
		return
	}
	a.preview.mu.Lock()
	gateway := a.preview.gateway
	a.preview.mu.Unlock()
	if gateway != nil {
		gateway.SetPorts(nil)
	}
}

// devServerScanWanted reports whether anybody off this machine is in a
// position to use the list. Channel SUBSCRIPTION is deliberately not the
// signal: an SPA subscriber takes every channel by default, so it would
// answer yes for the webview sitting in front of the machine.
func (a *App) devServerScanWanted() bool {
	if a.shuttingDown.Load() {
		return false
	}
	if a.preview.scanWanted != nil {
		return a.preview.scanWanted()
	}
	bus := a.eventBus.Load()
	if bus == nil {
		return false
	}
	return bus.RemoteReceiverCount(eventchan.DevServerList.String()) > 0
}

// scanDevServers runs one pass and publishes it. The returned list is
// also cached, so an RPC arriving between ticks is answered from it.
func (a *App) scanDevServers(ctx context.Context) ([]devscan.DevServer, error) {
	a.preview.scan.Lock()
	defer a.preview.scan.Unlock()

	if err := a.previewHalted(); err != nil {
		return nil, err
	}

	scanCtx, cancel := context.WithTimeout(ctx, devServerScanTimeout)
	defer cancel()

	servers, err := a.previewScanner().Scan(scanCtx, a.devServerOwners(), a.currentSettings().Network.PreviewPorts)
	if err != nil {
		if errors.Is(err, devscan.ErrUnsupported) {
			a.preview.mu.Lock()
			a.preview.halted = err
			a.preview.last = nil
			a.preview.lastHost = ""
			a.preview.published = false
			a.preview.mu.Unlock()
			// Halting is permanent, so no later pass will ever reconcile the
			// served set again. Hand the last pass's listeners back here,
			// where the halt is recorded, rather than in the loop: the
			// on-demand RPC halts through this same path and would otherwise
			// leave a backend that can no longer look at itself still
			// proxying whatever it saw last.
			a.releasePreviewListeners()
		}
		return nil, err
	}

	// Reconcile BEFORE publishing, so the notes the list carries describe
	// the listeners it is describing rather than the previous pass's.
	servers = a.reconcilePreviewListeners(servers)
	list := a.devServerList(servers)

	a.preview.mu.Lock()
	changed := !a.preview.published ||
		a.preview.lastHost != list.PreviewHost ||
		!slices.Equal(a.preview.last, servers)
	if changed {
		a.preview.last = slices.Clone(servers)
		a.preview.lastHost = list.PreviewHost
		a.preview.published = true
	}
	a.preview.consecutiveFailures = 0
	a.preview.backoffTicks = 0
	a.preview.mu.Unlock()

	if changed {
		a.emit(devServerListChannel.With(list))
	}
	return servers, nil
}

// reconcilePreviewListeners moves the gateway's served set to match the
// scan, then folds the gateway's answer back into the rows: a port that
// is in the set but has no listener carries the sentence saying why, and
// stops claiming it is allowed. "Allowed" on a row is a promise that a
// link will work, and a promise nothing can keep is worse than a refusal.
func (a *App) reconcilePreviewListeners(servers []devscan.DevServer) []devscan.DevServer {
	servers = refusePreviewOnOwnPorts(servers, os.Getpid())

	gateway := a.previewGateway()
	if gateway == nil {
		return servers
	}
	gateway.SetPorts(previewTargets(servers))
	return foldPreviewGatewayState(servers, gateway)
}

// foldPreviewGatewayState folds the gateway's currently served ports and notes
// into rows without opening or closing listeners: a row that claims Allowed
// without a live listener stops claiming Allowed so clients never see an Open
// action that MintPreviewURL would reject. A nil gateway is treated as an
// empty served set.
func foldPreviewGatewayState(servers []devscan.DevServer, gateway *transport.PreviewGateway) []devscan.DevServer {
	var notes map[int]string
	var served map[int]struct{}
	if gateway != nil {
		notes = gateway.Notes()
		served = make(map[int]struct{}, len(servers))
		for _, port := range gateway.Ports() {
			served[port] = struct{}{}
		}
	}
	for i := range servers {
		if !servers[i].Allowed {
			continue
		}
		if _, ok := served[servers[i].Port]; ok {
			continue
		}
		servers[i].Allowed = false
		servers[i].Note = notes[servers[i].Port]
	}
	return servers
}

// refusePreviewOnOwnPorts takes this backend's own listeners back out of
// the preview set, whichever way they got into it.
//
// This process holds several loopback ports besides the one the page
// loaded from: the design listener, the browser and design MCP
// endpoints, the CDP relay, the opt-in pprof server, the harness control
// plane, and one preview listener per port already being shared. Several
// of them answer a GET like a page, so the scan offers them as
// candidates and the owner can name one by hand. Proxying to one would
// point a preview listener at this app, on a port whose whole admission
// is a preview cookie rather than a session.
//
// The scan already carries the answer: it reports the PID holding each
// socket, and this process knows its own. So the rule is one comparison
// and it covers every port above at once, with no listener inventory to
// keep in step. The row stays on the list, refused and carrying its
// sentence, for the reason every other unservable row does: a promise
// nothing can keep is worse than a refusal.
func refusePreviewOnOwnPorts(servers []devscan.DevServer, self int) []devscan.DevServer {
	for i := range servers {
		if servers[i].PID != self {
			continue
		}
		servers[i].Allowed = false
		servers[i].Note = previewSelfPortSentence(servers[i].Port)
	}
	return servers
}

// previewSelfPortSentence is the one wording for that refusal, shared by
// the row, the hand-naming refusal and the mint, so a person who meets
// it twice reads the same sentence.
func previewSelfPortSentence(port int) string {
	return fmt.Sprintf("Port %d is served by Agent Overflow itself, so it is not shared as a dev server.", port)
}

// selfHeldPreviewPort reports whether the newest published list saw this
// port held by this process. Read from that list rather than scanned
// for: the fold above stamps every such row, and a mint must not cost a
// walk of the machine's socket tables.
func (a *App) selfHeldPreviewPort(port int) bool {
	self := os.Getpid()
	a.preview.mu.Lock()
	defer a.preview.mu.Unlock()
	for _, row := range a.preview.last {
		if row.Port == port {
			return row.PID == self
		}
	}
	return false
}

// previewTargets is the preview set as the gateway wants it: every
// allowed row, with the scheme discovery found it speaking. The scheme
// travels the whole way rather than being re-derived, because the only
// thing that knows an https dev server is https is the probe that
// reached it.
func previewTargets(servers []devscan.DevServer) []transport.PreviewTarget {
	targets := make([]transport.PreviewTarget, 0, len(servers))
	for _, row := range servers {
		if !row.Allowed {
			continue
		}
		targets = append(targets, transport.PreviewTarget{Port: row.Port, Scheme: row.Scheme, Addr: row.Addr})
	}
	return targets
}

// devServerList wraps the rows with the address a preview URL on this
// machine would name.
func (a *App) devServerList(servers []devscan.DevServer) devscan.DevServerList {
	return devscan.DevServerList{
		Servers:     servers,
		PreviewHost: a.previewHost(),
	}
}

// devServerScanner is what app_preview.go needs of a scan.
// devscan.Scanner is the one production implementation; the interface
// exists so a fixture can install its own, which is what makes the
// refusal below possible.
type devServerScanner interface {
	Scan(ctx context.Context, owners []devscan.Owner, allowed []int) ([]devscan.DevServer, error)
}

// refusingScanner is what a test binary gets when no fixture installed a
// scanner. A real scan reads this machine's socket tables and then DIALS
// every candidate port on loopback — on a developer's box those ports
// belong to their own work, and on macOS the enumerator shells out
// besides. A fixture that wants list behaviour installs a fake with the
// rows it means to assert.
type refusingScanner struct{}

func (refusingScanner) Scan(context.Context, []devscan.Owner, []int) ([]devscan.DevServer, error) {
	return nil, errors.New(
		"tests must not scan this machine's listening ports; assign app.preview.scanner a fake")
}

// isolatedScanScope builds an isolated boot's scan roots from
// IsolationConfig.ScanScopePIDs: the positive pids given, plus this
// backend's own, so the scope is never empty.
func isolatedScanScope(pids []int) []int {
	roots := make([]int, 0, len(pids)+1)
	for _, pid := range pids {
		if pid > 0 {
			roots = append(roots, pid)
		}
	}
	return append(roots, os.Getpid())
}

// previewScanner returns the App's one scanner, building it on first
// use. An install that never looks at a dev server never allocates it.
func (a *App) previewScanner() devServerScanner {
	a.preview.mu.Lock()
	defer a.preview.mu.Unlock()
	if a.preview.scanner == nil {
		a.preview.scanner = newPreviewScanner(a.preview.scanScope, testing.Testing())
	}
	return a.preview.scanner
}

// newPreviewScanner picks this process's scanner from the isolated scan
// scope (nil outside an isolated boot). A test binary always refuses,
// isolated or not: a scoped scan of the test's own process would still
// dial its httptest servers. testing.Testing() is false in every
// production process, so the refusal costs an ordinary run nothing.
func newPreviewScanner(scope []int, testBinary bool) devServerScanner {
	switch {
	case testBinary:
		return refusingScanner{}
	case scope == nil:
		return devscan.New()
	default:
		return devscan.NewScoped(scope...)
	}
}

// previewHalted returns why discovery stopped, once it has, so the
// answer comes from memory rather than being re-asked of a machine that
// already said no.
func (a *App) previewHalted() error {
	a.preview.mu.Lock()
	defer a.preview.mu.Unlock()
	return a.preview.halted
}

// devServerOwners is the set of processes this app started that a
// listening socket can be traced back to: each thread's provider session
// and each thread's running terminals.
//
// Both spawn paths call procutil.ConfigureGroup, so each of these leads
// its own process group and PGID equals PID. They are carried separately
// anyway, because the two are matched differently: a dev server that
// daemonised has left the ancestor chain and is still in the group.
func (a *App) devServerOwners() []devscan.Owner {
	var owners []devscan.Owner
	if a.sessionRuntime != nil {
		for _, process := range a.sessionRuntime.ThreadProcesses() {
			pgid := process.PGID
			if pgid <= 0 {
				pgid = process.PID
			}
			owners = append(owners, devscan.Owner{
				ThreadID: process.ThreadID,
				PID:      process.PID,
				PGID:     pgid,
				WorkDir:  process.WorkDir,
			})
		}
	}
	if a.terminals != nil {
		for _, process := range a.terminals.ThreadProcesses() {
			owners = append(owners, devscan.Owner{
				ThreadID: process.ThreadID,
				PID:      process.PID,
				PGID:     process.PID,
			})
		}
	}
	return owners
}

// previewGateway returns the App's one gateway, building it on the first
// reconcile. Nil until the transport server is wired, which is every
// fixture that never called Start — and a nil gateway means the list is
// published with no listeners behind it rather than not published.
func (a *App) previewGateway() *transport.PreviewGateway {
	srv := a.transportServer.Load()
	if srv == nil {
		return nil
	}

	a.preview.mu.Lock()
	defer a.preview.mu.Unlock()
	if a.preview.gateway == nil {
		a.preview.gateway = transport.NewPreviewGateway(transport.PreviewGatewayConfig{
			// Both sources read their own state on every bind, so the
			// list is built once and never goes stale.
			Sources: a.previewSources(srv),
			// The same conjunction every other path consults, asked
			// fresh on every request: a session admits work only while
			// its own row and its device's row are both unrevoked.
			SessionLive: srv.SessionLive,
		})
	}
	return a.preview.gateway
}

// previewGatewayBuilt reports whether a gateway was ever built, without
// building one. Shutdown asks so a backend that served no preview does
// not record a step it never took.
func (a *App) previewGatewayBuilt() bool {
	a.preview.mu.Lock()
	defer a.preview.mu.Unlock()
	return a.preview.gateway != nil || a.preview.files != nil
}

// closePreviewGateway retires every preview listener and every grant it
// handed out. Called from Shutdown; a backend that restarted ends the
// previews it was serving.
func (a *App) closePreviewGateway() error {
	a.preview.mu.Lock()
	gateway := a.preview.gateway
	a.preview.gateway = nil
	files := a.preview.files
	a.preview.files = nil
	a.preview.mu.Unlock()
	if gateway != nil {
		gateway.Close()
	}
	if files != nil {
		files.Close()
	}
	return nil
}

// resetNetworkPreviews makes a sharing-policy change end the listeners it
// previously admitted. Disconnecting app sockets alone does not stop a browser
// preview, and a listener bound to a LAN address survives a main-mux rebind.
func (a *App) resetNetworkPreviews() {
	a.preview.mu.Lock()
	gateway, files := a.preview.gateway, a.preview.files
	a.preview.gateway = nil
	a.preview.mu.Unlock()
	if gateway != nil {
		gateway.Close()
	}
	if files != nil {
		files.CloseNetwork()
	}
}

// previewHost is the authority a preview URL on this machine names, and
// it is the SOURCES that answer it — the same objects the gateway binds
// through, asked the same way. Deriving it separately here is how the
// screen would come to show an address nothing is listening on.
//
// Empty means this backend has no address to share a preview on at all,
// which the client renders as its own sentence rather than as a broken
// link.
func (a *App) previewHost() string {
	srv := a.transportServer.Load()
	if srv == nil {
		return ""
	}
	for _, source := range a.previewSources(srv) {
		if host := source.PreviewHost(); host != "" {
			return host
		}
	}
	return ""
}

// MintPreviewURL returns the URL that opens a thread's dev server from
// the device asking. The ticket it carries is single-use, expires in a
// minute and is bound to (this caller, this port), so the URL is worth
// nothing to anyone else and nothing at all after it is opened once.
//
// The path is the dev server's own, taken verbatim from the link the
// person clicked and preserved byte for byte: a dev server routes its
// hot-reload upgrade only when the path matches exactly.
//
// The thread is what ROUTES the call — the preview lives on the machine
// running that thread — and it is deliberately not what authorizes it.
// `preview:open` is, on the machine that answers.
//
//ao:scope preview:open
//ao:remote
func (a *App) MintPreviewURL(ctx context.Context, threadID string, port int, path string) (string, error) {
	if threadID == "" {
		return "", fmt.Errorf("a preview URL is minted for a thread; none was named")
	}
	gateway := a.previewGateway()
	if gateway == nil {
		return "", fmt.Errorf("this backend is not serving previews")
	}
	// A port this backend holds itself has no listener, so the gateway
	// would refuse it anyway; what this adds is the sentence that says
	// which port it is and why, rather than the generic one for a port
	// nobody shared.
	if a.selfHeldPreviewPort(port) {
		return "", errors.New(previewSelfPortSentence(port))
	}
	// The caller's own session is the principal. A call with no session
	// is the page on this machine, whose principal is the host presence
	// itself — an empty id, which the gateway reads as exactly that.
	return gateway.MintURL(transport.SessionFromContext(ctx), port, path)
}

// GetDevServers returns this machine's dev-server list.
//
// It scans on demand rather than reading whatever the loop last
// published, because the loop is idle on every install nobody is
// watching this machine from — which includes the ordinary desktop case
// where this call is the only reader there will ever be.
//
// `preview:open`, not a read scope. The list names every loopback port
// on this host that answers like a page, along with the process holding
// each one: that is a port-scan of the machine, and it rides the same
// execute-tier capability as the gateway it feeds.
//
//ao:scope preview:open
//ao:route selected
func (a *App) GetDevServers(ctx context.Context) (devscan.DevServerList, error) {
	servers, err := a.scanDevServers(ctx)
	if err != nil {
		return devscan.DevServerList{}, err
	}
	return devscan.DevServerList{
		Servers:     servers,
		PreviewHost: a.previewHost(),
	}, nil
}

// AllowPreviewPort adds a port to this machine's hand-named preview set,
// so a dev server the scan could not attribute to a thread becomes
// reachable from the owner's other devices. Returns the whole set.
//
// `access:admin` and deliberately no step-up. The act exposes the
// owner's own dev server to the owner's own paired devices, over the
// same authenticated listener everything else here rides; it changes
// nothing about what this backend binds, which is the class of change
// step-up exists for.
//
//ao:scope access:admin
//ao:route selected
//ao:remote
func (a *App) AllowPreviewPort(ctx context.Context, port int) ([]int, error) {
	if err := a.refuseSelfHeldPreviewPort(ctx, port); err != nil {
		return nil, err
	}
	return a.setPreviewPorts(ctx, func(current []int) []int {
		for _, existing := range current {
			if existing == port {
				return current
			}
		}
		return append(current, port)
	})
}

// refuseSelfHeldPreviewPort answers BEFORE the set is written, because a
// port this backend holds is one the gateway will never serve: storing
// it would persist a standing choice that can only ever come back as a
// row saying it cannot be kept.
//
// It scans, because the candidate being named is not in the set yet and
// so has no row on the published list. The scan is the same one the
// write does on its way out and the probe verdicts behind it are
// memoized, so the second pass costs the socket-table read and no dials.
// A scan that CANNOT run is not a refusal: the platform saying it cannot
// look is the same answer that leaves the gateway with nothing to bind
// either, and the fold in reconcilePreviewListeners still refuses the
// row on any machine that can look.
func (a *App) refuseSelfHeldPreviewPort(ctx context.Context, port int) error {
	servers, err := a.scanDevServers(ctx)
	if err != nil {
		return nil
	}
	self := os.Getpid()
	for _, row := range servers {
		if row.Port == port && row.PID == self {
			return errors.New(previewSelfPortSentence(port))
		}
	}
	return nil
}

// DisallowPreviewPort removes a port from the hand-named preview set.
// A port the scan attributed to a live thread stays in the list on its
// own account: this call removes the owner's standing choice, and the
// answer says what the set is now.
//
//ao:scope access:admin
//ao:route selected
func (a *App) DisallowPreviewPort(ctx context.Context, port int) ([]int, error) {
	return a.setPreviewPorts(ctx, func(current []int) []int {
		kept := make([]int, 0, len(current))
		for _, existing := range current {
			if existing != port {
				kept = append(kept, existing)
			}
		}
		return kept
	})
}

// setPreviewPorts applies one change to the persisted set and publishes
// a fresh list, so the screen that asked for the change sees its effect
// without waiting for a tick that may never come.
//
// The port is validated by settings.SetNetwork, which is the one write
// path for this key; a refusal is returned verbatim, naming the value.
func (a *App) setPreviewPorts(ctx context.Context, change func([]int) []int) ([]int, error) {
	if a.settings == nil {
		return nil, fmt.Errorf("settings service unavailable")
	}
	stored := a.currentSettings().Network
	next := stored
	next.PreviewPorts = change(append([]int(nil), stored.PreviewPorts...))

	// The write announces itself: the settings service's one change
	// observer emits settings:updated (app_settings_broadcast.go), so
	// every other attached screen converges without a second emit here.
	updated, err := a.settings.SetNetwork(next)
	if err != nil {
		return nil, err
	}

	// Best effort: the set is already persisted, and a scan that fails
	// here must not turn a successful write into a failed one. If the scan
	// failed transiently after ports were removed from previewPorts, retire
	// those explicitly disallowed ports from the gateway and cached list
	// immediately while preserving unrelated live previews.
	if _, scanErr := a.scanDevServers(ctx); scanErr != nil {
		log.Printf("devscan: preview set updated but the list could not be refreshed: %v", scanErr)
		if !errors.Is(scanErr, devscan.ErrUnsupported) {
			if removed := removedPreviewPorts(stored.PreviewPorts, updated.Network.PreviewPorts); len(removed) > 0 {
				a.reconcileRemovedPreviewPorts(removed)
			}
		}
	}
	return previewPortsOf(updated.Network), nil
}

// removedPreviewPorts returns ports present in before that are absent from after.
func removedPreviewPorts(before, after []int) map[int]struct{} {
	if len(before) == 0 {
		return nil
	}
	kept := make(map[int]struct{}, len(after))
	for _, port := range after {
		kept[port] = struct{}{}
	}
	var removed map[int]struct{}
	for _, port := range before {
		if _, ok := kept[port]; ok {
			continue
		}
		if removed == nil {
			removed = make(map[int]struct{})
		}
		removed[port] = struct{}{}
	}
	return removed
}

// reconcileRemovedPreviewPorts applies an explicit DisallowPreviewPort removal
// against the cached list and preview gateway when the follow-up scan failed
// transiently. It re-checks the current persisted previewPorts under scan.Lock
// so a concurrent AllowPreviewPort is never undone, and retires only the
// disallowed ports via gateway.RetirePorts so idle-released listeners are never
// reopened. Ports attributed to a live thread remain shared as attributed.
func (a *App) reconcileRemovedPreviewPorts(removed map[int]struct{}) {
	if a.preview.beforeReconcileRemoved != nil {
		a.preview.beforeReconcileRemoved()
	}
	a.preview.scan.Lock()
	defer a.preview.scan.Unlock()
	if a.previewHalted() != nil {
		return
	}

	currentlyAllowed := make(map[int]struct{})
	for _, port := range a.currentSettings().Network.PreviewPorts {
		currentlyAllowed[port] = struct{}{}
	}
	stillRemoved := make(map[int]struct{}, len(removed))
	for port := range removed {
		if _, reAllowed := currentlyAllowed[port]; !reAllowed {
			stillRemoved[port] = struct{}{}
		}
	}
	if len(stillRemoved) == 0 {
		return
	}

	a.preview.mu.Lock()
	prior := append([]devscan.DevServer(nil), a.preview.last...)
	a.preview.mu.Unlock()

	next := make([]devscan.DevServer, 0, len(prior))
	var retire []int
	seenInPrior := make(map[int]struct{}, len(prior))
	for _, row := range prior {
		seenInPrior[row.Port] = struct{}{}
		if _, wasRemoved := stillRemoved[row.Port]; wasRemoved && row.Source == devscan.SourceAllowed {
			if row.ThreadID != "" {
				row.Source = devscan.SourceAttributed
				next = append(next, row)
				continue
			}
			retire = append(retire, row.Port)
			if row.Listening {
				row.Allowed = false
				row.Source = devscan.SourceSeen
				row.Note = ""
				next = append(next, row)
			}
			continue
		}
		next = append(next, row)
	}
	for port := range stillRemoved {
		if _, seen := seenInPrior[port]; !seen {
			retire = append(retire, port)
		}
	}

	a.preview.mu.Lock()
	gateway := a.preview.gateway
	a.preview.mu.Unlock()
	if gateway != nil && len(retire) > 0 {
		gateway.RetirePorts(retire)
	}
	next = foldPreviewGatewayState(next, gateway)

	list := a.devServerList(next)
	a.preview.mu.Lock()
	a.preview.last = slices.Clone(next)
	a.preview.lastHost = list.PreviewHost
	a.preview.published = true
	a.preview.mu.Unlock()

	a.emit(devServerListChannel.With(list))
}

// previewPortsOf answers with a non-nil slice, so a client that emptied
// the set receives `[]` rather than `null`.
func previewPortsOf(n settings.NetworkSettings) []int {
	if n.PreviewPorts == nil {
		return []int{}
	}
	return n.PreviewPorts
}
