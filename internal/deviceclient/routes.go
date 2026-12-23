package deviceclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/logging"
	"agent-overflow/internal/workgroup"
)

// Match native route selection: allow DNS and a cold VPN path to establish.
// The first verified alternative wins immediately; this only bounds failures.
const routeProbeTimeout = 20 * time.Second

// How long a verified just-failed route waits for an alternative before it
// is reused. The preference for alternatives is real — a proxy can serve
// health checks while dropping socket upgrades, so the route that just
// failed a live request is the least trustworthy verified candidate — but
// holding its verified answer until dead candidates burn the whole probe
// deadline turned every tailnet flap into a 20-second reconnect stall.
const routeFallbackGrace = time.Second

// A route and its verifier are immutable together. The carrier keeps its
// original target URL; this transport selects before sending, never retries a
// request that may already have crossed the wire, and rewrites only authority.
type dialRoute struct {
	computerroute.Route
	target    *url.URL
	transport http.RoundTripper
}

type routeSelection struct {
	done     chan struct{}
	revision uint64
	cancel   context.CancelFunc
	route    *dialRoute
	err      error
}

type routeTransport struct {
	owner *Client
	// selections runs each route selection. Nothing joins it: a selection
	// takes the owner's mutex, which Retire holds while it cancels one, and
	// every selection ends with its context (update, CloseIdleConnections,
	// the owner's lifetime, routeProbeTimeout).
	selections   workgroup.Group
	original     *url.URL
	initial      *dialRoute
	mu           sync.Mutex
	current      *dialRoute
	alternatives []*dialRoute
	failed       bool
	selecting    *routeSelection
	lastError    error
	retryAt      time.Time
	revision     uint64
	// outcomes is each known route's last health check, in memory only
	// and pruned with the route set, so a reopened client starts unchecked.
	outcomes map[computerroute.Route]routeCheck
}

// routeCheck is one finished health check of one route.
type routeCheck struct {
	outcome RouteOutcome
	detail  string
	at      time.Time
}

func (c *Client) installRoutes() {
	original, _ := url.Parse(c.base) // dialBase already validated it.
	initial := computerroute.Route{Endpoint: c.base, CertFingerprint: c.session.CertFingerprint}
	if normalized, err := computerroute.Normalize(initial); err == nil {
		initial = normalized
	}
	target, _ := url.Parse(initial.Endpoint)
	first := &dialRoute{Route: initial, target: target, transport: c.http.Transport}
	routes := &routeTransport{owner: c, original: original, initial: first, current: first}
	routes.update(computerroute.Merge(nil, c.session.Routes))
	for _, candidate := range routes.alternatives {
		if candidate.Endpoint == c.session.LastEndpoint && candidate != first {
			routes.current, routes.failed = candidate, true // verify a saved alternative on this boot.
			break
		}
	}
	c.routes = routes
	c.http.Transport = routes
}

func (t *routeTransport) update(routes []computerroute.Route) {
	t.mu.Lock()
	defer t.mu.Unlock()
	previous := t.alternatives
	reusable := append([]*dialRoute{t.initial, t.current}, previous...)
	var next []*dialRoute
	for _, route := range routes {
		var reused *dialRoute
		for _, old := range reusable {
			if old.Route == route {
				reused = old
				break
			}
		}
		if reused == nil {
			target, _ := url.Parse(route.Endpoint)
			reused = &dialRoute{Route: route, target: target, transport: NewPinnedTransport(route.CertFingerprint, WithDialContext(t.owner.dial))}
		}
		next = append(next, reused)
	}
	if slices.Equal(previous, next) {
		return
	}
	t.alternatives = next
	t.revision++
	if t.selecting != nil {
		t.selecting.cancel()
		t.selecting = nil
	}
	for _, route := range next {
		if route.Endpoint == t.current.Endpoint && route.CertFingerprint != t.current.CertFingerprint {
			t.failed = true
		}
	}
	for _, old := range previous {
		if old != t.initial && old != t.current && !slices.Contains(next, old) {
			closeIdleRoute(old)
		}
	}
	for route := range t.outcomes {
		if !t.knownLocked(route) {
			delete(t.outcomes, route)
		}
	}
	// Newly learned addresses can repair a previously exhausted route set.
	t.retryAt = time.Time{}
}

func closeIdleRoute(route *dialRoute) {
	if closer, ok := route.transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t *routeTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.selecting != nil {
		t.selecting.cancel()
		t.selecting = nil
	}
	closeIdleRoute(t.initial)
	closeIdleRoute(t.current)
	for _, route := range t.alternatives {
		closeIdleRoute(route)
	}
}

