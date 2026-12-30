package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"agent-overflow/internal/logging"
	"agent-overflow/internal/workgroup"
)

// DefaultReadLimit caps a single server-to-client message size. A long thread's
// ListThreadSliceAround response is the worst-case shape — items.meta
// + payload metadata across a whole window can run into tens of
// MiB. 75 MiB is the headroom budget: large enough that real threads
// load without surprise, small enough to prevent a peer from exhausting
// host memory with a single oversized frame. The frontend
// MAX_FRAME_BYTES and Go RPC clients track this value 1:1. Anything larger
// than this still belongs on a separate paged endpoint, not over WS.
const DefaultReadLimit = 75 * 1024 * 1024

// DefaultInboundReadLimit caps a single client-to-server WS message size on
// the server socket. Legitimate client RPC payloads (such as VerifyEditDiffs
// batches up to 8 MiB raw or HighlightPatch up to 4 MiB raw, plus JSON
// escaping overhead) stay well within 16 MiB; attachments travel over HTTP
// upload routes rather than WS. Decoupling this from DefaultReadLimit prevents
// an authenticated client from forcing 75 MiB inbound allocations per frame.
const DefaultInboundReadLimit = 16 * 1024 * 1024

// DefaultMaxConcurrentRPCs caps how many RPC dispatches a single WS
// connection can have in flight at once. The bound prevents unbounded
// server goroutines from concurrent client requests. Sized for typical
// streaming UX (chat thread expansion can fire ~30 GetPayloadData in parallel).
const DefaultMaxConcurrentRPCs = 64

const (
	// defaultKeepaliveInterval is how often the per-connection keepalive
	// loop writes a client-visible {"type":"ping"} frame — full
	// rationale in docs/architecture/transport.md; the frontend
	// STALE_TRAFFIC_THRESHOLD_MS is 3× this cadence, keep them in
	// ratio. Config.KeepaliveInterval overrides (tests shrink it).
	defaultKeepaliveInterval = 10 * time.Second
	// Every keepalivePingEvery-th heartbeat tick additionally sends a
	// protocol-level ping and waits for the pong, detecting half-open
	// TCP (peer gone, no FIN — writes buffer silently) server-side.
	keepalivePingEvery = 3
	// defaultKeepalivePongTimeout bounds the pong wait. Generous vs the
	// ~ms loopback RTT: pong delivery needs the peer's read loop, and a
	// busy streaming client may lag. Config.KeepalivePongTimeout
	// overrides (tests shrink it).
	defaultKeepalivePongTimeout = 10 * time.Second
	// writeTimeout bounds every WS write. A half-open connection
	// accepts writes into a dead TCP window until the send buffer
	// fills, then blocks forever — holding writeMu and wedging the
	// event pump and the keepalive loop with it. On expiry
	// coder/websocket closes the connection (a frame can't be safely
	// abandoned mid-write), which is exactly the teardown that peer
	// needs. Sized for the largest legitimate frame (a tens-of-MiB
	// thread load) crossing a slow WAN link.
	writeTimeout = 30 * time.Second
	// defaultSessionRecheck is how often an established connection
	// re-asks whether the session it named is still live. A minute is far
	// below every access-token window this backend issues and far above
	// the per-RPC fast path's cost, so it bounds the outlier — an expiry
	// or an out-of-process revocation — without turning a quiet
	// connection into a polling one. Config.SessionRecheckInterval
	// overrides (tests shrink it).
	defaultSessionRecheck = time.Minute
	// defaultRemoteConnLifetime caps a non-loopback session-bearing
	// connection, forcing a periodic re-ticket
	// (docs/specs/remote-access.md §4). Long enough that a person working
	// through a day is not interrupted by it, short enough that a
	// connection cannot outlive several rotations of the credential that
	// opened it. Config.MaxRemoteConnLifetime overrides.
	defaultRemoteConnLifetime = 12 * time.Hour
	// defaultReplayBurst and defaultReplayRefill bound non-empty replay
	// requests per connection. A normal reconnect sends one replay frame;
	// this stops tight cursor=0 replay storms without affecting recovery.
	defaultReplayBurst  = 8
	defaultReplayRefill = time.Second
)

// Why a connection was torn down from this side. Recorded so the
// per-connection close line names the cause: every one of these cancels
// the connection context, which at the error alone is indistinguishable
// from a server shutdown — and that is exactly the moment somebody is
// checking whether a revocation took effect.
//
// A closed set of int32 constants rather than a bool per cause: the next
// cause is a constant and a case, not a fourth atomic that three call
// sites have to remember to read.
const (
	closeCauseNone int32 = iota
	// closeCauseRevoked is the live-session registry force-closing this
	// socket because its session was revoked.
	closeCauseRevoked
	// closeCauseSessionEnded is a liveness re-check finding the session no
	// longer live: expired, or revoked by something that is not this
	// process. Two re-checks set it, the periodic one and the single one
	// the handler runs right after joining the live-session registry.
	closeCauseSessionEnded
	// closeCauseLifetime is the connection reaching its own cap.
	closeCauseLifetime
	// closeCauseScopesUnreadable is the upgrade failing to read the named
	// session's grants. The alternative was a socket that streamed
	// nothing for its whole life; closing hands the client its ordinary
	// reconnect, which retries the read.
	closeCauseScopesUnreadable
)

// heartbeatFrame is the keepalive frame, encoded once from the same
// ServerFrame shape every other server frame uses so the wire string
// can never drift from frameTypePing.
var heartbeatFrame = func() []byte {
	buf, err := json.Marshal(ServerFrame{Type: frameTypePing})
	if err != nil {
		panic(fmt.Sprintf("transport: marshal heartbeat frame: %v", err))
	}
	return buf
}()

// connProfile captures per-connection transport policy, determined once
// at upgrade time from the peer's RemoteAddr. Immutable for the
// connection's lifetime. Compression is negotiated separately at
// upgrade time via websocket.AcceptOptions.
type connProfile struct {
	// isLoopback records whether the TCP peer is on a loopback interface,
	// preserved for connection logging and compression policy.
	isLoopback bool
	// hostPresent records whether the admitted connection represents the local
	// host (a loopback peer naming no session or a loopback-only local channel
	// session). Never true for a paired device session, even behind a same-host
	// reverse proxy on loopback.
	hostPresent bool
	// personalDesktop is true for the local host page/launcher channel and for
	// paired personal desktop or browser sessions owned by the host's owner
	// (including own-device desktop peer notification feeds). Phones, CLIs,
	// shared/guest invitations, and non-owner sessions are always false so
	// they can never hold or suppress the owner's phone pushes.
	personalDesktop bool
	// remoteAddr is the peer's kernel-reported address, carried for the
	// per-connection close log so concurrent clients' lines correlate.
	remoteAddr string
	// client is the screen on the other end, declared on the upgrade URL.
	// Zero when the client declared nothing, which is normal.
	client ClientIdentity
	// sessionID is the durable session this connection presented, resolved
	// before the upgrade by SessionAuthority.Resolve. Empty means the
	// connection names no session — every connection today, and still the
	// ordinary case for the local webview afterwards — and such a
	// connection is not tracked by the live-session registry.
	sessionID string
	// hostWindow records whether the peer is the host's own window
	// (Server.hostWindow).
	hostWindow bool
	// requestHost is the normalized host label from the upgrade request
	// (Origin host when present, else r.Host).
	requestHost string
	// requestOrigin is the normalized WebAuthn origin (scheme://host[:port])
	// captured from the upgrade request.
	requestOrigin string
}

// connSettings carries the server-config knobs runConnHandler needs.
// Zero values take the package defaults.
type connSettings struct {
	// acceptStarted is when the upgrade request reached handleWS. The
	// ws_accept slow step runs from it to the hello written.
	acceptStarted time.Time

	readLimit         int64
	maxConcurrentRPCs int
	keepaliveInterval time.Duration
	pongTimeout       time.Duration
	watermarkInterval time.Duration
	coalesceWindow    time.Duration
	// sessionConns is the server's live-session registry, or nil when the
	// handler runs outside one (unit tests). A connection naming a session
	// registers itself here so a revocation can reach it.
	sessionConns *SessionConns
	sessions     SessionAuthority
	// stepUpProof spends a step-up token an RPC presented, or nil when
	// nothing can answer — in which case host presence is the only proof,
	// which is the behavior before passkeys. See Config.StepUpProof.
	stepUpProof func(sessionID, token string) bool
	// rpcBeforeReady refuses a method the backend cannot serve before
	// its App has started. Nil admits every method (unit tests).
	rpcBeforeReady func(method string) *FrameError

	// sessionRecheck and maxLifetime are Config.SessionRecheckInterval
	// and Config.MaxRemoteConnLifetime, unresolved: zero takes the
	// package default, negative disables.
	sessionRecheck time.Duration
	maxLifetime    time.Duration
	// hello is the frame written before any other traffic. Populated per
	// connection rather than once at boot because ServerTimeMs is the
	// clock at accept time — a value cached at startup would be a
	// confidently wrong answer to the one question the field exists to
	// settle.
	hello helloFrame
}

