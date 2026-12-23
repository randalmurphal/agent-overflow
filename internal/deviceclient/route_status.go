package deviceclient

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"agent-overflow/internal/computerroute"
)

// RouteOutcome is the last credential-free health check of one route. The
// frontend's transport/computerRoutes.ts records the same vocabulary for the
// routes it selects itself.
type RouteOutcome string

const (
	// RouteNotChecked is a route no check has finished on since this
	// client was built.
	RouteNotChecked RouteOutcome = ""
	// RouteReachable verified both TLS trust and the backend identity.
	RouteReachable RouteOutcome = "ok"
	// RouteTimedOut had no answer before the check's deadline.
	RouteTimedOut RouteOutcome = "timeout"
	// RoutePinMismatch presented a certificate other than the pinned one.
	RoutePinMismatch RouteOutcome = "pin-mismatch"
	// RouteDifferentComputer answered as another backend.
	RouteDifferentComputer RouteOutcome = "different-computer"
	// RouteHTTPStatus answered health with a status other than 200.
	RouteHTTPStatus RouteOutcome = "http-status"
	// RouteStarting answered as a computer that has not opened its store.
	RouteStarting RouteOutcome = "starting"
	// RouteUnreachable is every other failure: refused, no route, DNS.
	RouteUnreachable RouteOutcome = "unreachable"
)

// RouteStatus is one known route of a paired computer as Settings shows it.
// Nothing in it is persisted: outcomes live as long as the client.
type RouteStatus struct {
	Endpoint string             `json:"endpoint"`
	Kind     computerroute.Kind `json:"kind"`
	// Original is the address the pairing was made at.
	Original bool `json:"original,omitempty"`
	// InUse is the address requests to this computer currently go to.
	InUse   bool         `json:"inUse,omitempty"`
	Outcome RouteOutcome `json:"outcome,omitempty"`
	// Detail is a short reason beside Outcome, such as the HTTP status or
	// the network error. It names no credential: health requests carry none.
	Detail      string `json:"detail,omitempty"`
	CheckedAtMs int64  `json:"checkedAtMs,omitempty"`
}

// maxRouteDetail bounds the network error text kept beside an outcome.
const maxRouteDetail = 160

// classifyRouteCheck names a health check's outcome. A cancelled check
// (the race ended, the caller left, the client retired) is not an outcome.
func classifyRouteCheck(err error) (outcome RouteOutcome, detail string, recorded bool) {
	var status routeHTTPStatus
	var netErr net.Error
	switch {
	case err == nil:
		return RouteReachable, "", true
	case errors.Is(err, context.Canceled):
		return RouteNotChecked, "", false
	case errors.Is(err, ErrCertificateMismatch):
		return RoutePinMismatch, "", true
	case errors.Is(err, errDifferentComputer):
		return RouteDifferentComputer, "", true
	case errors.Is(err, ErrPeerStarting):
		return RouteStarting, "", true
	case errors.As(err, &status):
		return RouteHTTPStatus, "HTTP " + strconv.Itoa(int(status)), true
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return RouteTimedOut, "", true
	}
	// The request URL is the credential-free health path; drop it so the
	// detail is the network's own reason.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	detail = err.Error()
	if len(detail) > maxRouteDetail {
		detail = detail[:maxRouteDetail] + "…"
	}
	return RouteUnreachable, detail, true
}

// verify is verifyComputerRoute recording the route's outcome and last verified health.
// Observing ErrPeerStarting clears any prior LastHealth so a booting/restarting
// peer cannot be classified from stale pre-restart health.
func (t *routeTransport) verify(ctx context.Context, route *dialRoute, backendID string) error {
	info, err := verifyComputerRoute(ctx, route, backendID)
	t.record(route.Route, err)
	if err == nil && info.BackendID != "" {
		t.owner.recordHealth(info)
	} else if errors.Is(err, ErrPeerStarting) {
		t.owner.ClearLastHealth()
	}
	return err
}