func (t *routeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.User != nil || req.URL.Scheme != t.original.Scheme || !strings.EqualFold(req.URL.Host, t.original.Host) {
		return nil, errors.New("deviceclient: request does not belong to this computer")
	}
	route, err := t.choose(req.Context())
	if err != nil {
		return nil, err
	}
	t.owner.mu.Lock()
	retired := t.owner.retired
	t.owner.mu.Unlock()
	if retired {
		return nil, ErrNoSession
	}
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = route.target.Scheme, route.target.Host, ""
	response, err := route.transport.RoundTrip(out)
	// A proxy can serve HTTP while dropping the socket upgrade. Authentication
	// refusals still belong to renewal — and the upgrade's own refusal is the
	// unfingerprintable 404 a spent ticket or a dead session gets, which is
	// not a broken route either. Other failed upgrades invalidate this route
	// so a reconnect can use a healthy listener for the same computer.
	badUpgrade := response != nil && strings.EqualFold(req.Header.Get("Upgrade"), "websocket") &&
		response.StatusCode != http.StatusSwitchingProtocols && response.StatusCode != http.StatusUnauthorized &&
		response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusNotFound
	if (err != nil && !errors.Is(req.Context().Err(), context.Canceled)) || (response != nil && response.StatusCode >= 500) || badUpgrade {
		t.mu.Lock()
		if t.current == route {
			t.failed = true
		}
		t.mu.Unlock()
		// The route's other idle connections may share the failure, such as
		// a path that died without a close. The next request or health
		// probe dials instead of waiting out its deadline on one of them.
		closeIdleRoute(route)
	}
	return response, err
}

func (t *routeTransport) choose(ctx context.Context) (*dialRoute, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	// Legacy single-endpoint clients keep their existing request behavior.
	if !t.failed || len(t.alternatives) == 0 {
		route := t.current
		t.mu.Unlock()
		return route, nil
	}
	flight := t.selecting
	if flight == nil || flight.revision != t.revision {
		if time.Now().Before(t.retryAt) {
			err := t.lastError
			t.mu.Unlock()
			return nil, err
		}
		// The selection is shared by every request waiting on it, so the one
		// that started it cannot cancel it; the owner's lifetime can.
		selCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), routeProbeTimeout)
		if lifetime := t.owner.lifetime; lifetime != nil {
			stop := context.AfterFunc(lifetime, cancel)
			end := cancel
			cancel = func() {
				stop()
				end()
			}
		}
		revision := t.revision
		flight = &routeSelection{done: make(chan struct{}), revision: revision, cancel: cancel}
		t.selecting = flight
		current := t.current
		candidates := append([]*dialRoute(nil), t.alternatives...)
		// An advertised trust update for the original origin takes precedence.
		if !slices.ContainsFunc(candidates, func(route *dialRoute) bool { return route.Endpoint == t.initial.Endpoint }) {
			candidates = append(candidates, t.initial)
		}
		t.selections.Go(func() { t.selectRoute(selCtx, flight, candidates, current, revision) })
	}
	t.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return flight.route, flight.err
	}
}

// Probe verifies whether the paired computer is currently reachable using a
// credential-free GET /healthz. Multi-route clients probe all known routes
// through route selection and adopt the verified winner; single-route clients
// verify their endpoint directly.
func (c *Client) Probe(ctx context.Context) error {
	if c.Retired() {
		return ErrSessionEnded
	}
	if c.routes == nil {
		return fmt.Errorf("%w: routes unavailable", ErrUnreachable)
	}
	return c.routes.probe(ctx)
}