// connHandler owns one upgraded WebSocket. It pumps client frames into
// the dispatcher and event subscriber back into the wire. Each handler
// runs to completion when the WS closes; the parent server waits via
// the WaitGroup so a graceful Shutdown can drain in-flight responses.
type connHandler struct {
	ws         *websocket.Conn
	dispatcher *Dispatcher
	bus        *EventBus
	sub        *Subscriber

	profile connProfile

	// rpcSem caps concurrent in-flight handleRPC goroutines per conn.
	// Acquired before `go handleRPC`, released in the goroutine's defer.
	rpcSem chan struct{}

	// rpcWG tracks in-flight RPC goroutines; loops tracks the pump,
	// keepalive and session watchdog. Teardown joins both after cancelling
	// the connection context and before running connection cleanups.
	rpcWG workgroup.Group
	loops workgroup.Group

	// writeMu serialises writes to the WS. Both the request handler
	// goroutines and the event-pump goroutine share the connection;
	// concurrent writes corrupt the frame stream.
	writeMu sync.Mutex

	// keepaliveInterval / pongTimeout / watermarkInterval / coalesceWindow
	// are the resolved timing knobs (connSettings with defaults applied).
	keepaliveInterval time.Duration
	pongTimeout       time.Duration
	watermarkInterval time.Duration
	coalesceWindow    time.Duration

	// replies carries RPC replies to the pump, which writes each one after
	// every event already queued for this connection (writeReply).
	// pumpDone closes when the pump returns; a reply then goes straight to
	// the socket, since nothing is left to order it behind.
	replies  chan replyWrite
	pumpDone chan struct{}

	sessions SessionAuthority
	cancel   context.CancelFunc
	// lifetime is the server's context, which a call not bound to its
	// caller runs on (callcontext.go).
	lifetime       context.Context
	sessionRecheck time.Duration
	maxLifetime    time.Duration

	// stepUpProof spends a step-up token presented on one RPC. Nil leaves
	// host presence as the only step-up proof.
	stepUpProof func(sessionID, token string) bool
	// rpcBeforeReady is connSettings.rpcBeforeReady.
	rpcBeforeReady func(method string) *FrameError

	// eventScopes is the grant half of this connection's event filter,
	// resolved once at upgrade (see connEventScopes).
	eventScopes eventScopeFilter

	// leaseBackground is this connection's lease (lease.go), written by
	// the read loop and read by the pump — two goroutines, so the VALUE is
	// an atomic rather than a field. It is authoritative; leaseWake only
	// says "re-read me".
	leaseBackground atomic.Bool
	// leaseWake nudges the pump, which otherwise parks in select and would
	// not learn about a resume until the next event arrived — exactly the
	// wrong moment, since resuming must FLUSH what the window is holding.
	//
	// Buffered by one and sent to non-blockingly, so a read loop never
	// waits on a pump that is mid-write. Dropping a nudge is safe because
	// the store happens BEFORE the send: a send that finds a token already
	// queued is a send whose value the pending token will deliver anyway.
	leaseWake chan struct{}

	// inRead is true exactly while the read loop sits in ws.Read.
	// coder/websocket only surfaces pongs from inside Read, so a
	// missing pong while the reader is off processing a frame
	// (streaming a replay, waiting on rpcSem) says nothing about the
	// peer — the keepalive loop skips its teardown verdict then.
	inRead atomic.Bool
	// closeCause is set by whichever server-side teardown ran before it
	// cancels the connection, so the close line names the cause rather
	// than reporting the context cancel as a server shutdown. One store
	// per teardown, one load per connection close.
	closeCause atomic.Int32
	// lastReadAt (unix nanos) is stamped after each successful Read.
	// Second guard for the same race: a reader that re-entered Read
	// moments ago may not have had time to surface a pong yet.
	lastReadAt atomic.Int64
	// Per-connection replay token bucket, touched only on readLoop.
	replayBurst  int
	replayRefill time.Duration
	replayTokens float64
	replayLastAt time.Time
}

