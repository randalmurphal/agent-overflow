package transport

import (
	"errors"
	"fmt"
)

// ProtocolCompatibility classifies a peer's wire protocol version against this
// build's own protocol version.
type ProtocolCompatibility string

const (
	// ProtocolCompatible means local and peer speak the same wire protocol.
	ProtocolCompatible ProtocolCompatibility = "compatible"
	// ProtocolPeerOutdated means the peer speaks an older protocol than local.
	ProtocolPeerOutdated ProtocolCompatibility = "peer-outdated"
	// ProtocolSelfOutdated means the peer speaks a newer protocol than local.
	ProtocolSelfOutdated ProtocolCompatibility = "self-outdated"
)

// NormalizeProtocolVersion maps an omitted or non-positive protocol version
// (such as a /healthz document from v0.0.19..v0.0.22) onto protocol 1.
func NormalizeProtocolVersion(v int) int {
	if v <= 0 {
		return 1
	}
	return v
}

// ClassifyProtocol compares a peer's wire protocol version against local.
func ClassifyProtocol(local, peer int) ProtocolCompatibility {
	l := NormalizeProtocolVersion(local)
	p := NormalizeProtocolVersion(peer)
	switch {
	case p < l:
		return ProtocolPeerOutdated
	case p > l:
		return ProtocolSelfOutdated
	default:
		return ProtocolCompatible
	}
}

// ProtocolMismatchError reports that a peer speaks a different wire protocol
// version. Callers treat it as a deterministic compatibility verdict: never
// retry it as a transient outage and never delete the pairing.
type ProtocolMismatchError struct {
	Compatibility ProtocolCompatibility
	LocalVersion  int
	PeerVersion   int
	PeerRelease   string
}

func (e *ProtocolMismatchError) Error() string {
	release := ""
	if e.PeerRelease != "" {
		release = " (" + e.PeerRelease + ")"
	}
	switch e.Compatibility {
	case ProtocolPeerOutdated:
		return fmt.Sprintf("the paired computer runs an older incompatible version of Agent Overflow%s; update Agent Overflow on that computer", release)
	case ProtocolSelfOutdated:
		return fmt.Sprintf("the paired computer runs a newer incompatible version of Agent Overflow%s; update Agent Overflow on this computer", release)
	case ProtocolCompatible:
		return fmt.Sprintf("wire protocol compatible (local %d, peer %d%s)", e.LocalVersion, e.PeerVersion, release)
	default:
		return fmt.Sprintf("wire protocol mismatch (local %d, peer %d%s)", e.LocalVersion, e.PeerVersion, release)
	}
}

// AsProtocolMismatch extracts a typed ProtocolMismatchError from err.
func AsProtocolMismatch(err error) (*ProtocolMismatchError, bool) {
	var target *ProtocolMismatchError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}
