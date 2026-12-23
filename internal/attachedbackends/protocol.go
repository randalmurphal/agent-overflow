package attachedbackends

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"agent-overflow/internal/transport"
)

// Backoff bounds for re-probing /healthz after a peer is classified as
// protocol-mismatched. Variables so tests can advance without sleeping.
var (
	protoProbeRetryMin = 5 * time.Second
	protoProbeRetryMax = 30 * time.Second
)

// SetLocalProtocolVersion overrides the wire protocol version this manager
// expects from paired peers. Zero keeps transport.ProtocolVersion. Only a
// harness boot or test calls this.
func (m *Manager) SetLocalProtocolVersion(v int) {
	m.mu.Lock()
	m.localProtocolVersion = v
	carriers := make([]*carrier, 0, len(m.carriers))
	for _, c := range m.carriers {
		c.reachMu.Lock()
		c.localProto = m.localProtocolLocked()
		c.peerProtoVerdict = ""
		c.protoProbeAt = time.Time{}
		c.protoProbeDelay = 0
		c.reachMu.Unlock()
		carriers = append(carriers, c)
	}
	m.mu.Unlock()
	for _, c := range carriers {
		c.client.ClearLastHealth()
		c.peers.dropIdle()
	}
}

func (m *Manager) localProtocolLocked() int {
	if m.localProtocolVersion > 0 {
		return m.localProtocolVersion
	}
	return transport.ProtocolVersion
}

// CheckPeerProtocol checks whether a paired computer speaks a compatible wire
// protocol, using its cached verdict or a credential-free /healthz probe.
// Returns nil when the computer is compatible or not paired here; returns
// *transport.ProtocolMismatchError when incompatible.
func (m *Manager) CheckPeerProtocol(ctx context.Context, id string) error {
	held, err := m.carrier(ctx, id)
	if err != nil {
		return nil
	}
	return held.checkProtocolBeforeDial(ctx)
}

// recordProtocol classifies peerVersion against this carrier's local protocol
// and updates the cached verdict. Compatible clears any prior mismatch;
// incompatible records the verdict and advances the re-probe backoff.
func (c *carrier) recordProtocol(peerVersion int, peerRelease string) *transport.ProtocolMismatchError {
	c.reachMu.Lock()
	defer c.reachMu.Unlock()
	local := c.localProto
	if local <= 0 {
		local = transport.ProtocolVersion
	}
	peer := transport.NormalizeProtocolVersion(peerVersion)
	compat := transport.ClassifyProtocol(local, peer)
	if compat == transport.ProtocolCompatible {
		c.peerProtoVerdict = transport.ProtocolCompatible
		c.peerProtoVersion = peer
		c.peerProtoRelease = peerRelease
		c.protoProbeAt = time.Time{}
		c.protoProbeDelay = 0
		return nil
	}
	c.peerProtoVerdict = compat
	c.peerProtoVersion = peer
	c.peerProtoRelease = peerRelease
	c.protoProbeAt = probeNow()
	if c.protoProbeDelay <= 0 {
		c.protoProbeDelay = protoProbeRetryMin
	} else {
		c.protoProbeDelay = min(c.protoProbeDelay*2, protoProbeRetryMax)
	}
	return &transport.ProtocolMismatchError{
		Compatibility: compat,
		LocalVersion:  local,
		PeerVersion:   peer,
		PeerRelease:   peerRelease,
	}
}

// recordHealthFromClient updates the carrier's protocol verdict from the
// client's last verified /healthz response, if any.
func (c *carrier) recordHealthFromClient() *transport.ProtocolMismatchError {
	info, ok := c.client.LastHealth()
	if !ok {
		return nil
	}
	return c.recordProtocol(info.ProtocolVersion, info.Version)
}