// runConnHandler runs the per-connection lifecycle until the client
// disconnects or ctx is cancelled. Blocks until done.
//
// profile is captured at upgrade time and carries per-connection
// transport policy. profile.isLoopback is forwarded to every dispatcher
// resolution (host-tooling receivers) and seeds the per-call CallerProof
// the scope gate judges step-up on.
func runConnHandler(ctx context.Context, ws *websocket.Conn, d *Dispatcher, bus *EventBus, settings connSettings, profile connProfile) {
	if settings.readLimit <= 0 {
		settings.readLimit = DefaultInboundReadLimit
	}
	if settings.maxConcurrentRPCs <= 0 {
		settings.maxConcurrentRPCs = DefaultMaxConcurrentRPCs
	}
	if settings.keepaliveInterval <= 0 {
		settings.keepaliveInterval = defaultKeepaliveInterval
	}
	if settings.pongTimeout <= 0 {
		settings.pongTimeout = defaultKeepalivePongTimeout
	}
	if settings.watermarkInterval <= 0 {
		settings.watermarkInterval = WatermarkEvery
	}
	if settings.coalesceWindow <= 0 {
		settings.coalesceWindow = DefaultCoalesceWindow
	}
	ws.SetReadLimit(settings.readLimit)

	// Derive admitted host locality and event grants BEFORE subscribing so
	// the subscriber is published to the EventBus with its initial origin and
	// scope filters already armed under the same lock that captures the
	// replay baseline. A refusal is acted on below, once the socket has
	// joined the registry.
	var eventScopes eventScopeFilter
	var scopeRefusal string
	profile, eventScopes, scopeRefusal = connSessionInit(settings, profile)
	sub, replayBaseline := bus.SubscribeWithReplayBaselineFiltered(profile.hostPresent, eventScopes)
	sub.SetPersonalDesktop(profile.personalDesktop)
	h := &connHandler{
		ws:                ws,
		dispatcher:        d,
		bus:               bus,
		sub:               sub,
		profile:           profile,
		rpcSem:            make(chan struct{}, settings.maxConcurrentRPCs),
		keepaliveInterval: settings.keepaliveInterval,
		pongTimeout:       settings.pongTimeout,
		watermarkInterval: settings.watermarkInterval,
		coalesceWindow:    settings.coalesceWindow,
		replies:           make(chan replyWrite),
		pumpDone:          make(chan struct{}),
		sessions:          settings.sessions,
		sessionRecheck:    settings.sessionRecheck,
		maxLifetime:       settings.maxLifetime,
		stepUpProof:       settings.stepUpProof,
		rpcBeforeReady:    settings.rpcBeforeReady,
		eventScopes:       eventScopes,
		leaseWake:         make(chan struct{}, 1),
		lifetime:          ctx,
		replayBurst:       defaultReplayBurst,
		replayRefill:      defaultReplayRefill,
		replayTokens:      defaultReplayBurst,
		replayLastAt:      time.Now(),
	}
	h.lastReadAt.Store(time.Now().UnixNano())

	connCtx, cancel := context.WithCancel(ctx)
	h.cancel = cancel

	// Per-connection scratch space. Handlers (e.g. GitStatusSubscribe)
	// register cleanup callbacks here so a dropped WS releases their
	// long-lived server-side resources without waiting for the App to
	// shut down. Cleanups run in LIFO order once the connection's calls
	// and loops have returned.
	//
	// The principal carries BOTH halves of "who is this": the session the
	// upgrade admitted and the screen that declared itself on the URL.
	// Handlers that scope durable state read the session first and fall
	// back to the screen, which is why neither may be dropped here.
	connCtx, state := WithConnState(connCtx, ConnPrincipal{
		Client:        profile.client,
		SessionID:     profile.sessionID,
		HostWindow:    profile.hostWindow,
		RequestHost:   profile.requestHost,
		RequestOrigin: profile.requestOrigin,
	})
	// Teardown, in order: stop event delivery and cancel every call the
	// moment the caller is gone, join the calls and loops so nothing still
	// uses a connection resource, then release those resources.
	defer func() {
		h.sub.Close()
		cancel()
		h.rpcWG.Wait()
		h.loops.Wait()
		state.RunCleanups()
	}()

	// A connection carrying a durable session joins the live-session
	// registry, so revoking that session force-closes this socket instead
	// of leaving it streaming under a credential the database says is
	// dead. Deregistration rides the SAME cleanup pass every other
	// per-connection resource uses, rather than a parallel teardown that
	// could disagree with it about when this connection ended.
	detach := settings.sessionConns.attach(profile.sessionID, h.closeForRevocation(cancel))
	if _, err := state.Bind("live-session-registry", detach); err != nil {
		// The connection was already closing when we got here. Nothing
		// will run the cleanup list again, so undo the attach ourselves.
		detach()
	}

	// The attach closes a window rather than opening one. The upgrade read
	// this session's liveness BEFORE the socket joined the registry, so a
	// revocation landing in between iterated a registry this connection
	// was not in yet and reached nothing: CloseSession returned having
	// closed every socket except the one that was still arriving. Asking
	// once more, now that a CloseSession would find us, is what makes a
	// revocation mean closed instead of closed whenever watchSession next
	// ticks. At that cadence the local page's connection is 60 seconds of
	// streaming under a credential the database already ended.
	//
	// Ordered after the attach for the same reason: re-checking before it
	// would leave the identical window one instruction narrower.
	if profile.sessionID != "" && h.checkSession().Refusal != "" {
		log.Printf("transport: ws %s session %s ended during the upgrade; closing",
			profile.remoteAddr, profile.sessionID)
		h.closeWithCause(closeCauseSessionEnded, cancel)()
		return
	}
	// The grant read refused — the session ended between the upgrade's
	// liveness check and here, or the store could not answer. Either way
	// the filter armed above admits nothing, and a socket kept open on it
	// would look connected while delivering no event for its whole life.
	// Close instead: a client's reconnect re-reads the grants, and a
	// session that really ended is refused at the next upgrade.
	if scopeRefusal != "" {
		logging.LogSlowStep(slowStepComponent, stepWSAccept, settings.acceptStarted, "error")
		log.Printf("transport: ws %s session %s grants unreadable at upgrade (%s); closing",
			profile.remoteAddr, profile.sessionID, scopeRefusal)
		h.closeWithCause(closeCauseScopesUnreadable, cancel)()
		return
	}

	// Hello first, synchronously, before the pump and keepalive
	// goroutines exist. Ordering is the contract: a client that reads
	// hello as the first frame can seed its compatibility state before
	// the first event or RPC answer lands, and does not need a
	// "have I been told yet" branch on every other frame. Racing it
	// against the pump would make the guarantee probabilistic.
	//
	// A failed write means the peer is already gone. Nothing to recover:
	// return and let the deferred teardown run, rather than serving a
	// connection whose first frame never arrived.
	// Sequence metadata has the same audience and grant boundary as events.
	for channel := range replayBaseline {
		if !h.eventVisible(channel) {
			delete(replayBaseline, channel)
		}
	}
	hello := settings.hello
	hello.ReplayBaseline = replayBaseline
	err := h.writeHello(connCtx, hello)
	logging.LogSlowStep(slowStepComponent, stepWSAccept, settings.acceptStarted, logging.ErrorOutcome(err))
	if err != nil {
		log.Printf("transport: ws %s hello write failed: %s", profile.remoteAddr, closeReason(err))
		return
	}

	// Event pump: deliver every event the bus produces to the wire.
	// Lives on its own goroutine so a slow read doesn't backpressure
	// the publisher (the EventBus already drops on full subscriber
	// channels).
	h.loops.Go(func() { h.pumpEvents(connCtx) })

	// Keepalive: heartbeat frames + periodic protocol pings. Exits on
	// ctx cancel or the first failed write/pong (the read loop owns
	// teardown; on pong timeout the keepalive closes the conn itself
	// to unblock it).
	h.loops.Go(func() { h.keepalive(connCtx) })

	// Session watchdog: the interval re-check and the lifetime cap. Only
	// for a connection that named a session — one that named none has
	// nothing to re-validate and no credential to force back through the
	// ticket route.
	if profile.sessionID != "" {
		h.loops.Go(func() { h.watchSession(connCtx, cancel) })
	}

	started := time.Now()
	log.Printf("transport: ws %s connected (loopback=%t device=%q page=%q)",
		profile.remoteAddr, profile.isLoopback, profile.client.DeviceID, profile.client.ConnectionID)
	readErr := h.readLoop(connCtx)
	// One line per connection lifetime, graceful closes included — the
	// close signature (status vs raw error) is what distinguishes a
	// client navigation from a relay teardown or a network drop after
	// the fact, and suppressing graceful closes made the 2026-07-28
	// relay-flap diagnosis needlessly indirect.
	log.Printf("transport: ws %s closed after %s (loopback=%t device=%q page=%q): %s",
		profile.remoteAddr, time.Since(started).Round(time.Millisecond),
		profile.isLoopback, profile.client.DeviceID, profile.client.ConnectionID, h.closeReason(readErr))
}

// keepalive runs the per-connection heartbeat loop. Every tick writes
// the client-visible ping frame; every keepalivePingEvery-th tick also
// round-trips a protocol ping. A failed heartbeat write means the conn
// is already closed/closing — the read loop is handling teardown, so
// just exit. A pong timeout means the conn is half-open (writes still
// buffering into a dead TCP window): close it so the read loop exits
// and the client's reconnect takes over.
func (h *connHandler) keepalive(ctx context.Context) {
	ticker := time.NewTicker(h.keepaliveInterval)
	defer ticker.Stop()
	for tick := 1; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := h.writeRaw(ctx, heartbeatFrame); err != nil {
			// Conn already closed/closing (or the write bound tore it
			// down) — the read loop owns teardown.
			return
		}
		if tick%keepalivePingEvery != 0 {
			continue
		}
		pingCtx, cancel := context.WithTimeout(ctx, h.pongTimeout)
		pingErr := h.ws.Ping(pingCtx)
		cancel()
		if pingErr == nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		// A missing pong only convicts the peer when our own read loop
		// was in a position to surface one: pongs are processed inside
		// ws.Read, so a reader that is off processing a frame (or only
		// just returned to Read) leaves the pong undelivered on a
		// perfectly live connection. Skip the verdict and re-judge on a
		// later tick — a genuinely dead conn keeps the reader parked in
		// Read with an old lastReadAt.
		if !h.inRead.Load() || time.Since(time.Unix(0, h.lastReadAt.Load())) < h.pongTimeout {
			continue
		}
		if errors.Is(pingErr, context.DeadlineExceeded) {
			log.Printf("transport: keepalive: no pong within %s; closing connection", h.pongTimeout)
		} else if !isClosedError(pingErr) {
			log.Printf("transport: keepalive: ping failed: %v", pingErr)
		}
		_ = h.ws.CloseNow()
		return
	}
}

// closeForRevocation builds the teardown the live-session registry calls
// when this connection's session is revoked.
//
// Three steps, and the order is why it is not just ws.Close:
//
//  1. Close the event subscriber. The bus stops delivering to this
//     connection immediately, which is what makes "stops their event
//     streams synchronously" true at the moment CloseSession returns
//     rather than whenever the read loop happens to notice.
//  2. Cancel the connection context, stopping the pump and the keepalive.
//  3. CloseNow the socket, which unblocks the reader parked in ws.Read so
//     the ordinary teardown path runs and the cleanups fire.
//
// Every step is idempotent, because this races the connection's own
// close: Subscriber.close is a compare-and-swap, context cancel is
// idempotent by definition, and CloseNow on a closed connection is a
// no-op error nobody reads.
func (h *connHandler) closeForRevocation(cancel context.CancelFunc) func() {
	return h.closeWithCause(closeCauseRevoked, cancel)
}

