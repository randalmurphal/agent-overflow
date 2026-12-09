//go:build !noremote

package tailnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/envknob"
	"tailscale.com/ipn"
	"tailscale.com/tsnet"
	"tailscale.com/types/logger"

	"agent-overflow/internal/workgroup"
)

const (
	// watchRetryDelay is how long the status watcher waits before
	// re-subscribing to the IPN bus after the subscription ended while
	// the node is still alive. Short, because until it is back the
	// published status is frozen at whatever it last saw.
	watchRetryDelay = time.Second

	// closeDrainTimeout bounds how long Close waits for the node's
	// goroutines to return. tsnet.Close is synchronous for the parts it
	// can be, but its teardown fans out ~45 goroutines and one spike run
	// in 27 cycles had stragglers past 30s — so the wait is bounded and
	// a timeout is reported rather than hung on.
	closeDrainTimeout = 15 * time.Second
)

// Node is one tsnet node: construct, start, hand out listeners, close.
//
// SINGLE USE. A closed Node is not restarted — the caller builds
// another one on the same Dir, which is exactly how the node keeps its
// identity across an off/on cycle. Making Node itself restartable would
// mean carrying a started flag through two more states for no gain, and
// the one operation that MUST consult that flag (Close, which panics on
// a tsnet.Server that was never started) is easier to get right when it
// is asked once.
type Node struct {
	opts Options

	// mu guards everything below. Held only for field reads and writes,
	// never across a tsnet call.
	mu      sync.Mutex
	srv     *tsnet.Server
	lc      *local.Client
	started bool
	closed  bool
	status  Status

	// events carries one wake-up per status change, coalesced. The
	// reconciler selects on it so attaching a listener the moment the
	// node reaches Running needs no poll.
	events chan struct{}

	// stopWatch ends the status watcher; watching joins it.
	stopWatch context.CancelFunc
	watching  workgroup.Group
}

// New builds a node. Nothing happens yet: no goroutine, no socket, no
// file. A user who never turns the feature on pays the cost of this
// struct and nothing else (spec §7, "tsnet is opt-in and lazily
// initialized").
func New(opts Options) (*Node, error) {
	if strings.TrimSpace(opts.Dir) == "" {
		return nil, fmt.Errorf("tailnet: a state directory is required, or every start would enroll a new device")
	}
	return &Node{
		opts:   opts,
		events: make(chan struct{}, 1),
	}, nil
}

// Events delivers one wake-up per status change, coalesced to a depth of
// one. Never closed while the node lives; Close closes it, so a
// reconciler selecting on it also learns the node went away.
func (n *Node) Events() <-chan struct{} { return n.events }

// Start brings the node up and begins publishing status. It returns as
// soon as the backend is constructed — reaching Running takes an
// interactive sign-in the first time, and the caller watches Status for
// that rather than blocking here.
//
// Deliberately NOT built on tsnet's Up: Up waits for Running and never
// returns while the node sits in NeedsLogin, so an app that called it
// would have no way to show the owner the link that would end the wait.
func (n *Node) Start() error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return fmt.Errorf("tailnet: node is closed")
	}
	if n.started {
		n.mu.Unlock()
		return nil
	}
	n.mu.Unlock()

	if err := os.MkdirAll(n.opts.Dir, 0o700); err != nil {
		return fmt.Errorf("tailnet: create state directory: %w", err)
	}
	hostname := n.opts.Hostname
	if hostname == "" {
		name, err := nodeHostname(n.opts.Dir, os.Hostname)
		if err != nil {
			return err
		}
		hostname = name
	}

	// Opt out of the log upload, always and unconditionally. tsnet
	// otherwise streams backend logs to log.tailscale.com for support
	// purposes; this feature's whole posture is that nothing leaves a
	// path the owner controls (spec §7), so the upload is not a choice
	// we offer and there is no setting for it. Set before Start because
	// the logger is built during it.
	noLogsOnce.Do(envknob.SetNoLogsNoSupport)

	logf := logger.Discard
	if n.opts.Logf != nil {
		logf = logger.Logf(n.opts.Logf)
	}
	srv := &tsnet.Server{
		Dir:        n.opts.Dir,
		Hostname:   hostname,
		ControlURL: n.opts.ControlURL,
		Logf:       logf,
		// The user-facing half of tsnet's own logging is the "go to this
		// URL" line, which this package publishes as Status.AuthURL
		// instead. Printing it to the app log as well would put a
		// single-use sign-in link somewhere it outlives its use.
		UserLogf: logger.Discard,
	}
	if err := srv.Start(); err != nil {
		return fmt.Errorf("tailnet: start node: %w", err)
	}
	lc, err := srv.LocalClient()
	if err != nil {
		// The node started, so it must be closed rather than leaked —
		// and it IS started, so Close is safe to call.
		_ = srv.Close()
		return fmt.Errorf("tailnet: reach the node's local API: %w", err)
	}

	// The watcher's context is the node's own lifetime, ended only by
	// Close: Start takes no caller context because the node outlives the
	// call that starts it.
	ctx, cancel := context.WithCancel(context.Background())
	n.mu.Lock()
	n.srv = srv
	n.lc = lc
	n.started = true
	n.stopWatch = cancel
	// Admitted under mu so a Close that takes stopWatch also joins it.
	leave, _ := n.watching.Enter()
	n.mu.Unlock()

	n.watching.GoEntered(leave, func() { n.watch(ctx, lc) })
	return nil
}

