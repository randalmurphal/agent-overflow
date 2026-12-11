package deviceclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/workgroup"
)

// SelectPairingRoute verifies trusted public destinations before any invitation
// token or device proof crosses the wire. Enrollment still makes exactly one
// redemption request; a lost response must never retry a potentially spent link.
// name is what the invitation calls the computer, for the error when none of
// its routes answers.
func SelectPairingRoute(ctx context.Context, backendID, name string, candidates []computerroute.Route, opts ...Option) (computerroute.Route, error) {
	if len(candidates) == 0 || len(candidates) > computerroute.MaxRoutes {
		return computerroute.Route{}, errors.New("deviceclient: pairing requires a bounded set of trusted computer routes")
	}
	routes := make([]*dialRoute, 0, len(candidates))
	for _, candidate := range candidates {
		route, err := computerroute.Normalize(candidate)
		if err != nil {
			return computerroute.Route{}, err
		}
		routes = append(routes, &dialRoute{Route: route, transport: NewPinnedTransport(route.CertFingerprint, opts...)})
	}
	// Deferred in reverse: cancel the probes still running, join them, then
	// close the connections they left idle.
	defer func() {
		for _, route := range routes {
			closeIdleRoute(route)
		}
	}()
	var probes workgroup.Group
	defer probes.Wait()
	ctx, cancel := context.WithTimeout(ctx, routeProbeTimeout)
	defer cancel()
	if route := firstVerifiedRoute(ctx, &probes, routes, nil, func(ctx context.Context, route *dialRoute) error {
		_, err := verifyComputerRoute(ctx, route, backendID)
		return err
	}); route != nil {
		return route.Route, nil
	}
	if err := ctx.Err(); err != nil {
		return computerroute.Route{}, err
	}
	return computerroute.Route{}, errNoVerifiedRoute(name)
}

// errNoVerifiedRoute names the computer none of whose verified routes
// answered. The words match the frontend's (transport/disconnectWording.ts
// noVerifiedRouteFor), so the two clients say the same thing.
func errNoVerifiedRoute(name string) error {
	if name = strings.Join(strings.Fields(name), " "); name == "" {
		name = "The computer"
	}
	return fmt.Errorf("deviceclient: %s did not answer at any verified address", name)
}