// closeWithCause is the one server-side teardown. Records why, stops event
// delivery, cancels the connection context, and closes the socket — in
// that order, because a close that raced ahead of the subscriber shutdown
// would let the pump write into a dead connection.
func (h *connHandler) closeWithCause(cause int32, cancel context.CancelFunc) func() {
	return func() {
		h.closeCause.CompareAndSwap(closeCauseNone, cause)
		h.sub.Close()
		cancel()
		_ = h.ws.CloseNow()
	}
}

// resolveWatchWindows turns the two configured knobs into the two windows
// watchSession actually runs, applying every default and every exemption
// in one place.
//
// Zero takes the package default and negative disables, for both. Two
// further rules:
//
//   - no re-check without something to ask. A nil hook is the state before
//     any client presents a session, and a timer that could only ever
//     answer "still live" is a timer nobody needs.
//   - loopback connections are exempt from the LIFETIME cap. It exists so
//     a credential that travels a network is re-presented periodically;
//     the local page's credential is replaced at boot and travels none, so
//     capping it would cost the webview a visible reconnect and buy
//     nothing. The re-check still applies to local session revocation.
func resolveWatchWindows(recheck, lifetime time.Duration, isLoopback, canCheck bool) (time.Duration, time.Duration) {
	if recheck == 0 {
		recheck = defaultSessionRecheck
	}
	if !canCheck || recheck < 0 {
		recheck = 0
	}
	if lifetime == 0 {
		lifetime = defaultRemoteConnLifetime
	}
	if isLoopback || lifetime < 0 {
		lifetime = 0
	}
	return recheck, lifetime
}

// closeReason renders readLoop's terminal error (always non-nil — the
// loop only exits by returning a Read error) for the per-connection
// close log line. WS-level close statuses (1000 normal, 1001 going
// away, 1005 no-status/clean FIN, 1006 abnormal) are surfaced as their
// code — 1005 with no close frame is the signature of an intermediary
// (e.g. the WSL2 localhost relay) tearing the connection down, which a
// raw error string would obscure. The raw-error fallback is quoted and
// clamped: it can carry peer-influenced text.
func closeReason(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "server shutdown"
	}
	if status := websocket.CloseStatus(err); status != -1 {
		return fmt.Sprintf("close status %d", status)
	}
	return fmt.Sprintf("%.200q", err.Error())
}

// closeReason is closeReason plus the one thing the error cannot carry:
// a revoked connection is torn down by cancelling its context, which is
// indistinguishable from a server shutdown at the error alone. Reporting
// both the same way would make a revocation invisible in the log exactly
// when somebody is checking whether one took effect.
func (h *connHandler) closeReason(err error) string {
	switch h.closeCause.Load() {
	case closeCauseRevoked:
		return "session revoked"
	case closeCauseSessionEnded:
		return "session no longer live"
	case closeCauseLifetime:
		return "connection lifetime reached"
	case closeCauseScopesUnreadable:
		return "session grants unreadable"
	}
	return closeReason(err)
}

// readLoop processes inbound frames until the client closes or an
// unrecoverable error occurs, returning the terminal read error for
// the caller's per-connection close line (which replaces the old
// abnormal-only inline logging). RPC responses are dispatched on a
// bounded worker pool; replay frames pull from the bus and stream
// missed events synchronously before the live pump resumes.
func (h *connHandler) readLoop(ctx context.Context) error {
	for {
		h.inRead.Store(true)
		mt, data, err := h.ws.Read(ctx)
		h.inRead.Store(false)
		if err != nil {
			return err
		}
		h.lastReadAt.Store(time.Now().UnixNano())
		if mt != websocket.MessageText {
			h.writeError(ctx, "", &FrameError{
				Code:    ErrCodeBadParams,
				Message: "binary frames not supported",
			})
			continue
		}

		var frame ClientFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			h.writeError(ctx, "", &FrameError{
				Code:    ErrCodeBadParams,
				Message: "malformed frame",
			})
			continue
		}

		switch frame.Type {
		case frameTypePing:
			if err := h.handlePing(ctx, frame); err != nil {
				return err
			}
		case frameTypeRPC:
			h.dispatchRPC(ctx, frame)
		case frameTypeReplay:
			h.handleReplay(ctx, frame)
		case frameTypeSubscribe:
			h.handleSubscribe(ctx, frame)
		case frameTypeWatch:
			h.handleWatch(ctx, frame)
		case frameTypeLease:
			h.handleLease(ctx, frame)
		case frameTypePresence:
			h.handlePresence(ctx, frame)
		default:
			h.writeError(ctx, frame.ID, &FrameError{
				Code:    ErrCodeBadParams,
				Message: "unknown frame type",
			})
		}
	}
}

func (h *connHandler) handleSubscribe(ctx context.Context, frame ClientFrame) {
	if len(frame.Channels) == 0 || len(frame.Channels) > MaxSubscribeChannels {
		h.writeError(ctx, frame.ID, &FrameError{Code: ErrCodeBadParams, Message: "invalid event subscription"})
		return
	}
	for _, channel := range frame.Channels {
		if channel == "" || len(channel) > 256 {
			h.writeError(ctx, frame.ID, &FrameError{Code: ErrCodeBadParams, Message: "invalid event subscription"})
			return
		}
	}
	h.sub.SetChannels(frame.Channels)
}

// handleWatch narrows this connection's EntityFiltered channels to the
// entities the frame names (event_entity.go). The set is ABSOLUTE and
// idempotent: each frame replaces the last, and re-sending the same one
// changes nothing.
//
// An EMPTY array is legal and is not the same as never sending one — it
// means "watching nothing", which is a client with no panes open, and it is
// the whole point of accepting the frame at all. That is why the length
// check here is one-sided where handleSubscribe's is not: an empty
// SUBSCRIBE would be a connection asking for no channels, which no client
// wants and which a serialization bug produces by accident, so that one
// refuses it.
//
// Like SetChannels, this is a ONE-WAY LATCH out of wildcard — nothing
// restores the unfiltered state, and a client that wants it back reconnects.
// The alternative (a sentinel meaning "everything") would put a wildcard
// spelling on the wire that a client could send by accident.
//
// The scope set rides the same frame and the same rules: pairs bounded by
// MaxWatchScopes and whole-scope threads by MaxWatchThreads, each id
// bounded like a thread id, and any bad member refuses the whole frame
// with the previous sets left standing. An absent scope set is the one
// exception to "absent equals empty" (frame.go ClientFrame.Scopes).
func (h *connHandler) handleWatch(ctx context.Context, frame ClientFrame) {
	if !validWatch(frame.Threads, frame.Scopes, frame.ScopeThreads) {
		h.writeError(ctx, frame.ID, &FrameError{Code: ErrCodeBadParams, Message: "invalid entity watch"})
		return
	}
	h.sub.SetWatch(frame.Threads, frame.Scopes, frame.ScopeThreads)
}

// validWatch applies the watch frame's bounds: set sizes, and every id
// non-empty and at most MaxWatchThreadIDBytes.
func validWatch(threads []string, scopes []WatchScope, scopeThreads []string) bool {
	if len(threads) > MaxWatchThreads || len(scopes) > MaxWatchScopes || len(scopeThreads) > MaxWatchThreads {
		return false
	}
	for _, entityID := range threads {
		if !validWatchID(entityID) {
			return false
		}
	}
	for _, threadID := range scopeThreads {
		if !validWatchID(threadID) {
			return false
		}
	}
	for _, scope := range scopes {
		if !validWatchID(scope.ThreadID) || !validWatchID(scope.ScopeRootID) {
			return false
		}
	}
	return true
}

func validWatchID(id string) bool {
	return id != "" && len(id) <= MaxWatchThreadIDBytes
}