// noLogsOnce keeps the process-global opt-out to one call. The knob is a
// process property, not a per-node one.
var noLogsOnce sync.Once

// Listen returns a cleartext listener on the tailnet for the given port.
// The caller owns it: closing the listener stops serving, closing the
// node stops everything.
//
// The port is the caller's, and internal/app passes the SAME port the
// main listener binds, so every URL, cookie name and origin derivation
// stays uniform across the two. Netstack ports are userspace, so there
// is no privilege question and no conflict with the host's own ports.
func (n *Node) Listen(port int) (net.Listener, error) {
	srv, err := n.runningServer()
	if err != nil {
		return nil, err
	}
	ln, err := srv.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("tailnet: listen on port %d: %w", port, err)
	}
	return ln, nil
}

// ListenTLS returns an HTTPS listener on the tailnet's HTTPS port,
// serving a certificate tsnet obtains for the node's own ts.net name.
//
// tsnet owns that certificate end to end — it resolves one per handshake
// and orders it live on the first one — so nothing in this repository
// mints, stores or renews it, and the transport's own certificate source
// is not involved. It refuses unless the tailnet has MagicDNS and HTTPS
// enabled in its admin panel, which is a tailnet setting no code here
// can substitute for; the caller reports that refusal as status and
// serves the cleartext listener alone.
func (n *Node) ListenTLS() (net.Listener, error) {
	return n.ListenTLSOn(HTTPSPort)
}

// ListenTLSOn is the same listener on a port the caller names, for the
// dev-server previews: each one answers on the SAME port number the dev
// server itself uses, so a dev server's absolute URLs and every HMR
// client that derives its socket from `location.host` keep working.
//
// The certificate is the node's own either way — tsnet resolves one per
// handshake for the node's ts.net name, whatever port it arrived on — so
// this adds a port, not a second certificate story.
func (n *Node) ListenTLSOn(port int) (net.Listener, error) {
	srv, err := n.runningServer()
	if err != nil {
		return nil, err
	}
	ln, err := srv.ListenTLS("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("tailnet: listen for HTTPS on port %d: %w", port, err)
	}
	return ln, nil
}

// runningServer answers the started node, refusing a node that is not up
// yet. Both listen calls need it, and tsnet's own ListenTLS would
// otherwise block forever waiting for a sign-in that has not happened.
func (n *Node) runningServer() (*tsnet.Server, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case n.closed:
		return nil, fmt.Errorf("tailnet: node is closed")
	case !n.started:
		return nil, fmt.Errorf("tailnet: node is not started")
	case !n.status.Running():
		return nil, fmt.Errorf("tailnet: node is not on the tailnet yet (%s)", n.stateForMessage())
	}
	return n.srv, nil
}

// stateForMessage renders the backend state for an error sentence.
// Called under mu.
func (n *Node) stateForMessage() string {
	if n.status.State == "" {
		return "starting"
	}
	return n.status.State
}

// Status returns the current snapshot. Safe on a node that was never
// started, which answers a zero Status.
func (n *Node) Status() Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.status.clone()
}

