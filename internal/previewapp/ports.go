package previewapp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"

	"agent-overflow/internal/devscan"
	"agent-overflow/internal/settings"
)

// AllowPort adds a port to the hand-named preview set and returns the whole
// set.
func (s *Service) AllowPort(ctx context.Context, port int) ([]int, error) {
	if err := s.refuseSelfHeldPort(ctx, port); err != nil {
		return nil, err
	}
	return s.setPorts(ctx, func(current []int) []int {
		if slices.Contains(current, port) {
			return current
		}
		return append(current, port)
	})
}

// DisallowPort removes a port from the hand-named preview set and returns
// the whole set. A port the scan attributed to a live thread stays in the
// list on its own account.
func (s *Service) DisallowPort(ctx context.Context, port int) ([]int, error) {
	return s.setPorts(ctx, func(current []int) []int {
		kept := make([]int, 0, len(current))
		for _, existing := range current {
			if existing != port {
				kept = append(kept, existing)
			}
		}
		return kept
	})
}

// refuseSelfHeldPort answers BEFORE the set is written, because a port this
// backend holds is one the gateway will never serve: storing it would
// persist a standing choice that can only ever come back as a row saying it
// cannot be kept.
//
// It scans, because the candidate being named is not in the set yet and so
// has no row on the published list. The scan is the same one the write does
// on its way out and the probe verdicts behind it are memoized, so the
// second pass costs the socket-table read and no dials. A scan that CANNOT
// run is not a refusal: the platform saying it cannot look is the same
// answer that leaves the gateway with nothing to bind either, and the fold
// in reconcileListeners still refuses the row on any machine that can look.
func (s *Service) refuseSelfHeldPort(ctx context.Context, port int) error {
	servers, err := s.Scan(ctx)
	if err != nil {
		return nil
	}
	self := os.Getpid()
	for _, row := range servers {
		if row.Port == port && row.PID == self {
			return errors.New(selfPortSentence(port))
		}
	}
	return nil
}

// setPorts applies one change to the persisted set and publishes a fresh
// list, so the screen that asked for the change sees its effect without
// waiting for a tick that may never come.
//
// The port is validated by settings.SetNetwork, which is the one write path
// for this key; a refusal is returned verbatim, naming the value.
func (s *Service) setPorts(ctx context.Context, change func([]int) []int) ([]int, error) {
	svc := s.deps.Settings()
	if svc == nil {
		return nil, fmt.Errorf("settings service unavailable")
	}
	stored := svc.Get().Network
	next := stored
	next.PreviewPorts = change(append([]int(nil), stored.PreviewPorts...))

	// The write announces itself through the settings service's change
	// observer, so every other attached screen converges without a second
	// announcement here.
	updated, err := svc.SetNetwork(next)
	if err != nil {
		return nil, err
	}

	// Best effort: the set is already persisted, and a scan that fails here
	// must not turn a successful write into a failed one. If the scan failed
	// transiently after ports were removed from previewPorts, retire those
	// explicitly disallowed ports from the gateway and cached list
	// immediately while preserving unrelated live previews.
	if _, scanErr := s.Scan(ctx); scanErr != nil {
		log.Printf("devscan: preview set updated but the list could not be refreshed: %v", scanErr)
		if !errors.Is(scanErr, devscan.ErrUnsupported) {
			if removed := removedPorts(stored.PreviewPorts, updated.Network.PreviewPorts); len(removed) > 0 {
				s.reconcileRemovedPorts(removed)
			}
		}
	}
	return portsOf(updated.Network), nil
}

// removedPorts returns ports present in before that are absent from after.
func removedPorts(before, after []int) map[int]struct{} {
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

// reconcileRemovedPorts applies an explicit DisallowPort removal against the
// cached list and the gateway when the follow-up scan failed transiently. It
// re-checks the current persisted previewPorts under scan so a concurrent
// AllowPort is never undone, and retires only the disallowed ports through
// gateway.RetirePorts so idle-released listeners are never reopened. Ports
// attributed to a live thread remain shared as attributed.
func (s *Service) reconcileRemovedPorts(removed map[int]struct{}) {
	if s.beforeReconcileRemoved != nil {
		s.beforeReconcileRemoved()
	}
	s.scan.Lock()
	defer s.scan.Unlock()
	if s.haltedErr() != nil {
		return
	}

	currentlyAllowed := make(map[int]struct{})
	for _, port := range s.network().PreviewPorts {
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

	s.mu.Lock()
	prior := append([]devscan.DevServer(nil), s.last...)
	s.mu.Unlock()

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

	s.mu.Lock()
	gateway := s.gateway
	s.mu.Unlock()
	if gateway != nil && len(retire) > 0 {
		gateway.RetirePorts(retire)
	}
	next = foldGatewayState(next, gateway)

	list := s.list(next)
	s.mu.Lock()
	s.last = slices.Clone(next)
	s.lastHost = list.PreviewHost
	s.published = true
	s.mu.Unlock()

	s.deps.Publish(list)
}

// portsOf answers with a non-nil slice, so a client that emptied the set
// receives `[]` rather than `null`.
func portsOf(n settings.NetworkSettings) []int {
	if n.PreviewPorts == nil {
		return []int{}
	}
	return n.PreviewPorts
}