// handleLease records whether this connection's CLIENT is in the foreground
// (lease.go). Idempotent, and not a latch: a phone that pauses and resumes
// states both, and `active` restores exactly the delivery it had.
//
// An unrecognised state is refused and changes nothing. "The client sent a
// spelling this build does not know" and "the client meant active" are
// different facts, and the only reading that cannot silently un-background a
// connection — or silently background one — is the refusal.
//
// The verdict lands in TWO places because it is read on two goroutines:
//
//   - The subscriber, for the withheld channels. That check runs at ENQUEUE
//     time on the bus fanout goroutine, beside the origin, grant and watch
//     filters, so a withheld frame never occupies a buffer slot and never
//     reaches gap accounting.
//   - The pump, for the delta window. It owns the pending merges, so it
//     must both learn the new state and be WOKEN by it: resuming has to
//     flush immediately rather than at the next event.
func (h *connHandler) handleLease(ctx context.Context, frame ClientFrame) {
	var background bool
	switch frame.State {
	case leaseStateActive:
	case leaseStateBackground:
		background = true
	default:
		h.writeError(ctx, frame.ID, &FrameError{Code: ErrCodeBadParams, Message: "invalid lease state"})
		return
	}
	h.sub.SetBackground(background)
	// Store, then nudge. The order is what makes a dropped nudge safe: a
	// token already queued is one the pump has not consumed yet, so it will
	// read this value when it does.
	h.leaseBackground.Store(background)
	select {
	case h.leaseWake <- struct{}{}:
	default:
	}
}

// handlePresence records what this connection's screen is already showing
// (presence.go). Both halves are ABSOLUTE and replace the last frame
// together, and an empty thread array is legal — it means "no thread on
// screen", which is a client sitting on its settings page.
//
// The bounds are the watch frame's, because the payload is the same thing:
// a bounded set of thread ids this client named. An oversized set or an
// unusable id is a bad_params refusal that leaves the previous presence
// standing, mirroring handleWatch — and standing on the LAST STATED
// presence is the safe direction here for the same reason it is there: a
// truncated set would claim a thread is not on screen when it is, and the
// person would stop being told about it.
//
// One reader, deliberately: the OS-notification gate. Nothing on the
// delivery path may learn this connection is unattended, so this touches
// neither the subscriber's filters nor the pump — the whole of the write is
// one atomic store.
func (h *connHandler) handlePresence(ctx context.Context, frame ClientFrame) {
	if len(frame.Threads) > MaxWatchThreads {
		h.writeError(ctx, frame.ID, &FrameError{Code: ErrCodeBadParams, Message: "invalid screen presence"})
		return
	}
	for _, threadID := range frame.Threads {
		if threadID == "" || len(threadID) > MaxWatchThreadIDBytes {
			h.writeError(ctx, frame.ID, &FrameError{Code: ErrCodeBadParams, Message: "invalid screen presence"})
			return
		}
	}
	nativeActive := h.profile.isLoopback && frame.NativeActive
	h.sub.SetPresenceStateWithSource(frame.Focused, frame.Active, nativeActive, frame.Threads)
}

// dispatchRPC enforces the per-conn concurrency cap and spawns a
// handler goroutine. The cap and the WaitGroup both stay: the first
// bounds the goroutines one peer can create, the second lets teardown
// wait for their responses.
//
// A full semaphore REFUSES the frame rather than waiting for a slot.
// Waiting parked the read loop, and a parked read loop stops serving the
// whole connection: no later RPC is dispatched, no subscribe, watch,
// lease or presence frame is applied, and the client sees no error and no
// close, and every click in every project is simply dead (a store
// stall held 64 RPCs and took the connection with it). The cap exists to
// bound concurrency on ONE call, so spending the connection to enforce it
// is the wrong trade. An immediate client_overloaded names what happened,
// settles the caller's promise, and leaves the reader free.
func (h *connHandler) dispatchRPC(ctx context.Context, frame ClientFrame) {
	select {
	case h.rpcSem <- struct{}{}:
	default:
		h.writeError(ctx, frame.ID, &FrameError{
			Code: ErrCodeClientOverloaded,
			Message: fmt.Sprintf(
				"this connection already has %d RPCs in flight; the call was not started",
				cap(h.rpcSem)),
		})
		return
	}
	h.rpcWG.Go(func() {
		defer func() { <-h.rpcSem }()
		h.handleRPC(ctx, frame)
	})
}

// handleRPC invokes the registered method (by ID first, falling back to
// name) and writes the response. Errors from the dispatcher already
// arrive as FrameError values — we don't need to translate.
//
// Two gates run in order, and they answer different questions.
// ResolveForOrigin judges the RECEIVER against the per-conn isLoopback
// flag: a non-loopback peer calling into a RegisterOptions{LocalOnly}
// receiver (host tooling — the harness) gets ErrCodeMethodNotFound,
// matching an unregistered method rather than a distinct forbidden code,
// so that surface stays unenumerable off-host. authorizeSession then
// judges the CALL against the session's grants, and its refusals DO name
// what is missing, because the caller is already authenticated.
func (h *connHandler) handleRPC(ctx context.Context, frame ClientFrame) {
	method, fe := h.dispatcher.ResolveForOrigin(frame.MethodID, frame.Method, h.profile.hostPresent)
	if fe != nil {
		h.replyError(ctx, frame.ID, fe)
		return
	}
	// Before the proof: a refused call must not spend a step-up token.
	if h.rpcBeforeReady != nil {
		if fe := h.rpcBeforeReady(method.Name); fe != nil {
			h.replyError(ctx, frame.ID, fe)
			return
		}
	}

	// Resolved once, before either gate, and carried into the call. The
	// pre-call gate below and the method's own argument recheck read the
	// SAME answer — which they must, because resolving it SPENDS a step-up
	// token and a second resolution would find it gone.
	proof := h.callerProof(frame)
	if fe := h.authorizeSession(method.Name, proof); fe != nil {
		h.replyError(ctx, frame.ID, fe)
		if fe.Code == "auth_failed" {
			h.endSession(ctx, fe.Reason, h.cancel)
		}
		return
	}
	ctx = withServerLifetime(WithCallerProof(ctx, proof), h.lifetime)

	buf := rpcFrameBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxRetainedRPCBufCap {
			rpcFrameBufPool.Put(buf)
		}
	}()

	if fe := h.dispatcher.invokeToRPCFrame(ctx, method, frame.ID, frame.Params, buf); fe != nil {
		h.replyError(ctx, frame.ID, fe)
		// A method can refuse its own proof while the connection remains
		// authorized. Only current session admission can end this socket.
		if fe.Code == "auth_failed" && h.profile.sessionID != "" {
			if status := h.checkSession(); status.Refusal != "" {
				h.endSession(ctx, status.Refusal, h.cancel)
			}
		}
		return
	}

	h.writeReplyRaw(ctx, buf.Bytes())
}

// authorizeSession reads current admission and grants before each RPC.
func (h *connHandler) authorizeSession(methodName string, proof CallerProof) *FrameError {
	if h.profile.sessionID == "" {
		return nil
	}
	status := h.checkSession()
	if status.Refusal != "" {
		return AuthFailure(status.Refusal)
	}
	return AuthorizeSessionMethod(status.Scopes, methodName, proof)
}

// callerProof resolves what THIS call proved about its caller.
//
// Host presence comes from the admitted connection credential (false for a
// paired device even behind a same-host reverse proxy on loopback). A
// host-present caller is already proven, so presenting a token there does not
// spend it; a paired connection evaluates StepUpToken against its session.
//
// The token is spent by the asking, whatever the answer. That is what
// single use means, and it is why this runs once per RPC rather than once
// per gate.
func (h *connHandler) callerProof(frame ClientFrame) CallerProof {
	proof := CallerProof{HostPresent: h.profile.hostPresent}
	if proof.HostPresent || frame.StepUpToken == "" || h.stepUpProof == nil || h.profile.sessionID == "" {
		return proof
	}
	proof.StepUp = h.stepUpProof(h.profile.sessionID, frame.StepUpToken)
	return proof
}

// handleReplay streams every event missed since the client's
// LastSeqByChannel into the wire. Live deliveries continue from the
// event pump in parallel, including before the replay request arrives.
// Clients reconcile live and replay by channel sequence before advancing
// their cursors; ordinary arrival-order dedup would lose older replay.
//
// Replay ships through the same batch frames the live pump uses, in
// chunks of DefaultCoalesceMaxEvents. A reconnect during heavy
// streaming is exactly the moment the client can least afford
// per-event macrotasks: the ring holds up to DefaultRingCapacity
// events, so the un-batched loop handed the worst case the least
// protection. No timer is involved: the whole backlog is
// already in hand, so chunking is a pure fan-in with no added latency.
// Chunks preserve the ring's order within each channel. writeMu guards
// individual wire frames, not the whole replay: live frames may interleave.
//
// The map size is capped so an oversized replay request can't force
// the bus to allocate proportionally large response slices.
func (h *connHandler) allowReplay(now time.Time) bool {
	if h.replayBurst <= 0 || h.replayRefill <= 0 {
		return true
	}
	if !h.replayLastAt.IsZero() && now.After(h.replayLastAt) {
		added := float64(now.Sub(h.replayLastAt)) / float64(h.replayRefill)
		h.replayTokens = min(float64(h.replayBurst), h.replayTokens+added)
	}
	h.replayLastAt = now
	if h.replayTokens < 1 {
		return false
	}
	h.replayTokens -= 1
	return true
}