// Close stops the node and waits, bounded, for its goroutines. Safe to
// call twice, and safe to call on a node that was never started.
//
// The never-started case is the one that must be guarded rather than
// tried: tsnet.Server.Close on a Server that has not run Start
// dereferences a nil backend and panics, and a disable that arrives
// while an enable is still failing is exactly that shape.
func (n *Node) Close() error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	n.closed = true
	srv, started, stop := n.srv, n.started, n.stopWatch
	n.srv, n.lc, n.stopWatch = nil, nil, nil
	close(n.events)
	n.mu.Unlock()

	if stop != nil {
		stop()
		n.watching.Wait()
	}
	if !started || srv == nil {
		return nil
	}

	// The teardown runs on its own goroutine so the wait below can be
	// bounded; on a timeout it is left to finish on its own.
	done := make(chan error, 1)
	go func() { done <- srv.Close() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("tailnet: close node: %w", err)
		}
		return nil
	case <-time.After(closeDrainTimeout):
		// The node's teardown is still running. Reporting rather than
		// waiting forever is the choice: the caller is a reconciler that
		// has to answer the user, and the stragglers are the node's own
		// goroutines, which hold no lock this process needs.
		return fmt.Errorf("tailnet: the node did not finish shutting down within %s", closeDrainTimeout)
	}
}

// watch owns the published status for the node's whole life. It
// re-subscribes if the bus ends while the node is still alive, because
// the alternative is a status frozen at whatever it last saw with
// nothing saying so.
func (n *Node) watch(ctx context.Context, lc *local.Client) {
	for ctx.Err() == nil {
		err := n.watchOnce(ctx, lc)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			n.recordError(fmt.Sprintf("lost the connection to the node's status feed: %v", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(watchRetryDelay):
		}
	}
}

// watchOnce holds one IPN bus subscription until it ends.
func (n *Node) watchOnce(ctx context.Context, lc *local.Client) (err error) {
	watcher, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := watcher.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close the status feed: %w", cerr))
		}
	}()

	// The subscription is live, so whatever ended the last one is over.
	n.clearError()
	for {
		notify, err := watcher.Next()
		if err != nil {
			return err
		}
		n.apply(ctx, lc, notify)
	}
}

// apply folds one notification into the published status.
func (n *Node) apply(ctx context.Context, lc *local.Client, notify ipn.Notify) {
	changed := false

	n.mu.Lock()
	if notify.BrowseToURL != nil && n.status.AuthURL != *notify.BrowseToURL {
		n.status.AuthURL = *notify.BrowseToURL
		changed = true
	}
	if notify.State != nil && n.status.State != notify.State.String() {
		n.status.State = notify.State.String()
		changed = true
		if *notify.State == ipn.Running {
			// The link is spent. Leaving it published would offer the
			// owner a sign-in that is already done.
			n.status.AuthURL = ""
		}
	}
	n.mu.Unlock()

	// DNS/certificate changes arrive as SelfChange while State stays
	// Running (verified against tsnet v1.102.3 with a local control plane).
	// Re-read on subscription snapshots too, even if State did not move.
	if notify.State != nil || notify.SelfChange != nil {
		changed = n.refreshIdentity(ctx, lc) || changed
	}
	if changed {
		n.signal()
	}
}

// refreshIdentity re-reads the facts that only a full status carries:
// the MagicDNS name, the tailnet addresses, and the names a certificate
// could be obtained for. Read on state/self changes, never heartbeats.
func (n *Node) refreshIdentity(ctx context.Context, lc *local.Client) bool {
	status, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		n.recordError(fmt.Sprintf("read the node's network identity: %v", err))
		return false
	}
	if status == nil {
		return false
	}
	name := ""
	var ips []string
	if status.Self != nil {
		name = strings.TrimSuffix(status.Self.DNSName, ".")
		for _, ip := range status.Self.TailscaleIPs {
			ips = append(ips, ip.String())
		}
	}
	domains := append([]string(nil), status.CertDomains...)

	n.mu.Lock()
	changed := n.status.DNSName != name || !slices.Equal(n.status.IPs, ips) || !slices.Equal(n.status.CertDomains, domains)
	n.status.DNSName = name
	n.status.IPs = ips
	n.status.CertDomains = domains
	n.mu.Unlock()
	n.clearError()
	return changed
}

func (n *Node) recordError(message string) {
	n.mu.Lock()
	changed := n.status.LastErr != message
	n.status.LastErr = message
	n.mu.Unlock()
	if changed {
		n.signal()
	}
}

func (n *Node) clearError() {
	n.mu.Lock()
	changed := n.status.LastErr != ""
	n.status.LastErr = ""
	n.mu.Unlock()
	if changed {
		n.signal()
	}
}

// signal wakes one waiter. Coalescing rather than queueing: a reader
// always reads the whole current status, so two changes that arrive
// before it looks are one thing to look at.
func (n *Node) signal() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	select {
	case n.events <- struct{}{}:
	default:
	}
}
