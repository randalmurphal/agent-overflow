package attachedbackends

import (
	"context"
	"errors"
	"path/filepath"

	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/transport"
)

const MaxAgentComputers = 16

// AgentAccess is opt-in at the originating computer. Pairing a screen with a
// computer never implicitly gives its agents access to that computer.
func (m *Manager) AgentAccess() (map[string]bool, error) {
	access := map[string]bool{}
	_, err := atomicfile.ReadJSON(filepath.Join(m.dir, agentAccessFile), &access)
	if access == nil {
		access = map[string]bool{}
	}
	if err == nil {
		if len(access) > MaxAgentComputers {
			return nil, errors.New("too many enabled agent computers in the access configuration")
		}
		for id, enabled := range access {
			if !entityid.Valid(id) || !enabled {
				return nil, errors.New("invalid agent computer access configuration")
			}
		}
	}
	return access, err
}

// CallAgentPeer makes one authenticated RPC call using the carrier's
// EXISTING rotating credential owner. It neither retries mutations nor copies
// a frontend credential. Each call rechecks opt-in, identity, and protocol.
func (m *Manager) CallAgentPeer(ctx context.Context, id, method string, result any, params ...any) error {
	if !entityid.Valid(id) {
		return rpcclient.NotSentError{Err: errorsx.Public("remote_invalid_computer", "computer_id must be a computer UUID from remote_computers.", nil)}
	}
	// Refused before the pairing is looked at, so a method outside the
	// surface is named as that whatever the computer's state.
	if err := m.admitAgentCall(id, method); err != nil {
		return rpcclient.NotSentError{Err: err}
	}
	return m.callPeer(ctx, id, m.agentAdmission(id), method, result, params...)
}

// agentAdmission rechecks a call against the opt-in on the connection it
// goes out on, after any dial: the owner may turn the computer off while
// the connection opens, and a start must not follow that.
func (m *Manager) agentAdmission(id string) func(method string) error {
	return func(method string) error { return m.admitAgentCall(id, method) }
}

// HoldAgentPeer runs use with calls that share one connection to the
// computer, as the chunks of one artifact copy do (holdPeer). Every call is
// checked as CallAgentPeer checks its one.
func (m *Manager) HoldAgentPeer(ctx context.Context, id string, use func(PeerCall) error) error {
	if !entityid.Valid(id) {
		return rpcclient.NotSentError{Err: errorsx.Public("remote_invalid_computer", "computer_id must be a computer UUID from remote_computers.", nil)}
	}
	_, err := m.holdPeer(ctx, id, m.agentAdmission(id), func(call PeerCall) error {
		return use(func(ctx context.Context, method string, result any, params ...any) error {
			if err := m.admitAgentCall(id, method); err != nil {
				return rpcclient.NotSentError{Err: err}
			}
			return call(ctx, method, result, params...)
		})
	})
	return err
}

// admitAgentCall refuses a method outside the agent commands surface, and
// one that starts or lists work on a computer the owner has not enabled.
// What reads or ends a job already started stays reachable after the owner
// turns the computer off.
func (m *Manager) admitAgentCall(id, method string) error {
	started := false
	switch method {
	case "RemoteCommandStatus", "RemoteCommandCancel", "RemoteCommandReadLog", "RemoteCommandSearchLog", "RemoteCommandArtifact", "RemoteCommandLogArtifact":
		started = true
	case "RemoteCommandStart", "RemoteCommandProjects", "RemoteCommandEnvironment":
	default:
		return errors.New("this method is not available to agent commands")
	}
	access, err := m.AgentAccess()
	if err != nil {
		return err
	}
	if !access[id] && !started {
		return errorsx.Public("remote_access_disabled", "Agent commands are not enabled for this computer. Ask the user to enable the destination in Settings → Devices → Computers → Agent remote access on the originating computer.", nil)
	}
	return nil
}

// CheckAgentPeer proves the pairing, protocol, and command scope before an
// owner opts in. It runs no command and does not enable access on its own.
func (m *Manager) CheckAgentPeer(ctx context.Context, id string) error {
	return m.callPeer(ctx, id, nil, "RemoteCommandProjects", nil)
}

// threadPeerMethods is the whole surface agent thread tools reach on a
// paired computer. It is separate from the command allowlist because the
// two carry different authority: a thread call never runs a shell.
var threadPeerMethods = map[string]struct{}{
	"ThreadToolResolve": {}, "ThreadToolQuery": {}, "ThreadToolCall": {},
	"ThreadOwnerRecovery": {}, "ThreadOwnerChanges": {}, "ThreadToolRequestStatus": {}, "ThreadToolExportChunk": {}, "ThreadToolWatch": {},
}