func (h *connHandler) handleReplay(ctx context.Context, frame ClientFrame) {
	if len(frame.LastSeqByChannel) > MaxReplayChannels {
		h.writeError(ctx, "", &FrameError{
			Code:    ErrCodeBadParams,
			Message: "replay map too large",
		})
		return
	}
	// Pre-filter requested channels against visibility and subscription
	// BEFORE calling EventBus.Replay so unscoped or unsubscribed channels
	// are never copied under the bus read lock.
	var eligible map[string]uint64
	for ch, seq := range frame.LastSeqByChannel {
		if !h.eventVisible(ch) || !h.sub.accepts(ch) {
			continue
		}
		if eligible == nil {
			eligible = make(map[string]uint64, len(frame.LastSeqByChannel))
		}
		eligible[ch] = seq
	}
	if len(eligible) > 0 && !h.allowReplay(time.Now()) {
		h.writeError(ctx, frame.ID, &FrameError{
			Code:    ErrCodeClientOverloaded,
			Message: "replay rate limit exceeded",
		})
		return
	}
	missed := h.bus.Replay(eligible)
	// One reusable chunk: writeBatchFrame serialises into fresh bytes
	// before returning, so nothing retains the Event slice afterwards.
	chunk := make([]Event, 0, min(len(missed), DefaultCoalesceMaxEvents))
	add := func(e Event) {
		chunk = append(chunk, e)
		if len(chunk) == DefaultCoalesceMaxEvents {
			h.writeBatchFrame(ctx, chunk)
			chunk = chunk[:0]
		}
	}
	// withheld is the newest replayed seq the watch filter held back, per
	// channel (Replay returns each channel in seq order). The live pump's
	// watermarks cover only frames emitted while this connection is
	// subscribed, so without one here the cursor would stay below frames
	// withheld during the outage until they aged out of the ring, and the
	// next reconnect would gap.
	var withheld map[string]uint64
	for _, e := range missed {
		if !h.eventVisible(e.Channel) {
			continue
		}
		if !h.sub.accepts(e.Channel) {
			continue
		}
		// The watch filter applies to replay for the same reason it applies
		// to live delivery: a reconnecting client asked for its cursor to be
		// caught up, not for the entities it stopped watching. Filtered here
		// rather than inside EventBus.Replay so the subscriber stays the one
		// place the connection's filters live — and, like the two above it,
		// a frame this filter drops produces no event and no gap marker. The
		// scope rule applies here exactly as it does live.
		if !h.sub.watches(e.Channel, e.EntityKey, e.EntityScope) {
			if withheld == nil {
				withheld = make(map[string]uint64)
			}
			withheld[e.Channel] = e.Seq
			continue
		}
		// Replay returns each channel's frames together and in seq order,
		// so a delivered frame moves the cursor past every mark before it.
		delete(withheld, e.Channel)
		add(e)
	}
	// After every replayed frame: Replay returns a channel's whole range
	// above the cursor or a gap marker instead, so each entitled frame at or
	// below the watermark is already in this replay.
	for channel, seq := range withheld {
		add(watermarkEvent(channel, seq))
	}
	// Trailing partial chunk; writeBatchFrame no-ops on an empty slice
	// and falls through to a plain event frame for a single event.
	h.writeBatchFrame(ctx, chunk)
	// The completion marker closes the client's live/replay reconciliation
	// window. RPC responses and keepalives remain free to interleave as well.
	h.writeFrame(ctx, ServerFrame{Type: frameTypeReplay, ID: frame.ID})
}

// pumpEvents copies live events from the subscriber into the wire.
// Returns when ctx is cancelled or the subscriber's Done channel
// closes (bus shutdown / Subscriber.Close).
//
// Every connection accumulates events in a coalescing buffer and
// flushes as a single batch frame on a timer or count threshold.
// For remote peers that reduces TCP framing and write-syscall cost;
// for the loopback webview the win is on the receiving side — one
// frame per 16ms window means one macrotask, one JSON.parse, and one
// reactive effect flush for a burst that previously arrived as dozens
// of individual messages competing with the render loop (the
// streaming-jank investigation, 2026-06-12). Sparse traffic is
// unaffected: a single-event window falls through to a regular
// `type:"event"` frame with at most one window of added latency.
func (h *connHandler) pumpEvents(ctx context.Context) {
	defer close(h.pumpDone)
	var batchBuf []byte
	buf := newCoalesceBuffer(DefaultCoalesceMaxEvents, h.coalesceWindow, func(batch []Event) {
		batchBuf = h.writeBatchFrameWithBuf(ctx, batch, batchBuf)
	})
	defer buf.stop()

	// The lease's delta window (lease.go). A value, not a pointer, and it
	// allocates nothing until a frame is actually merged — a connection
	// that never leases background pays two idle select arms and no more.
	// Stopped BEFORE the batch buffer (defers run LIFO) because it feeds
	// into it: held text has to reach buf before buf makes its last write.
	deltas := deltaCoalescer{window: leaseDeltaWindow, emit: buf.add}
	defer deltas.stop()

	watermarks := time.NewTicker(h.watermarkInterval)
	defer watermarks.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-h.sub.Done():
			return
		case <-h.leaseWake:
			// Resuming flushes NOW rather than at the window's next tick,
			// which is the difference between a phone that paints on the
			// first frame after resume and one that paints a quarter second
			// later. The event branch flushes too, so this nudge is what
			// covers a resume into silence.
			if !h.leaseBackground.Load() {
				deltas.flushAll()
			}
		case <-deltas.timerC():
			deltas.flushAll()
		case <-buf.timerC():
			buf.flushNow()
		case <-watermarks.C:
			h.sendWatermarks(buf, &deltas)
		case e := <-h.sub.Events():
			h.pumpEvent(e, buf, &deltas)
		case <-h.sub.latestReady():
			h.flushDeferred(buf, &deltas)
		case r := <-h.replies:
			h.flushQueued(buf, &deltas, r.flushDeltas)
			r.err = h.writeRaw(r.ctx, r.frame)
			close(r.done)
		}
	}
}

// replyWrite is one ordered server frame handed to the pump.
type replyWrite struct {
	ctx         context.Context
	frame       []byte
	flushDeltas bool
	err         error
	done        chan struct{}
}

// writeReply writes an RPC reply behind every event already queued for this
// connection. A method's own announcements are emitted before it returns,
// and Emit enqueues to every subscriber before it returns, so they are in
// the subscriber queue or the batch buffer by now. The pump owns both, so
// the reply goes through it: it moves the queued events out first, then
// writes the reply. Item deltas a background lease is merging stay merged
// (lease.go); a reply never depends on a streaming delta, and flushing the
// window on every call would undo the lease. Events emitted after the reply
// still coalesce as before.
const maxRetainedRPCBufCap = 256 << 10

var rpcFrameBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

func (h *connHandler) handlePing(ctx context.Context, frame ClientFrame) error {
	if frame.ID == "" {
		return h.writeRaw(ctx, heartbeatFrame)
	}
	if len(frame.ID) > MaxPingIDBytes {
		h.writeError(ctx, "", &FrameError{
			Code:    ErrCodeBadParams,
			Message: "ping id too long",
		})
		return nil
	}
	buf, err := json.Marshal(ServerFrame{Type: frameTypePing, ID: frame.ID})
	if err != nil {
		log.Printf("transport: marshal ping echo: %v", err)
		return nil
	}
	return h.writeOrderedRaw(ctx, buf, true)
}

func (h *connHandler) writeReply(ctx context.Context, frame ServerFrame) {
	buf, err := json.Marshal(frame)
	if err != nil {
		log.Printf("transport: marshal server frame: %v", err)
		return
	}
	_ = h.writeOrderedRaw(ctx, buf, false)
}