// invalidateProtocolVerdict forgets any cached compatibility verdict, resets
// the mismatch re-probe backoff, and clears the client's cached /healthz so a
// booting peer cannot re-seat stale health from before a restart.
func (c *carrier) invalidateProtocolVerdict() {
	c.reachMu.Lock()
	c.peerProtoVerdict = ""
	c.protoProbeAt = time.Time{}
	c.protoProbeDelay = 0
	c.reachMu.Unlock()
	c.client.ClearLastHealth()
}

// checkProtocolBeforeDial classifies a paired peer through /healthz before
// minting a ticket or dialing a WebSocket.
//
//   - Cached mismatch within backoff: returns *transport.ProtocolMismatchError
//     immediately with zero network traffic.
//   - Cached mismatch with elapsed backoff, or no protocol observed yet (and
//     not already marked unreachable): runs one credential-free /healthz probe.
//     If /healthz returns a verified identity with a mismatched protocol,
//     records the verdict and returns *transport.ProtocolMismatchError without
//     minting a ticket or dialing WS.
//   - Already classified compatible: returns nil with zero network traffic
//     until invalidated (CarryUpgrade, NotifyNetworkChange, or a new hello).
func (c *carrier) checkProtocolBeforeDial(ctx context.Context) error {
	c.reachMu.Lock()
	verdict := c.peerProtoVerdict
	local := c.localProto
	if local <= 0 {
		local = transport.ProtocolVersion
	}
	peerVer := c.peerProtoVersion
	peerRel := c.peerProtoRelease
	retryAfter := c.protoProbeAt.Add(c.protoProbeDelay)
	down := c.unreachable
	c.reachMu.Unlock()

	if verdict == transport.ProtocolCompatible {
		return nil
	}
	if verdict == transport.ProtocolPeerOutdated || verdict == transport.ProtocolSelfOutdated {
		if !c.protoProbeDue(retryAfter) {
			return &transport.ProtocolMismatchError{
				Compatibility: verdict,
				LocalVersion:  local,
				PeerVersion:   peerVer,
				PeerRelease:   peerRel,
			}
		}
		// Backoff elapsed: re-probe /healthz to see if the peer upgraded.
		// Any failure (including deviceclient.ErrPeerStarting) or absent
		// verified health keeps the mismatch verdict intact so a dial never
		// slips past ProtocolPeerOutdated / ProtocolSelfOutdated.
		if err := c.client.Probe(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Keep the mismatch verdict intact and advance the backoff window
			// so a down or starting mismatched peer does not spin /healthz.
			if mismatch := c.recordProtocol(peerVer, peerRel); mismatch != nil {
				return mismatch
			}
			return nil
		}
		info, ok := c.client.LastHealth()
		if !ok {
			if mismatch := c.recordProtocol(peerVer, peerRel); mismatch != nil {
				return mismatch
			}
			return nil
		}
		if mismatch := c.recordProtocol(info.ProtocolVersion, info.Version); mismatch != nil {
			return mismatch
		}
		return nil
	}

	// Verdict not yet recorded (or invalidated). While the carrier is already
	// marked unreachable, skip an extra pre-dial probe: the reachability loop
	// owns /healthz and records the peer's health upon recovery.
	if down {
		return nil
	}
	if info, ok := c.client.LastHealth(); ok {
		if mismatch := c.recordProtocol(info.ProtocolVersion, info.Version); mismatch != nil {
			return mismatch
		}
		return nil
	}
	if err := c.client.Probe(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Let the normal Ticket/WS path classify unreachable, starting, or
		// session-revoked errors, and still check hello.ProtocolVersion if
		// the peer has no /healthz route (e.g. a narrow test stub).
		return nil
	}
	if mismatch := c.recordHealthFromClient(); mismatch != nil {
		return mismatch
	}
	return nil
}

func (c *carrier) protoProbeDue(retryAfter time.Time) bool {
	return retryAfter.IsZero() || !probeNow().Before(retryAfter)
}

func writeProtocolMismatchHTTP(w http.ResponseWriter, mismatch *transport.ProtocolMismatchError) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}{
		Code:  "protocol_mismatch",
		Error: mismatch.Error(),
	})
}