// CallThreadPeer makes one authenticated RPC call for the agent thread
// tools, on the same rotating credential CallAgentPeer uses.
//
// There is no opt-in check: reach is pairing alone. Pairing a computer is
// the user saying these two computers are theirs, and the destination
// authorizes every call itself against the authenticated device
// (docs/specs/agent-thread-tools.md, "Reaching another computer"). The
// agent-commands opt-in exists because a remote command runs a shell;
// nothing here does.
func (m *Manager) CallThreadPeer(ctx context.Context, id, method string, result any, params ...any) error {
	_, err := m.ReadThreadPeer(ctx, id, method, result, params...)
	return err
}

// HoldThreadPeer runs use with calls that share one connection to the
// computer, as the chunks of one export copy do (holdPeer).
func (m *Manager) HoldThreadPeer(ctx context.Context, id string, use func(PeerCall) error) error {
	_, err := m.holdThreadPeer(ctx, id, use)
	return err
}

// holdThreadPeer is holdPeer for the thread tools' surface: a computer id and
// only the methods the tools reach.
func (m *Manager) holdThreadPeer(ctx context.Context, id string, use func(PeerCall) error) (PeerRead, error) {
	if !entityid.Valid(id) {
		return PeerRead{}, rpcclient.NotSentError{Err: errorsx.Public("thread_unreachable", "computer_id must be a computer UUID from thread_options.", nil)}
	}
	return m.holdPeer(ctx, id, nil, func(call PeerCall) error {
		return use(func(ctx context.Context, method string, result any, params ...any) error {
			if _, ok := threadPeerMethods[method]; !ok {
				return rpcclient.NotSentError{Err: errors.New("this method is not available to agent thread tools")}
			}
			return call(ctx, method, result, params...)
		})
	})
}

// PeerCall makes one call on a connection holdPeer holds.
type PeerCall func(ctx context.Context, method string, result any, params ...any) error

// Unanswered reports whether a PeerCall ended without an answer: its
// connection closed or went quiet, or the call's own context ended. The hold
// has dropped that connection, so a read sent again goes over a fresh one,
// pinged or dialed, or is refused unsent once the pairing has ended. A
// refusal the computer answered and a refusal about the pairing are not
// unanswered.
func Unanswered(err error) bool {
	var answered *rpcclient.Error
	if err == nil || errors.As(err, &answered) {
		return false
	}
	_, _, refused := errorsx.PublicDetails(err)
	return !refused
}

func (m *Manager) callPeer(ctx context.Context, id string, admit func(string) error, method string, result any, params ...any) error {
	_, err := m.holdPeer(ctx, id, admit, func(call PeerCall) error { return call(ctx, method, result, params...) })
	return err
}

// holdPeer is the shared body: load the carrier, then hand use a call that
// takes or opens a protocol-verified RPC (peerconns.go) and keeps it for the
// calls after. Those go out without the pool's ping, because the connection
// has just answered. A call that ends without an answer closes the connection,
// which may hold a reply nobody reads, and the next call takes or opens
// another. A connection still open when use returns goes back to the pool.
// use makes one call at a time.
//
// Every failure before a proven connection has the call is a
// rpcclient.NotSentError; from then on the RPC client says whether its frame
// was written. admit, when set, is asked once more for each call on the
// connection it is about to be written to, after any dial, and its refusal
// sends nothing.
func (m *Manager) holdPeer(ctx context.Context, id string, admit func(method string) error, use func(PeerCall) error) (read PeerRead, err error) {
	held, err := m.carrier(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return PeerRead{}, rpcclient.NotSentError{Err: err}
		}
		return PeerRead{}, rpcclient.NotSentError{Err: pairingRefusal(err)}
	}
	var rpc *rpcclient.Client
	defer func() {
		if rpc != nil {
			held.peers.put(rpc)
		}
	}()
	err = use(func(ctx context.Context, method string, result any, params ...any) error {
		// Once the carrier has left, a call is refused with its verdict
		// before it is sent. A call already in flight when it left fails on
		// its closed connection instead: the destination may have acted on
		// it, which a pairing refusal would deny.
		if verdict := held.peers.verdict(); verdict != nil {
			if rpc != nil {
				rpc.Close()
				rpc = nil
			}
			return rpcclient.NotSentError{Err: pairingRefusal(verdict)}
		}
		if rpc == nil {
			if rpc = held.peers.take(ctx); rpc == nil {
				opened, err := openPeerRPC(ctx, held)
				if err != nil {
					if verdict := held.peers.verdict(); verdict != nil {
						err = pairingRefusal(errors.Join(verdict, err))
					}
					return rpcclient.NotSentError{Err: err}
				}
				rpc = opened
			}
		}
		read = PeerRead{pool: &held.peers, disconnected: rpc.Done(), launch: rpc.LaunchID()}
		if expected, ok := ctx.Value(peerReadContextKey{}).(PeerRead); ok && (read.pool != expected.pool || read.launch != expected.launch) {
			return rpcclient.NotSentError{Err: errors.New("the peer connection changed before the call")}
		}
		if admit != nil {
			if err := admit(method); err != nil {
				return rpcclient.NotSentError{Err: err}
			}
		}
		err := rpc.Call(ctx, method, result, params...)
		var answered *rpcclient.Error
		if err != nil && !errors.As(err, &answered) {
			rpc.Close()
			rpc = nil
			return err
		}
		held.reached()
		return err
	})
	return read, err
}