func (h *connHandler) writeReplyRaw(ctx context.Context, buf []byte) {
	_ = h.writeOrderedRaw(ctx, buf, false)
}

func (h *connHandler) writeOrderedRaw(ctx context.Context, buf []byte, flushDeltas bool) error {
	var err error
	if h.replies != nil {
		req := replyWrite{ctx: ctx, frame: buf, flushDeltas: flushDeltas, done: make(chan struct{})}
		select {
		case h.replies <- req:
			<-req.done
			err = req.err
		case <-h.pumpDone:
			err = h.writeRaw(ctx, buf)
		}
	} else {
		err = h.writeRaw(ctx, buf)
	}
	if err != nil && !isClosedError(err) {
		log.Printf("transport: ws write: %v", err)
	}
	return err
}

// replyError writes an RPC's refusal or failure through writeReply.
func (h *connHandler) replyError(ctx context.Context, id string, fe *FrameError) {
	h.writeReply(ctx, ServerFrame{Type: frameTypeRPC, ID: id, Error: fe})
}

// drainEvents moves every event currently buffered in h.sub.Events() into buf.
func (h *connHandler) drainEvents(buf *coalesceBuffer, deltas *deltaCoalescer) {
drain:
	for range len(h.sub.Events()) {
		select {
		case e := <-h.sub.Events():
			h.pumpEvent(e, buf, deltas)
		default:
			break drain
		}
	}
}

// flushDeferred drains queued events first so lower-order buffered frames
// precede any coalesced dropped RetentionLatestOnly frames or standalone gap
// markers, then pumps each deferred item in global emission order.
func (h *connHandler) flushDeferred(buf *coalesceBuffer, deltas *deltaCoalescer) {
	if !h.sub.hasDeferred() {
		return
	}
	h.drainEvents(buf, deltas)
	for _, e := range h.sub.takeDeferred() {
		h.pumpEvent(e, buf, deltas)
	}
}

// drainQueued moves every event queued in the subscriber (including any
// coalesced latest-only frames and standalone gap markers) into buf, through
// the path a live event takes.
func (h *connHandler) drainQueued(buf *coalesceBuffer, deltas *deltaCoalescer) {
	for range 2 {
		h.drainEvents(buf, deltas)
		h.flushDeferred(buf, deltas)
		if len(h.sub.Events()) == 0 && !h.sub.hasDeferred() {
			return
		}
	}
}

// flushQueued writes every event queued for this connection in the order the
// pump would have written them, ahead of a reply or tagged ping echo. Held
// background-lease delta merges are flushed only when requested by an active
// delivery-boundary ping, never by ordinary RPC replies.
func (h *connHandler) flushQueued(buf *coalesceBuffer, deltas *deltaCoalescer, flushDeltas bool) {
	h.drainQueued(buf, deltas)
	if flushDeltas && !h.leaseBackground.Load() {
		deltas.flushAll()
	}
	buf.flushNow()
}

// pumpEvent moves one event from the subscriber queue toward the wire.
// Both the pump's event branch and sendWatermarks' drain run it, so a
// drained event takes exactly the path a live one does.
func (h *connHandler) pumpEvent(e Event, buf *coalesceBuffer, deltas *deltaCoalescer) {
	// Correctness gate. Enqueue-time filtering (Subscriber
	// SetOriginLoopback / SetScopeFilter) already keeps
	// invisible frames out of the buffer; this backstop covers
	// any event enqueued before the filters were armed.
	if !h.eventVisible(e.Channel) {
		return
	}
	// The lease is read here, per event, rather than mirrored from
	// the nudge: the read loop's store then strictly precedes every
	// event the pump has not yet taken, so a lease applies to
	// exactly the frames emitted after the client stated it. A
	// mirror would apply it to "the frames after the pump noticed",
	// which is a different and unpredictable set.
	if h.leaseBackground.Load() {
		// Absorbed into a pending merge, or handed back unchanged
		// with everything that had to precede it already emitted.
		if deltas.intercept(e) {
			return
		}
	} else {
		// Resumed since the last event. Whatever the window still
		// holds goes out AHEAD of this frame: its seq is lower, and
		// a client drops any frame at or below its channel cursor,
		// so a late merge is lost text rather than late text. No-op
		// (one length check) on every connection that never leased.
		deltas.flushAll()
	}
	buf.add(e)
}

// sendWatermarks turns the subscriber's withheld marks into watermark
// frames, so the client's cursor on a channel it elected not to receive
// in full keeps within WatermarkEvery of the head.
//
// Ordering. A mark M was recorded under the bus mutex after every accepted
// frame with a lower seq on its channel was enqueued, and takeWithheld
// happens after that, so those frames are among the ones queued when it
// returns. Moving exactly that many queued events to buf first, then the
// held lease merges, puts every lower-seq frame ahead of the watermark on
// the wire; anything enqueued later has a higher seq. A client drops a
// frame at or below its cursor, so a watermark ahead of a lower-seq frame
// would lose that frame.
//
// The watermark goes through buf, never writeFrame or writeRaw: the
// keepalive goroutine writes too, and only buf is ordered against the
// events this pump buffers.
func (h *connHandler) sendWatermarks(buf *coalesceBuffer, deltas *deltaCoalescer) {
	marks := h.sub.takeWithheld()
	if marks == nil {
		return
	}
	h.drainQueued(buf, deltas)
	deltas.flushAll()
	for channel, seq := range marks {
		if h.eventVisible(channel) {
			buf.add(watermarkEvent(channel, seq))
		}
	}
}

// writeBatchFrame writes a coalesced batch of events as a single wire
// frame. When the batch contains exactly one event, it falls through
// to writeEventFrame which uses the pre-encoded WireBytes fast path,
// avoiding a redundant json.Marshal. Multi-event windows splice the
// same pre-encoded envelopes instead of re-passing every payload
// through the JSON encoder — exactly the windows that dominate during
// streaming bursts.
const maxRetainedBatchBufCap = 256 << 10

func (h *connHandler) writeBatchFrame(ctx context.Context, events []Event) {
	_ = h.writeBatchFrameWithBuf(ctx, events, nil)
}

func (h *connHandler) writeBatchFrameWithBuf(ctx context.Context, events []Event, scratch []byte) []byte {
	if len(events) == 0 {
		return scratch
	}
	if len(events) == 1 {
		h.writeEventFrame(ctx, events[0])
		return scratch
	}
	buf := spliceBatchFrameInto(scratch[:0], events)
	if len(buf) == 0 {
		return scratch
	}
	if err := h.writeRaw(ctx, buf); err != nil {
		if !isClosedError(err) {
			log.Printf("transport: ws write batch: %v", err)
		}
	}
	if cap(buf) > maxRetainedBatchBufCap {
		return nil
	}
	return buf[:0]
}

// spliceBatchFrame assembles {"type":"batch","events":[...]} by joining
// each event's pre-encoded WireBytes with commas. Every WireBytes is a
// complete {"type":"event",channel,seq,data?,gap?,watermark?} object, and
// all batch consumers (wsClient handleFrame, the wsllauncher notification
// client, the e2e harness dispatcher) read only the event fields from each
// entry, so the inert extra "type" field is tolerated — the one wire
// difference vs the retired per-batch re-marshal. Events lacking
// WireBytes are practically absent (Emit always pre-encodes, and
// Replay pre-encodes its gap markers) but are envelope-encoded
// defensively so a splice never emits a hole.
func spliceBatchFrame(events []Event) []byte {
	return spliceBatchFrameInto(nil, events)
}

func spliceBatchFrameInto(dst []byte, events []Event) []byte {
	size := len(batchFramePrefix) + len(events) + 1 // separators + "]}"
	for i := range events {
		size += len(events[i].WireBytes)
	}
	buf := dst
	if cap(buf) < size {
		buf = make([]byte, 0, size)
	} else {
		buf = buf[:0]
	}
	buf = append(buf, batchFramePrefix...)
	written := 0
	for i := range events {
		wire := events[i].WireBytes
		if len(wire) == 0 {
			var err error
			if wire, err = encodeEventFrame(events[i]); err != nil {
				log.Printf("transport: encode batch entry: %v", err)
				continue
			}
		}
		if written > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, wire...)
		written++
	}
	if written == 0 {
		return nil
	}
	return append(buf, ']', '}')
}

