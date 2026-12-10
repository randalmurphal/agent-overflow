// Package previewapp owns this machine's dev-server list and the listeners
// that share it: which loopback ports are serving pages, which thread each
// belongs to, and which of them a preview URL can be minted for
// (docs/specs/remote-access.md §7, the port gateway).
//
// The scan itself lives in internal/devscan, which reads and nothing else.
// This package owns WHEN a scan is worth doing, the preview gateway the scan
// reconciles, and the file-preview manager. Who the owners are, whether
// anybody off this machine is reading the list, and where a preview is
// served from are the caller's answers, passed in Deps.
//
// The "when" is why the loop is gated rather than a plain ticker. Discovery
// exists to serve a person looking at this machine's dev servers from
// ANOTHER device; on a desktop-only install nobody reads the list, and a
// poll that scanned regardless would walk /proc and dial loopback ports
// every three seconds for an answer nothing consumes. So the loop scans only
// while Deps.Wanted says yes, and Scan runs on demand for everyone else.
package previewapp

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
	"agent-overflow/internal/filepreview"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"
)

const (
	// scanInterval is the published cadence. Fast enough that a dev server
	// an agent just started shows up while the person is still reading the
	// message that mentioned it; slow enough that the probe's 15s verdict
	// memo absorbs nearly every tick without a dial.
	scanInterval = 3 * time.Second

	// scanTimeout bounds one whole scan. The enumerator is file reads and
	// the probe has its own per-candidate bound, so this is the backstop for
	// a machine with a great many candidates at once, and it stays under the
	// cadence so passes cannot pile up.
	scanTimeout = 2 * time.Second
)

// Deps are the capabilities the service reads. Every field is a func read at
// the moment it is needed, because the App builds the service on first use
// and its settings service, transport server and life context are installed
// during Start.
type Deps struct {
	// Context is the owner's lifetime; the scan loop ends with it.
	Context func() context.Context
	// Settings is the one write path for the persisted preview set. Nil
	// reads as the defaults and refuses writes.
	Settings func() *settings.Service
	// Server is the running transport server, nil until one is wired. A nil
	// server means the list is published with no listeners behind it.
	Server func() *transport.Server
	// Sources are where a preview is served from, in policy order. Called
	// once per gateway or file-preview manager; each source reads its own
	// state on every bind.
	Sources func(*transport.Server) []transport.PreviewListenerSource
	// Owners are the processes a listening socket can be traced back to.
	Owners func() []devscan.Owner
	// Wanted reports whether anybody off this machine can use the list.
	Wanted func() bool
	// Publish announces a changed list.
	Publish func(devscan.DevServerList)
}

// Scanner is what the service needs of a scan. devscan.Scanner is the one
// production implementation; the interface exists so a fixture can install
// its own, which is what makes the test-binary refusal possible.
type Scanner interface {
	Scan(ctx context.Context, owners []devscan.Owner, allowed []int) ([]devscan.DevServer, error)
}

// Option configures a Service at construction.
type Option func(*Service)

// WithScanner installs the scanner every pass uses, in place of the one the
// service would build on first use.
func WithScanner(scanner Scanner) Option {
	return func(s *Service) { s.scanner = scanner }
}

// Service owns the scan loop, the published list, the preview gateway and
// the file-preview manager. Its zero-dependency state is a service with no
// loop running and no scanner built.
type Service struct {
	deps Deps

	// loops holds the scan loop; Stop cancels and joins it.
	loops      workgroup.Group
	cancelLoop context.CancelFunc

	// scan serializes scans. The loop and an on-demand Scan can both want
	// one; the scanner is safe for concurrent use, but two overlapping
	// passes would each see half of the other's grace bookkeeping, and one
	// at a time costs nothing at this cadence.
	scan sync.Mutex

	mu sync.Mutex
	// scanner is nil until the first pass builds one. One per service,
	// because the probe memo and the grace deadlines are its state.
	scanner Scanner
	// scanScope is an isolated boot's scan roots, set by ScopeScan. Nil
	// outside an isolated boot.
	scanScope []int
	// halted is set only when discovery is permanently unsupported on this
	// platform (devscan.ErrUnsupported). Transient scan failures (such as
	// lsof/ps timeouts under load) back off and retry on later ticks
	// instead of halting discovery for the process lifetime.
	halted error
	// consecutiveFailures and backoffTicks pace retries after transient
	// scan failures in the periodic loop without adding another timer.
	consecutiveFailures int
	backoffTicks        int
	// last is the newest published list, so a caller that arrives between
	// ticks is answered without a scan of its own.
	last      []devscan.DevServer
	lastHost  string
	published bool
	// gateway holds this machine's preview listeners. Built on first use
	// from the running transport server, and nil while none is wired,
	// which is what makes discovery work on its own with nothing served
	// behind it.
	gateway *transport.PreviewGateway
	files   *filepreview.Manager
	// closed is set by Close; nothing is built after it.
	closed bool

	// beforeReconcileRemoved is a test synchronization gate invoked right
	// before reconcileRemovedPorts acquires scan.
	beforeReconcileRemoved func()
}