func (t *routeTransport) probe(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.owner.lifetime != nil {
		if err := t.owner.lifetime.Err(); err != nil {
			return err
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(t.owner.lifetime, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}
	t.mu.Lock()
	hasAlts := len(t.alternatives) > 0
	if hasAlts {
		t.failed = true
		t.retryAt = time.Time{}
	}
	current := t.current
	t.mu.Unlock()
	t.owner.mu.Lock()
	backendID := t.owner.session.BackendID
	t.owner.mu.Unlock()
	if hasAlts {
		_, err := t.choose(ctx)
		if err != nil && ctx.Err() == nil && errors.Is(err, ErrUnreachable) && current.CertFingerprint != "" {
			// A TLS-pinned current route whose /healthz answers with a version
			// and empty backendId is this computer booting/migrating before its
			// store opens; clear failed so Manifest can return startup progress
			// without adopting an unverified alternative route, while reporting
			// ErrPeerStarting so callers do not mistake it for verified health.
			if errors.Is(t.verify(ctx, current, backendID), ErrPeerStarting) {
				t.mu.Lock()
				if t.current == current {
					t.failed = false
				}
				t.mu.Unlock()
				return ErrPeerStarting
			}
		}
		return err
	}
	if err := t.verify(ctx, current, backendID); err != nil {
		if errors.Is(err, ErrPeerStarting) {
			return ErrPeerStarting
		}
		return wrapUnreachable(err)
	}
	return nil
}

// invalidate makes the next request select a route again, at once: a repair
// just added an address worth preferring over whatever is current.
func (t *routeTransport) invalidate() {
	t.mu.Lock()
	t.failed, t.retryAt = true, time.Time{}
	t.mu.Unlock()
}

func (t *routeTransport) selectRoute(ctx context.Context, flight *routeSelection, candidates []*dialRoute, failed *dialRoute, revision uint64) {
	// A cancelled waiter cannot cancel another request's selection, while
	// route updates, client retirement, and owner lifetime cancel stale flights.
	// The probes still running once a route is chosen end with the flight.
	var probes workgroup.Group
	defer probes.Wait()
	defer flight.cancel()
	t.owner.mu.Lock()
	backendID, name := t.owner.session.BackendID, t.owner.session.DisplayName()
	t.owner.mu.Unlock()
	flight.route = firstVerifiedRoute(ctx, &probes, candidates, failed, func(ctx context.Context, route *dialRoute) error {
		return t.verify(ctx, route, backendID)
	})
	if flight.route == nil {
		if t.owner.lifetime != nil && t.owner.lifetime.Err() != nil {
			flight.err = t.owner.lifetime.Err()
		} else {
			flight.err = wrapUnreachable(errNoVerifiedRoute(name))
		}
	}
	t.mu.Lock()
	if t.revision != revision {
		flight.route, flight.err = nil, errors.New("deviceclient: computer routes changed while verifying; retry the connection")
	} else if flight.route != nil {
		old := t.current
		t.current, t.failed = flight.route, false
		if old != t.initial && !slices.Contains(t.alternatives, old) {
			closeIdleRoute(old)
		}
	} else {
		t.lastError, t.retryAt = flight.err, time.Now().Add(250*time.Millisecond)
	}
	t.mu.Unlock()
	if flight.route != nil {
		// Remember only this installation's route choice. Persistence failure
		// cannot turn a verified connection into a pairing refusal; the trusted
		// candidates were already saved when their manifest was accepted.
		_ = t.owner.sessionTransaction(ctx, func(path string, latest *Session) error {
			if latest.LastEndpoint == flight.route.Endpoint {
				return nil
			}
			latest.LastEndpoint = flight.route.Endpoint
			return writeSession(path, *latest)
		})
	}
	t.mu.Lock()
	if t.selecting == flight {
		t.selecting = nil
	}
	close(flight.done)
	t.mu.Unlock()
}

// firstVerifiedRoute probes every candidate at once on probes with verify and
// answers the first verified alternative immediately, leaving the other probes
// to end with ctx. `avoid` is the route that just failed a live request:
// verified, it becomes the fallback, answered once every other candidate has
// settled or routeFallbackGrace passes (whichever is first), so dead candidates
// hanging toward the deadline cannot starve the one route that works. Nil when
// none verifies, or the context ends first.
func firstVerifiedRoute(ctx context.Context, probes *workgroup.Group, candidates []*dialRoute, avoid *dialRoute, verify func(context.Context, *dialRoute) error) *dialRoute {
	results := make(chan *dialRoute, len(candidates))
	for _, candidate := range candidates {
		probes.Go(func() {
			if verify(ctx, candidate) != nil {
				results <- nil
			} else {
				results <- candidate
			}
		})
	}
	var fallback *dialRoute
	var grace <-chan time.Time
	for remaining := len(candidates); remaining > 0; remaining-- {
		select {
		case route := <-results:
			if route == nil {
				continue
			}
			if route != avoid {
				return route
			}
			fallback = route
			timer := time.NewTimer(routeFallbackGrace)
			defer timer.Stop()
			grace = timer.C
		case <-grace:
			return fallback
		case <-ctx.Done():
			return fallback
		}
	}
	return fallback
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// HealthInfo is the credential-free identity and wire protocol version
// reported by a verified GET /healthz response.
type HealthInfo struct {
	Version         string
	BackendID       string
	ProtocolVersion int
}

func (c *Client) recordHealth(info HealthInfo) {
	if info.BackendID == "" {
		return
	}
	c.mu.Lock()
	c.lastHealth = info
	c.hasHealth = true
	c.mu.Unlock()
}

// LastHealth returns the most recent verified /healthz response observed by
// this client, if any.
func (c *Client) LastHealth() (HealthInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastHealth, c.hasHealth
}

// ClearLastHealth discards any cached /healthz observation so a subsequent
// probe against a booting peer cannot re-seat stale health from before a
// restart.
func (c *Client) ClearLastHealth() {
	c.mu.Lock()
	c.lastHealth = HealthInfo{}
	c.hasHealth = false
	c.mu.Unlock()
}

func verifyComputerRoute(ctx context.Context, route *dialRoute, backendID string) (HealthInfo, error) {
	if backendID == "" {
		return HealthInfo{}, errors.New("computer identity is unavailable")
	}
	status, body, err := healthProbe(ctx, stepRouteProbe, &http.Client{Transport: route.transport, CheckRedirect: noRedirect}, route.Endpoint)
	if err != nil {
		return HealthInfo{}, err
	}
	if status != http.StatusOK {
		return HealthInfo{}, routeHTTPStatus(status)
	}
	return healthIdentity(body, backendID)
}

// healthProbe is the credential-free GET /healthz for route verification: TLS
// trust is verified on the way and the bounded body comes back with the status.
// step names the caller's purpose in a slow-step line.
func healthProbe(ctx context.Context, step string, client *http.Client, endpoint string) (status int, _ []byte, err error) {
	defer func(started time.Time) { logSlowHTTPStep(step, started, status, err) }(time.Now())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/healthz", nil)
	if err != nil {
		return 0, nil, err
	}
	response, err := client.Do(logging.TraceHTTPRequest(req, "device-health"))
	if err != nil {
		return 0, nil, err
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > maxResponseBytes {
		return 0, nil, errors.New("computer health response is too large")
	}
	return response.StatusCode, body, nil
}

var (
	// ErrPeerStarting reports that GET /healthz answered with a version and
	// empty backendId because the peer is still booting or migrating before
	// opening its store. The peer is reachable for startup progress, but its
	// identity and wire protocol are not yet verified.
	ErrPeerStarting      = errors.New("computer is starting")
	errDifferentComputer = errors.New("route belongs to a different computer")
)

// routeHTTPStatus is a health answer other than 200.
type routeHTTPStatus int

func (s routeHTTPStatus) Error() string {
	return fmt.Sprintf("computer health answered HTTP %d", int(s))
}

// healthIdentity checks that a health body names the paired computer and
// extracts its version and normalized wire protocol version.
func healthIdentity(body []byte, backendID string) (HealthInfo, error) {
	var health struct {
		Version         string `json:"version"`
		BackendID       string `json:"backendId"`
		ProtocolVersion int    `json:"protocolVersion"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return HealthInfo{}, err
	}
	if health.BackendID == "" && health.Version != "" {
		return HealthInfo{}, ErrPeerStarting
	}
	if health.BackendID != backendID {
		return HealthInfo{}, errDifferentComputer
	}
	proto := health.ProtocolVersion
	if proto <= 0 {
		proto = 1
	}
	return HealthInfo{
		Version:         health.Version,
		BackendID:       health.BackendID,
		ProtocolVersion: proto,
	}, nil
}

// ObserveBootstrap learns alternatives only from the authenticated, pinned
// manifest fetch. It preserves routes omitted by an older host.
func (c *Client) ObserveBootstrap(ctx context.Context, body []byte) error {
	var manifest struct {
		BackendID string                `json:"backendId"`
		Routes    []computerroute.Route `json:"routes"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return err
	}
	return c.ObserveComputerRoutes(ctx, manifest.BackendID, manifest.Routes)
}

// ObserveComputerRoutes accepts snapshots only from this client's authenticated
// bootstrap or hello, after the caller has verified the serving backend.
func (c *Client) ObserveComputerRoutes(ctx context.Context, backendID string, advertised []computerroute.Route) error {
	c.mu.Lock()
	expectedID := c.session.BackendID
	c.mu.Unlock()
	if backendID != expectedID {
		return errors.New("deviceclient: manifest belongs to a different computer")
	}
	if len(advertised) == 0 {
		return nil
	}
	var routes []computerroute.Route
	if err := c.sessionTransaction(ctx, func(path string, latest *Session) error {
		routes = computerroute.Merge(latest.Routes, advertised)
		if slices.Equal(routes, latest.Routes) {
			return nil
		}
		latest.Routes = routes
		return writeSession(path, *latest)
	}); err != nil {
		return err
	}
	c.routes.update(routes)
	return nil
}