// writeEventFrame is the event-only fast path: when WireBytes is
// available (Emit pre-encodes for live fanout, Replay pre-encodes
// gap markers) the writer skips marshal entirely. The fallback
// re-marshals the envelope so a future code path that produces an
// Event without pre-encoding still gets a valid wire frame.
func (h *connHandler) writeEventFrame(ctx context.Context, e Event) {
	wire := e.WireBytes
	if len(wire) == 0 {
		var err error
		wire, err = encodeEventFrame(e)
		if err != nil {
			log.Printf("transport: marshal event frame: %v", err)
			return
		}
	}
	if err := h.writeRaw(ctx, wire); err != nil {
		if !isClosedError(err) {
			log.Printf("transport: ws write: %v", err)
		}
	}
}

// writeFrame marshals + writes a frame. Errors from the WS are logged
// but not returned — the read loop will see the closed connection and
// exit.
func (h *connHandler) writeFrame(ctx context.Context, frame ServerFrame) {
	buf, err := json.Marshal(frame)
	if err != nil {
		log.Printf("transport: marshal server frame: %v", err)
		return
	}
	if err := h.writeRaw(ctx, buf); err != nil {
		if !isClosedError(err) {
			log.Printf("transport: ws write: %v", err)
		}
	}
}

// writeHello writes the connection's opening frame. Unlike writeFrame it
// RETURNS the error: hello is the one frame whose failure is worth
// abandoning the connection over, since everything after it assumes the
// client has been told what it is talking to.
func (h *connHandler) writeHello(ctx context.Context, hello helloFrame) error {
	hello.Type = frameTypeHello
	if hello.ProtocolVersion <= 0 {
		hello.ProtocolVersion = ProtocolVersion
	}
	if hello.Capabilities == nil {
		// Never `null` on the wire: an empty array says "advertises
		// nothing", which a client reads without a nil check, while null
		// invites one more branch at every consumer.
		hello.Capabilities = []string{}
	}
	buf, err := json.Marshal(hello)
	if err != nil {
		return fmt.Errorf("marshal hello frame: %w", err)
	}
	return h.writeRaw(ctx, buf)
}

// writeRaw is the single wire-write chokepoint: pre-encoded bytes go
// out under the write lock with the shared write bound. A write that
// exhausts writeTimeout means the peer stopped draining (half-open TCP
// with a full send window) — coder/websocket tears the connection down
// on the expired context, so writeMu can never be held hostage by a
// dead peer. That case is logged here, once, so callers' isClosedError
// suppression (the expiry surfaces as context.DeadlineExceeded)
// doesn't bury the one write failure that carries a diagnosis.
func (h *connHandler) writeRaw(ctx context.Context, buf []byte) error {
	wctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	h.writeMu.Lock()
	err := h.ws.Write(wctx, websocket.MessageText, buf)
	h.writeMu.Unlock()
	if err != nil && wctx.Err() != nil && ctx.Err() == nil {
		log.Printf("transport: ws write timed out after %s; peer not draining — closing connection", writeTimeout)
	}
	return err
}

func (h *connHandler) writeError(ctx context.Context, id string, fe *FrameError) {
	h.writeFrame(ctx, ServerFrame{
		Type:  frameTypeRPC,
		ID:    id,
		Error: fe,
	})
}

// isClosedError reports whether a write error represents a peer that
// already disconnected normally (or a cancelled context) — cases the
// write paths suppress rather than log, because the read loop's close
// line already covers them. AbnormalClosure (1006) is NOT in this set:
// it can indicate a network drop mid-write, so it gets logged.
func isClosedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	status := websocket.CloseStatus(err)
	return status == websocket.StatusNormalClosure ||
		status == websocket.StatusGoingAway ||
		status == websocket.StatusNoStatusRcvd
}

// upgrade validates the request and upgrades it to a WebSocket.
// Returns the connection on success, or writes the HTTP refusal and
// returns the error.
//
// Two gates, in order. The origin check first: a handshake carrying an
// Origin outside what this listener serves is refused before its
// credential is read, because a browser attaches the page cookie to
// such a handshake whether or not the page that opened it could ever
// read that cookie (OriginAllowed explains why another port on the same
// host is not a different cookie scope). Then the credential itself,
// through the same Credential.Authenticate every other route uses: the
// page cookie for a browser, the session token for a client that is not
// one.
//
// enableCompression negotiates permessage-deflate with context
// takeover when true. Enabled for non-loopback connections and for paired
// remote device sessions arriving through loopback proxies (Tailscale Serve,
// Cloudflare Tunnel, SSH forwards), where wire savings justify the per-connection
// flate memory (~1.5 MB). Direct local host webview connections skip compression.
// Clients that don't support permessage-deflate (Safari / WKWebView) fall back
// to uncompressed transparently.
// sessionProven says the caller already authenticated this request
// through a spent WS ticket naming a live session — the ticket was
// minted moments ago by presenting that session's credential, so the
// page credential (which a paired device loses on every backend
// restart) is not demanded on top. The Origin check runs regardless:
// it is about which documents may open a socket here, not about who
// the caller is.
func upgrade(w http.ResponseWriter, r *http.Request, cred *Credential, originPatterns []string, enableCompression, sessionProven bool) (*websocket.Conn, error) {
	if !OriginAllowed(r, originPatterns) {
		// Same 404 as a refused credential and as a path that does not
		// exist, so no response shape tells one apart from the others.
		http.NotFound(w, r)
		return nil, errOriginNotServed
	}
	if !sessionProven && !cred.Authenticate(r) {
		// Match the unauth path's response shape with the static asset
		// 404. Distinguishable status codes let a LAN scanner fingerprint
		// "this is the agent-overflow server" — return 404 instead.
		http.NotFound(w, r)
		return nil, errCredentialRefused
	}
	opts := &websocket.AcceptOptions{
		// The origin decision is made above, against the live allow-list
		// and this request's own authority, and it answers with this
		// package's 404 rather than the library's 403. Leaving the
		// library's own check on as well would mean two policies to keep
		// in agreement, one of them writing a fingerprintable status.
		InsecureSkipVerify: true,
	}
	if enableCompression {
		opts.CompressionMode = websocket.CompressionContextTakeover
	}
	return websocket.Accept(w, r, opts)
}

// errOriginNotServed and errCredentialRefused name the two handshake
// refusals for the caller's own logging. Neither reaches the wire: both
// answer the same 404.
var (
	errOriginNotServed   = errors.New("transport: request origin is not served by this listener")
	errCredentialRefused = errors.New("transport: request carries no valid credential")
)

// connSessionInit derives the connection's admitted host locality and
// event grants from one SessionAuthority.Check call. A sessionless loopback
// connection (launch-credential local process) is host-present with an
// inactive scope filter; a named session is host-present only when the TCP
// peer is loopback AND the admitted session is a process-bound local channel.
// A refused session gets hostPresent=false and an empty active filter until
// the connection closes after joining the live-session registry.
func connSessionInit(settings connSettings, profile connProfile) (connProfile, eventScopeFilter, string) {
	if profile.sessionID == "" {
		profile.hostPresent = profile.isLoopback
		profile.personalDesktop = profile.isLoopback
		profile.hostWindow = profile.hostPresent && profile.hostWindow
		return profile, eventScopeFilter{}, ""
	}
	status := SessionStatus{Refusal: "unknown_session"}
	if settings.sessions != nil {
		status = settings.sessions.Check(profile.sessionID)
	}
	granted, refusal := status.Scopes, status.Refusal
	if refusal != "" {
		granted = nil
		profile.hostPresent = false
		profile.personalDesktop = false
	} else {
		profile.hostPresent = profile.isLoopback && status.LocalChannel
		profile.personalDesktop = profile.hostPresent
		if !profile.personalDesktop {
			if pd, ok := settings.sessions.(PersonalDesktopAuthority); ok {
				profile.personalDesktop = pd.IsPersonalDesktop(profile.sessionID)
			}
		}
	}
	profile.hostWindow = profile.hostPresent && profile.hostWindow
	return profile, sessionScopeFilter(granted, profile.hostPresent), refusal
}

// eventVisible is the whole visibility question for this connection:
// admitted host locality first, then grants.
func (h *connHandler) eventVisible(channel string) bool {
	return eventVisibleToOrigin(channel, h.profile.hostPresent) &&
		h.eventScopes.allows(channel)
}