// New returns a service with no loop running and nothing built.
func New(deps Deps, opts ...Option) *Service {
	s := &Service{deps: deps}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ScopeScan confines the scan to an isolated boot's process trees: the
// positive pids given plus this backend's own, so the scope is never empty.
// It applies to the scanner the first pass builds, so an isolated boot calls
// it before Start.
func (s *Service) ScopeScan(pids []int) {
	roots := make([]int, 0, len(pids)+1)
	for _, pid := range pids {
		if pid > 0 {
			roots = append(roots, pid)
		}
	}
	roots = append(roots, os.Getpid())
	s.mu.Lock()
	s.scanScope = roots
	s.mu.Unlock()
}

// ScanScope returns the roots ScopeScan set, nil outside an isolated boot.
func (s *Service) ScanScope() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.scanScope)
}

// Start runs the discovery loop until Stop or the end of Deps.Context. It
// runs nothing once Stop has been called.
func (s *Service) Start() {
	ctx, cancel := context.WithCancel(s.deps.Context())
	s.mu.Lock()
	s.cancelLoop = cancel
	s.mu.Unlock()
	started := s.loops.Go(func() {
		ticker := time.NewTicker(scanInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				s.releaseListeners()
				return
			case <-ticker.C:
				if !s.scanTick(ctx) {
					return
				}
			}
		}
	})
	if !started {
		cancel()
	}
}

// Stop ends the discovery loop and joins it. It leaves the gateway and the
// file previews to Close.
func (s *Service) Stop() {
	s.mu.Lock()
	cancel := s.cancelLoop
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.loops.Close()
}

// scanTick runs one pass and reports whether the loop goes on. Idle
// discovery retains independently opened previews; permanent unsupported
// errors halt the loop and retire listeners, while transient errors back off
// and retry on later ticks.
func (s *Service) scanTick(ctx context.Context) bool {
	if !s.deps.Wanted() {
		// The app's connection may disappear after handing a preview to a
		// browser. Stop scanning, but let that browser retain its own grant.
		s.mu.Lock()
		gateway := s.gateway
		s.consecutiveFailures = 0
		s.backoffTicks = 0
		s.mu.Unlock()
		if gateway != nil {
			gateway.ReleaseIdlePorts()
		}
		return true
	}
	s.mu.Lock()
	skip := s.backoffTicks > 0
	if skip {
		s.backoffTicks--
	}
	s.mu.Unlock()
	if skip {
		return true
	}
	if _, err := s.Scan(ctx); err != nil {
		if errors.Is(err, devscan.ErrUnsupported) {
			log.Printf("devscan: dev-server discovery stopped: %v", err)
			return false
		}
		// Transient failure (e.g. lsof/ps timeout under load): back off
		// exponentially (1, 2, 4, 8 skipped ticks) and keep the loop alive
		// so discovery recovers once the transient error clears.
		s.mu.Lock()
		s.consecutiveFailures++
		skipTicks := 1 << min(s.consecutiveFailures-1, 3)
		s.backoffTicks = skipTicks
		failures := s.consecutiveFailures
		s.mu.Unlock()
		log.Printf("devscan: transient dev-server scan error (attempt %d, retrying in %s): %v",
			failures, time.Duration(skipTicks+1)*scanInterval, err)
	}
	return true
}

// Scan runs one pass and publishes it when it changed. The returned list is
// also cached, so a caller arriving between ticks is answered from it.
func (s *Service) Scan(ctx context.Context) ([]devscan.DevServer, error) {
	s.scan.Lock()
	defer s.scan.Unlock()

	if err := s.haltedErr(); err != nil {
		return nil, err
	}

	scanCtx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	servers, err := s.currentScanner().Scan(scanCtx, s.deps.Owners(), s.network().PreviewPorts)
	if err != nil {
		if errors.Is(err, devscan.ErrUnsupported) {
			s.mu.Lock()
			s.halted = err
			s.last = nil
			s.lastHost = ""
			s.published = false
			s.mu.Unlock()
			// Halting is permanent, so no later pass will reconcile the
			// served set again. Hand the last pass's listeners back here,
			// where the halt is recorded, rather than in the loop: the
			// on-demand path halts through this same code and would
			// otherwise leave a backend that can no longer look at itself
			// still proxying whatever it saw last.
			s.releaseListeners()
		}
		return nil, err
	}

	// Reconcile BEFORE publishing, so the notes the list carries describe
	// the listeners it is describing rather than the previous pass's.
	servers = s.reconcileListeners(servers)
	list := s.list(servers)

	s.mu.Lock()
	changed := !s.published ||
		s.lastHost != list.PreviewHost ||
		!slices.Equal(s.last, servers)
	if changed {
		s.last = slices.Clone(servers)
		s.lastHost = list.PreviewHost
		s.published = true
	}
	s.consecutiveFailures = 0
	s.backoffTicks = 0
	s.mu.Unlock()

	if changed {
		s.deps.Publish(list)
	}
	return servers, nil
}