// pairingRefusal maps why a pairing cannot carry a call, its carrier's
// lookup failing or the verdict the carrier left with, onto the agent
// surfaces' codes. It is raised only before a call is sent, so its caller
// marks it not sent.
func pairingRefusal(err error) error {
	switch {
	case errors.Is(err, errPairingEnded):
		return errorsx.Public("remote_pairing_expired", "The destination no longer accepts this pairing. Reconnect it in Settings → Devices → Computers.", err)
	case errors.Is(err, ErrPairingReplaced):
		return errorsx.Public("remote_pairing_replaced", "This computer was paired again while the call was on its way. Retry it.", err)
	case errors.Is(err, deviceclient.ErrNoSession):
		return errorsx.Public("remote_not_paired", "This computer is no longer paired. Reconnect it in Settings → Devices → Computers before retrying.", err)
	}
	return errorsx.Public("remote_pairing_unavailable", "The originating computer could not load this pairing. Check Settings → Devices → Computers and its local configuration file permissions before retrying.", err)
}

// openPeerRPC dials a new connection for callPeer and maps the refusals
// raised before any call is made onto the agent surfaces' codes.
func openPeerRPC(ctx context.Context, held *carrier) (*rpcclient.Client, error) {
	rpc, err := held.openRPC(ctx)
	if err != nil {
		if mismatch, ok := transport.AsProtocolMismatch(err); ok {
			return nil, errorsx.Public("protocol_mismatch", mismatch.Error(), mismatch)
		}
		switch {
		case errors.Is(err, deviceclient.ErrAwaitingConfirmation):
			return nil, errorsx.Public("remote_pairing_pending", "Pairing is waiting for approval. Confirm the matching verification number on the destination computer.", err)
		case errors.Is(err, deviceclient.ErrSessionEnded), errors.Is(err, deviceclient.ErrNoSession):
			return nil, errorsx.Public("remote_pairing_expired", "The destination no longer accepts this pairing. Reconnect it in Settings → Devices → Computers.", err)
		}
		return nil, err
	}
	return rpc, nil
}

// PeerRead identifies the carrier and peer launch that answered a call.
type PeerRead struct {
	pool         *peerConns
	disconnected <-chan struct{}
	launch       string
}

func (m *Manager) ReadThreadPeer(ctx context.Context, id, method string, result any, params ...any) (PeerRead, error) {
	return m.holdThreadPeer(ctx, id, func(call PeerCall) error { return call(ctx, method, result, params...) })
}

type peerReadContextKey struct{}

// Bind restricts follow-up calls to the carrier and launch that answered this read.
func (r PeerRead) Bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, peerReadContextKey{}, r)
}

// Validate checks the responding carrier and, when supplied, the expected launch.
// The owner serializes its commit with its peer invalidation observer. No owner
// code runs under the carrier lock.
func (r PeerRead) Validate(launch string) error {
	if r.pool == nil || (launch != "" && r.launch != launch) {
		return errors.New("the answer came from a different peer launch")
	}
	r.pool.mu.Lock()
	defer r.pool.mu.Unlock()
	if r.pool.ended != nil {
		return r.pool.ended
	}
	if r.pool.launch != r.launch {
		return errors.New("the peer restarted before its answer was recorded")
	}
	return nil
}

func (r PeerRead) Answered() bool { return r.pool != nil }

// Disconnected closes when the connection that supplied the observation ends.
func (r PeerRead) Disconnected() <-chan struct{} { return r.disconnected }