// record keeps a finished check of a route. One the route set dropped
// meanwhile goes with the next update's pruning.
func (t *routeTransport) record(route computerroute.Route, err error) {
	outcome, detail, recorded := classifyRouteCheck(err)
	if !recorded {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.outcomes == nil {
		t.outcomes = make(map[computerroute.Route]routeCheck)
	}
	t.outcomes[route] = routeCheck{outcome: outcome, detail: detail, at: time.Now()}
}

func (t *routeTransport) knownLocked(route computerroute.Route) bool {
	for _, held := range t.listLocked() {
		if held.Route == route {
			return true
		}
	}
	return false
}

// listLocked is every route this computer is reached at: the original
// pairing address first (an advertised trust update for its origin takes
// its place), then the alternatives in advertised order.
func (t *routeTransport) listLocked() []*dialRoute {
	original := t.initial
	for _, route := range t.alternatives {
		if route.Endpoint == t.initial.Endpoint {
			original = route
		}
	}
	list := append(make([]*dialRoute, 0, len(t.alternatives)+1), original)
	for _, route := range t.alternatives {
		if route != original {
			list = append(list, route)
		}
	}
	return list
}

func (t *routeTransport) statuses() []RouteStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	list := t.listLocked()
	out := make([]RouteStatus, 0, len(list))
	for _, route := range list {
		status := routeStatus(route.Route, t.initial.Endpoint)
		status.InUse = route.Endpoint == t.current.Endpoint
		if check, ok := t.outcomes[route.Route]; ok {
			status.Outcome, status.Detail, status.CheckedAtMs = check.outcome, check.detail, check.at.UnixMilli()
		}
		out = append(out, status)
	}
	return out
}

func routeStatus(route computerroute.Route, original string) RouteStatus {
	return RouteStatus{Endpoint: route.Endpoint, Kind: computerroute.KindOf(route.Endpoint), Original: route.Endpoint == original}
}

// RouteStatuses lists every known route of this computer with its last
// check and the one in use.
func (c *Client) RouteStatuses() []RouteStatus {
	if c.routes == nil {
		return SessionRouteStatuses(c.Session())
	}
	return c.routes.statuses()
}

// SessionRouteStatuses lists a stored session's routes for a computer no
// live client holds: none is in use and none has been checked.
func SessionRouteStatuses(s Session) []RouteStatus {
	original := computerroute.Route{Endpoint: s.Endpoint, CertFingerprint: s.CertFingerprint}
	if normalized, err := computerroute.Normalize(original); err == nil {
		original = normalized
	}
	routes := computerroute.Merge(nil, s.Routes)
	out := []RouteStatus{routeStatus(original, original.Endpoint)}
	for _, route := range routes {
		if route.Endpoint != original.Endpoint {
			out = append(out, routeStatus(route, original.Endpoint))
		}
	}
	return out
}

// CheckRoutes verifies every known route of this computer at once, without
// a credential, records each outcome and answers the routes. It never
// changes the route in use, the pairing or the saved routes: selection
// stays with the next request that needs it. Bounded by the route
// selection deadline; a route still unanswered then is timed out.
func (c *Client) CheckRoutes(ctx context.Context) ([]RouteStatus, error) {
	if c.Retired() {
		return nil, ErrSessionEnded
	}
	if c.routes == nil {
		return nil, ErrUnreachable
	}
	return c.routes.check(ctx)
}

func (t *routeTransport) check(ctx context.Context) ([]RouteStatus, error) {
	if t.owner.lifetime != nil {
		if err := t.owner.lifetime.Err(); err != nil {
			return nil, err
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(t.owner.lifetime, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}
	checkCtx, cancel := context.WithTimeout(ctx, routeProbeTimeout)
	defer cancel()
	t.mu.Lock()
	routes := t.listLocked()
	t.mu.Unlock()
	t.owner.mu.Lock()
	backendID := t.owner.session.BackendID
	t.owner.mu.Unlock()
	var wg sync.WaitGroup
	for _, route := range routes {
		wg.Go(func() {
			// Outcomes are recorded; the answer is the snapshot below.
			_ = t.verify(checkCtx, route, backendID)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return t.statuses(), nil
}