// List scans on demand and returns the rows with the address a preview URL
// on this machine would name.
func (s *Service) List(ctx context.Context) (devscan.DevServerList, error) {
	servers, err := s.Scan(ctx)
	if err != nil {
		return devscan.DevServerList{}, err
	}
	return s.list(servers), nil
}

// list wraps the rows with the address a preview URL on this machine would
// name.
func (s *Service) list(servers []devscan.DevServer) devscan.DevServerList {
	return devscan.DevServerList{
		Servers:     servers,
		PreviewHost: s.PreviewHost(),
	}
}

// network is the persisted network settings, or the defaults while no
// settings service is installed.
func (s *Service) network() settings.NetworkSettings {
	svc := s.deps.Settings()
	if svc == nil {
		return settings.DefaultSettings.Network
	}
	return svc.Get().Network
}

// haltedErr returns why discovery stopped, once it has, so the answer comes
// from memory rather than being re-asked of a machine that already said no.
func (s *Service) haltedErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.halted
}

// currentScanner returns the service's one scanner, building it on first
// use. An install that never looks at a dev server never allocates it.
func (s *Service) currentScanner() Scanner {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scanner == nil {
		s.scanner = newScanner(s.scanScope, testing.Testing())
	}
	return s.scanner
}

// refusingScanner is what a test binary gets when no fixture installed a
// scanner. A real scan reads this machine's socket tables and then DIALS
// every candidate port on loopback: on a developer's box those ports belong
// to their own work, and on macOS the enumerator shells out besides. A
// fixture that wants list behaviour installs a fake with the rows it means
// to assert.
type refusingScanner struct{}

func (refusingScanner) Scan(context.Context, []devscan.Owner, []int) ([]devscan.DevServer, error) {
	return nil, errors.New(
		"tests must not scan this machine's listening ports; install a fake with previewapp.WithScanner")
}

// newScanner picks this process's scanner from the isolated scan scope (nil
// outside an isolated boot). A test binary always refuses, isolated or not:
// a scoped scan of the test's own process would still dial its httptest
// servers. testing.Testing() is false in every production process, so the
// refusal costs an ordinary run nothing.
func newScanner(scope []int, testBinary bool) Scanner {
	switch {
	case testBinary:
		return refusingScanner{}
	case scope == nil:
		return devscan.New()
	default:
		return devscan.NewScoped(scope...)
	}
}

// refuseOwnPorts takes this backend's own listeners back out of the preview
// set, whichever way they got into it.
//
// This process holds several loopback ports besides the one the page loaded
// from: the design listener, the browser and design MCP endpoints, the CDP
// relay, the opt-in pprof server, the harness control plane, and one preview
// listener per port already being shared. Several of them answer a GET like
// a page, so the scan offers them as candidates and the owner can name one
// by hand. Proxying to one would point a preview listener at this app, on a
// port whose whole admission is a preview cookie rather than a session.
//
// The scan already carries the answer: it reports the PID holding each
// socket, and this process knows its own. So the rule is one comparison and
// it covers every port above at once, with no listener inventory to keep in
// step. The row stays on the list, refused and carrying its sentence, for
// the reason every other unservable row does: a promise nothing can keep is
// worse than a refusal.
func refuseOwnPorts(servers []devscan.DevServer, self int) []devscan.DevServer {
	for i := range servers {
		if servers[i].PID != self {
			continue
		}
		servers[i].Allowed = false
		servers[i].Note = selfPortSentence(servers[i].Port)
	}
	return servers
}

// selfPortSentence is the one wording for that refusal, shared by the row,
// the hand-naming refusal and the mint, so a person who meets it twice
// reads the same sentence.
func selfPortSentence(port int) string {
	return fmt.Sprintf("Port %d is served by Agent Overflow itself, so it is not shared as a dev server.", port)
}

// selfHeldPort reports whether the newest published list saw this port held
// by this process. Read from that list rather than scanned for: the fold
// stamps every such row, and a mint must not cost a walk of the machine's
// socket tables.
func (s *Service) selfHeldPort(port int) bool {
	self := os.Getpid()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.last {
		if row.Port == port {
			return row.PID == self
		}
	}
	return false
}
