package transport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/bundle"
	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/logging"
	"agent-overflow/internal/loopback"
	"agent-overflow/internal/observability/goroutinedump"
	"agent-overflow/internal/pagehost"
	"agent-overflow/internal/platform"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/workgroup"

	"github.com/coder/websocket"
)

// Bootstrap is the JSON document the SPA fetches at /bootstrap.json on
// page load. It tells the client where the WS endpoint lives; it carries
// no credential, because the request that fetched it either arrived with
// the page cookie or was answered with a Set-Cookie, and the browser
// presents that cookie on the upgrade without page script ever holding
// it. The wsUrl is built from the request's Host header so a LAN bind
// serves a LAN-reachable URL, not the loopback string the server
// resolved at bind time.
type Bootstrap struct {
	// SessionScopes describes the carried device session, never the local page.
	SessionScopes []string `json:"sessionScopes,omitempty"`
	WSURL         string   `json:"wsUrl"`
	// LaunchID identifies this backend launch. The SPA scopes its
	// notification replay checkpoint by it, since a sequence number from
	// a previous launch means nothing to this one. Opaque, not a
	// credential, and safe for page script to read.
	LaunchID string `json:"launchId,omitempty"`
	Remote   bool   `json:"remote,omitempty"`
	// Harness marks a backend booted as the agent test harness or the
	// soak rig (Config.Harness). The SPA keys its harness bridge on it:
	// the bridge module ships in every bundle but is only imported when
	// this is true, so an ordinary boot pays nothing and a production
	// binary can serve a harness without a frontend rebuild. Never a
	// capability: it announces a mode, it does not grant one.
	Harness bool `json:"harness,omitempty"`
	// HostWindow says the page is the host's own window
	// (Server.hostWindow): the one client that can show the native views
	// it owns, such as the browser pane.
	HostWindow bool `json:"hostWindow,omitempty"`
	// PageMarker is a per-instance marker carried by the harness page URL.
	// CDP consumers require it in addition to the origin, so another page on
	// the same debugger endpoint cannot be mistaken for this instance.
	PageMarker string `json:"pageMarker,omitempty"`
	// HarnessTiming is the harness boot's frontend timer overrides
	// (Config.FrontendTiming), in milliseconds by name. Served only with
	// Harness; frontend/src/lib/transport/harnessMode.ts reads it.
	HarnessTiming map[string]int64 `json:"harnessTiming,omitempty"`
	// HarnessPageProtocolVersion overrides the SPA's expected wire protocol
	// version during a harness boot (diagenv.HarnessPageProtocolVersion).
	// Served only with Harness; never present in production boots.
	HarnessPageProtocolVersion int `json:"harnessPageProtocolVersion,omitempty"`
	// BackendID and ReplicaGeneration identify the backend's history
	// store for the client-side thread replica
	// (docs/architecture/thread-replica-sync.md §3.3): the first keys the
	// client's replica database per backend, the second invalidates it
	// wholesale when the backend's history counters lose continuity (a
	// database restore). Both are empty when the store is not open yet:
	// the client refetches this manifest on every connect, so an early
	// connection simply gets them on its next one, and MUST treat empty
	// as "no replica keying available" rather than as a generation.
	BackendID         string `json:"backendId,omitempty"`
	ReplicaGeneration string `json:"replicaGeneration,omitempty"`
	// BackendName is the display name of the machine this backend runs
	// on, the same string the hello frame carries and the pairing payload
	// shows. Here as well as on the socket because a page decides what to
	// label a backend before it has opened one: the manifest is the only
	// thing a page holding no credential can read.
	//
	// Display only: no client keys anything on it, and BackendID stays
	// the identity. Empty means unknown.
	BackendName string `json:"backendName,omitempty"`
	// Routes are credential-free candidates learned through this trusted
	// manifest. Clients verify the backend ID over each candidate's TLS
	// connection before sending credentials there.
	Routes []computerroute.Route `json:"routes,omitempty"`
	// PasskeysAvailable says a passkey sign-in can be started right now:
	// this backend has a canonical domain to be a relying party for, and
	// the identity seam is wired. The pairing screen offers the
	// no-code-to-type path only when it is true.
	//
	// Here rather than in the hello frame's capability list because it is
	// CONFIGURATION, not a dialect fact: it changes when the owner edits a
	// setting, and it has to reach a page that holds no credential and has
	// not opened a socket. The capability list answers the other half:
	// whether this backend speaks the ceremonies at all
	// (CapabilityPasskeys).
	//
	// Omitted when false, and absent is safe to read as false: a backend
	// too old to send it has no passkey surface either, so both answers
	// lead a client to the same screen.
	PasskeysAvailable bool `json:"passkeysAvailable,omitempty"`
	// Backends is every machine this installation has attached, each with
	// the same-origin URLs this listener carries it on
	// (docs/specs/remote-access.md §10, and attachedroutes.go). Absent
	// when there are none, which reads as "this page talks to one
	// backend": the shape every client had before attaching existed.
	//
	// Reachability is deliberately NOT here. Probing every attached
	// machine to answer one page load would make a boot as slow as the
	// slowest sleeping laptop; the SPA learns it from each socket, which
	// is the only place it is ever current.
	Backends []AttachedBackendEntry `json:"backends,omitempty"`
}

// MaxRetainedFormerSrvs caps how many retired http.Servers Rebind keeps
// around for in-flight WS draining. Beyond this we force-Close the
// oldest so a pathological rebind loop (e.g. a UI that toggles BindAll
// rapidly) can't accumulate http.Server instances indefinitely. Real
// users hit zero retained servers at steady state: graceful shutdown
// drains the slice naturally on its 5s timeout.
const MaxRetainedFormerSrvs = 4

// errServerShutdown is the cancel-cause attached to rootCtx when
// Shutdown begins. Lets per-connection handlers distinguish "we shut
// down" from "client disconnected" via context.Cause. Internal only.
var errServerShutdown = errors.New("transport: server shut down")

// Config configures Server. Zero values default to safe choices:
// loopback bind, ephemeral port, freshly-generated token.
type Config struct {
	// BindAddr is the listen interface. Defaults to "127.0.0.1" so the
	// server is unreachable from the LAN unless the user opts in. Set
	// to "0.0.0.0" (or a specific interface IP) to expose.
	BindAddr string

	// Port is the listen port. Zero asks the OS for an ephemeral port:
	// the resolved port is available via Server.Addr() after Start.
	Port int

	// EphemeralPortFallback lets Start retry once on an ephemeral port
	// when the requested Port is unavailable (in use, or privileged).
	// Only meaningful alongside a non-zero Port, and only for callers
	// that treat the port as a preference rather than a requirement;
	// internal/boot's persisted per-install port (a stable page origin for
	// origin-scoped browser storage) sets it; an operator's explicit
	// --listen host:port does not, because silently landing somewhere
	// else would be a lie.
	//
	// The retry is scoped to port-attributable bind failures. A bind
	// address the host cannot honor still fails loudly, since retrying
	// it on port 0 would fail identically and only obscure the cause.
	EphemeralPortFallback bool

	// Token is this launch's session credential. Empty asks Server.New
	// to generate one (recommended). Browsers never see it (they hold
	// the page cookie Server.AppURL's one-time ticket buys them) so it
	// is the credential for clients that are not browsers: the WSL
	// launcher's probe and notification socket, the `ao-harness` CLI,
	// the `--connect` stub dialling this server. See credential.go.
	Token string

	// DecoratePageURL threads whatever else the boot puts on a page URL
	// (the durable client id, the harness page marker) onto a base this
	// package built. Served by the PageURLPath route.
	//
	// A decorator supplied by the boot, not a whole assembler: the ticket
	// half differs per consumer (a browser's rides `?t=`, a webview
	// host's is delivered by injection and the URL is bare) and only
	// this package can mint one either way. The boot's extra parameters
	// are the same in both cases, so it contributes those and nothing
	// else. Optional; nil leaves the base untouched.
	DecoratePageURL func(base string) string

	// Dispatcher hosts the registered RPC methods. Required.
	Dispatcher *Dispatcher

	// EventBus pushes server-initiated events. Required.
	EventBus *EventBus

	// Version is the semantic version this binary reports on /healthz and
	// in logs. Injected because the string is stamped into package main
	// at link time; this package never reads a build variable. Empty is
	// valid (tests, unstamped builds) and reports as empty rather than
	// inventing a number.
	Version string

	// AssetHandler serves the SPA assets. Optional: when nil, the
	// HTTP server returns 404 for non-RPC paths. internal/boot wires this
	// to http.FileServer(http.FS(embeddedAssets)) so the same process
	// hosts the bundle. Pass http.FS-backed handlers only; http.Dir
	// would expose path traversal of the local filesystem.
	AssetHandler http.Handler

	// BackendIdentity reports the history store's backend id and replica
	// generation for the bootstrap manifest. A getter, not a value, because
	// the store opens during the App's startup, which runs AFTER New(): a
	// snapshot taken at config time would always be empty. This package never
	// learns what a store is; app wiring supplies the two strings.
	//
	// Optional: when nil, the manifest carries no identity and the
	// client keeps its replica disabled.
	BackendIdentity func() (backendID, replicaGeneration string)
	// ComputerRoutes observes the current listeners; never mints page tickets.
	ComputerRoutes func() []computerroute.Route

	// BackendNameGetter reads the installation's current display name for hello
	// and bootstrap. BackendName remains a static fallback for fixtures/embedders.
	// Neither field is identity or authorization.
	BackendName       string
	BackendNameGetter func() string

	Sessions SessionAuthority

	// StepUpProof spends the step-up token one RPC presented and reports
	// whether it was valid FOR THAT SESSION.
	//
	// The fourth hook over the same seam, and the one that gives §4's
	// step-up set a proof other than standing at the machine
	// (authorize.go). SPENDS is the contract: the token is single-use, so
	// this is asked exactly once per RPC and its answer is carried into
	// the call rather than recomputed by the argument-dependent rechecks
	// inside a method.
	//
	// The session id comes from the CONNECTION, never from the frame, so a
	// token minted for one session cannot be presented on another's socket:
	// which is what makes "bound to the session that asked" enforceable
	// at all.
	//
	// Optional. Nil leaves host presence as the only step-up proof, which
	// is the behavior before passkeys.
	StepUpProof func(sessionID, token string) bool

	// BrowserAvailable reports whether this backend has a browser engine
	// at all, which is what CapabilityBrowser advertises. A getter for the
	// reason BackendIdentity is one: the Manager chooses its engine during
	// the App's startup, after New().
	//
	// Optional: nil means the same as false, which is the answer for every
	// boot that has no browser and every test that does not wire one.
	BrowserAvailable func() bool

	// PageSessionCredential returns the session credential to plant on
	// the page as an HttpOnly cookie during the bootstrap exchange, or ""
	// when there is none.
	//
	// A getter for the reason BackendIdentity is one: the local page
	// channel's session is minted during the App's startup, which runs
	// after New(). It is also what lets the app re-issue a credential
	// approaching its expiry without this package knowing a window
	// exists.
	//
	// Optional: when nil, no session cookie is written and local clients
	// name no session, exactly as before.
	PageSessionCredential func() string

	// AuthEndpoints backs the device-facing credential routes (pairing
	// redemption and token rotation). The app satisfies it with an
	// adapter over internal/identity.
	// Optional: when nil, neither route is registered.
	AuthEndpoints AuthEndpoints

	// AttachmentTransfer backs the two attachment byte routes: it opens a
	// thread-owned attachment for streaming, and persists a streamed
	// upload. The app satisfies it with an adapter over its attachment
	// store.
	//
	// Optional: when nil, neither route answers anything but the 404 a
	// spent ticket gets, and the mint methods have nothing to hand out.
	// That is every boot before the App's startup wires it, and every test
	// that does not ask for byte transfer.
	AttachmentTransfer AttachmentTransfer
	// DictationTransfer receives the pieces of a recording uploaded for
	// dictation (dictationroutes.go). Nil answers that route 404.
	DictationTransfer DictationTransfer
	// SpeechTransfer reads admitted sections aloud (speechroutes.go). Nil
	// answers that route 404.
	SpeechTransfer SpeechTransfer
	// TrackerTransfer attaches files to tickets and streams their
	// attachments (trackerroutes.go). Nil answers those routes 404.
	TrackerTransfer TrackerTransfer

	// ThreadTransfers accepts narrowly authorized computer-to-computer handoffs.
	// Nil leaves the route absent; control authorization stays in bound RPCs.
	ThreadTransfers ThreadTransferEndpoints

	// FilePreviews says the registered App implements confined HTML previews.
	// Frontend-only controllers must not advertise an execution-host behavior.
	FilePreviews bool

	// Bundle is the SPA this backend serves, as the two bundle routes and
	// the hello frame publish it (bundleroutes.go, internal/bundle).
	//
	// Optional: when nil the routes answer the same 404 an unpaired
	// caller gets and the hello frame omits its bundle fields,
	// which a shell reads as "this backend does not supply bundles" and
	// keeps running what it has. That is every test fixture and every
	// boot whose assets are a live dev server rather than an embedded
	// tree: a dev bundle is not something a phone should stage.
	Bundle *bundle.Bundle

	// ShellBuild is the Android versionCode released with this build
	// (bundle.ParseShellBuild). The hello frame carries it only beside a
	// bundle it publishes, so a backend without one says nothing about
	// APKs either. Zero omits it.
	ShellBuild int

	// CDPTunnel consumes the Windows launcher's CDP relay connection on
	// CDPTunnelPath. Optional: when nil the route is not
	// registered at all, which is the right answer everywhere the pane
	// host cannot exist (native desktop builds, remote clients).
	//
	// The route carries no RPC and no event ring: it is a byte-stream
	// multiplexer whose peer is another AO process on this host, admitted
	// by the same launch token and the same loopback rule as /ws.
	CDPTunnel CDPTunnelEndpoint

	// AttachedBackends is the set of other machines this installation has
	// attached, carried same-origin on this listener. Optional: when nil
	// the three attached-backend routes are not registered and the
	// manifest carries no backends array. See attachedroutes.go.
	AttachedBackends AttachedBackends

	// ReadLimit caps the byte size of a single inbound WS message.
	// Zero defaults to DefaultInboundReadLimit (16 MiB).
	ReadLimit int64

	// MaxConcurrentRPCs caps how many in-flight RPC handlers a single
	// connection can have at once. Zero defaults to
	// DefaultMaxConcurrentRPCs (64).
	MaxConcurrentRPCs int

	// KeepaliveInterval overrides the per-connection heartbeat cadence.
	// Zero defaults to defaultKeepaliveInterval (10s). The frontend's
	// stale-socket watchdog threshold is sized as 3× the default:
	// production code should not change this; it exists so tests can
	// exercise the keepalive loop without multi-second sleeps.
	KeepaliveInterval time.Duration
	// KeepalivePongTimeout overrides the protocol-ping pong wait. Zero
	// defaults to defaultKeepalivePongTimeout (10s). Test knob, like
	// KeepaliveInterval.
	KeepalivePongTimeout time.Duration
	// WatermarkInterval overrides WatermarkEvery. Zero defaults to it.
	// Test knob, like KeepaliveInterval: only a harness boot sets it
	// (diagenv.HarnessTiming).
	WatermarkInterval time.Duration
	// FrontendTiming is the frontend timer overrides a harness boot serves
	// in its bootstrap manifest (Bootstrap.HarnessTiming), in milliseconds
	// by diagenv.HarnessTiming name, each 1 to MaxFrontendTimingMs. New
	// refuses it without Harness, so no other boot can put a page into
	// shortened timing.
	FrontendTiming map[string]int64
	// ProtocolVersion overrides the wire protocol version this server
	// advertises in /healthz and hello frames. Zero defaults to
	// ProtocolVersion. Test and harness knob only.
	ProtocolVersion int
	// HarnessPageProtocolVersion overrides the expected wire protocol
	// version served to the SPA in Bootstrap.HarnessPageProtocolVersion.
	// New refuses it without Harness.
	HarnessPageProtocolVersion int
	// CoalesceWindow overrides DefaultCoalesceWindow. Zero defaults to it.
	// Test knob, like KeepaliveInterval.
	CoalesceWindow time.Duration

	// SessionRecheckInterval is how often an established connection
	// re-asks whether the session it named is still live
	// (docs/specs/remote-access.md §4). Zero defaults to
	// defaultSessionRecheck (60s); negative disables the re-check.
	//
	// It is a floor on how long a connection can outlive its credential
	// by a route nothing else covers: revocation force-closes sockets
	// synchronously, so this catches the two cases revocation does not;
	// a session that simply EXPIRED, and a revocation this process did
	// not perform (another replica, a direct database edit).
	SessionRecheckInterval time.Duration

	// MaxRemoteConnLifetime caps how long one non-loopback connection
	// naming a session may stay open, forcing a periodic re-ticket. Zero
	// defaults to defaultRemoteConnLifetime (12h); negative disables the
	// cap.
	//
	// Loopback connections are deliberately exempt. The cap exists so a
	// credential that travels a network is re-presented periodically; the
	// local page's credential is replaced at boot and has no network to
	// travel, so capping it would buy nothing and cost the webview a
	// visible reconnect.
	MaxRemoteConnLifetime time.Duration

	// Certificates, when non-nil, makes this server terminate TLS in-app
	// on the SAME port it serves cleartext on: an accepted connection
	// that opens with a TLS handshake record is handed to crypto/tls, and
	// anything else is the plain HTTP this server always spoke
	// (tlssniff.go). Uniform on every bind (loopback and LAN, boot and
	// rebind alike) so there is no mode in which a client that pinned
	// this backend's certificate finds it missing.
	//
	// Nil (the default, and what every caller that terminates no TLS
	// passes) leaves the listener plain, at no cost: the sniff wrapper is
	// not installed at all. A non-nil source holding NO certificate yet
	// still installs it, because certificates arrive and renew while the
	// process runs and a listener that had to be rebound to notice would
	// drop every connection each time one did.
	//
	// The source decides which certificate answers a given handshake
	// (certsource.go): the self-signed one a paired client pinned, or the
	// canonical domain's, by SNI. Nothing here mints, renews or persists
	// either: internal/servercert and internal/acmecert do, and
	// internal/app installs what they produce.
	Certificates *CertificateSource

	// OriginPatterns is the WS origin allow-list. Empty (default) uses
	// InsecureSkipVerify: appropriate for loopback. Phase E (LAN bind
	// toggle) populates this with the configured remote origins.
	OriginPatterns []string

	// CanonicalHost is the one DNS name this backend answers to besides
	// the loopback spellings: the user's configured canonical domain
	// (docs/specs/remote-access.md §7). Empty is the default and means
	// "loopback names only": see loopbackHostGuard for what accepting a
	// name costs and why exactly one is accepted rather than all of them.
	CanonicalHost string

	// RequireReadyForBootstrap holds the server until MarkReady: the
	// bootstrap answers 503 (with StartupProgress once the boot reports
	// any), /ws admits only this machine's processes and answers every
	// RPC outside StartupMethods with temporarily_unavailable, and every
	// other route except /healthz, the page URL and the SPA assets closes
	// without an answer. So no App method outside StartupMethods runs
	// before the App has started. Every executable boot sets it; a server
	// built without it starts ready.
	RequireReadyForBootstrap bool
	// StartupMethods names the RPC methods served before MarkReady: the
	// process-lifecycle calls a launcher makes while the backend is still
	// starting. Each must be safe on an App whose Start has not finished.
	StartupMethods []string
	// WaitForActivation keeps client requests outside an uncommitted supervisor
	// trial. Only the read-only health endpoint remains available. In particular,
	// credential renewal must not escape a database that could be rolled back.
	WaitForActivation func(context.Context) error

	// Harness announces harness/soak mode in the bootstrap manifest.
	// internal/boot sets it exactly where it registers the Harness RPC
	// receiver, so "the manifest says harness" and "the harness methods
	// exist on this wire" can never disagree. It is a mode announcement,
	// not an authorization: the receiver stays LocalOnly regardless.
	Harness bool
	// PageMarker authenticates the harness page identity. Empty is valid for
	// ordinary boots, which do not expose the harness bridge.
	PageMarker string

	// ThreadToolsOlderThan, a thread peer protocol generation
	// (CapabilityThreadTools or a later one), drops it and every later
	// generation from the hello frame so this backend stands in for a build
	// that predates it. Empty advertises them all. Test isolation only:
	// internal/boot sets CapabilityThreadTools from diagenv.HarnessOldPeer and
	// only on a harness boot, which is what an end-to-end test needs to
	// reach the thread_unsupported refusal.
	ThreadToolsOlderThan string

	// OmitRunMembersOnSight leaves CapabilityRunMembersOnSight
	// out of the hello frame, so this backend stands in for a build that
	// predates it. Test isolation only: internal/boot sets it on a harness boot
	// standing in for v0.0.19 (diagenv.HarnessOlderComputer), whose App
	// also groups by the absorbed rule (app.IsolationConfig).
	OmitRunMembersOnSight bool

	// OmitWorkflowRemote leaves CapabilityWorkflowRemote out of the hello
	// frame, so this backend stands in for a build that predates remote
	// workflow execution. Test isolation only: internal/boot sets it on the same
	// harness boot as OmitRunMembersOnSight.
	OmitWorkflowRemote bool

	// CrossOriginIsolate makes every asset response carry
	// cross-origin isolation headers (COOP/COEP/CORP) so the SPA runs
	// crossOriginIsolated and measureUserAgentSpecificMemory works.
	// Diagnostic opt-in (AGENT_OVERFLOW_RENDERER_DIAG): COEP blocks
	// remote subresources while on. See WriteCrossOriginIsolationHeaders.
	CrossOriginIsolate bool

	// DevAssetProxy marks a boot whose AssetHandler forwards to a live
	// Vite dev server instead of serving the embedded bundle. It picks
	// CSPDevServer over CSPProduction, once, in New: the strict/relaxed
	// split is a boot-mode decision, never a per-request one. internal/boot
	// sets it from the same condition that built the proxy handler, so
	// the two can never disagree about which bundle is being served.
	DevAssetProxy bool

	// HTTPReadHeaderTimeout, HTTPReadTimeout, HTTPWriteTimeout,
	// HTTPIdleTimeout map onto net/http.Server fields. Zero values
	// pick safe defaults documented in New().
	HTTPReadHeaderTimeout time.Duration
	HTTPReadTimeout       time.Duration
	HTTPWriteTimeout      time.Duration
	HTTPIdleTimeout       time.Duration
}

// Server is the HTTP+WS transport. The HTTP side serves the SPA + a
// bootstrap manifest; the WS side handles RPC and event push.
type Server struct {
	cfg Config

	// mu guards main / loopback / addr / formerSrvs / originPatterns.
	// Held briefly during Rebind so a concurrent Addr() reader sees a
	// coherent value.
	mu   sync.Mutex
	main *endpoint
	// loopback is the 127.0.0.1 listener on main's port while main is
	// the IPv4 wildcard. Loopback clients keep connecting to it, so a
	// move between the two hosts never closes the socket they queue on.
	loopback *endpoint
	addr     string

	// bindTCP binds one socket for bindListener. Tests replace it to
	// hold accepts or to stand a loopback socket in for the wildcard.
	bindTCP func(ctx context.Context, network, addr string, sharePort bool) (net.Listener, error)

	// originPatterns is the live WS origin allow-list, mirroring
	// Config.OriginPatterns at boot and updated atomically by Rebind so
	// a LAN-bind toggle can flip the allow-list at the same moment as
	// the listener swap. Empty means "InsecureSkipVerify": appropriate
	// for loopback (no browser origin to compare against). Guarded by mu.
	originPatterns []string

	// canonicalHost is the live copy of Config.CanonicalHost, lower-cased
	// once, rotated by SetCanonicalHost when the user changes the domain.
	// Guarded by mu, like the allow-list beside it and for the same
	// reason: both are read per request and written from a settings call.
	canonicalHost string

	// auxHosts are the extra Host header names the guard admits because
	// an AUXILIARY LISTENER is addressed by them: the tailnet node's
	// MagicDNS name and its tailnet addresses. Rotated by
	// SetAuxiliaryHosts, cleared when that listener goes away. Guarded by
	// mu for the same reason as the two names above it.
	auxHosts []string

	// auxListeners are the caller-owned listeners currently attached
	// (auxlistener.go). Guarded by mu; Shutdown detaches whatever is
	// still here.
	auxListeners []*AuxListener

	// formerSrvs are http.Servers retired by Rebind that are still
	// draining hijacked WS connections. We keep them around so existing
	// clients keep working after the bind toggle, and Close them on
	// final Server.Shutdown to bound the leak window. The slice is
	// guarded by mu.
	//
	// Two bounding mechanisms keep the slice from unbounded growth:
	//  - on Rebind, if the slice exceeds MaxRetainedFormerSrvs we
	//    force-Close the oldest entry and remove it. Hard cap.
	//  - the deferred Shutdown goroutine that retires an old server
	//    naturally drops it from the slice when the graceful shutdown
	//    completes: so a healthy app drains the slice without ever
	//    hitting the cap.
	formerSrvs []*http.Server

	// rebindMu serialises Rebind calls so two concurrent toggles can't
	// race each other into a torn listener+server pair. Separate from
	// mu so Addr() reads aren't blocked behind a slow rebind.
	rebindMu sync.Mutex

	// cred is this launch's page credential: the session token clients
	// that are not browsers present, plus the one-time page tickets that
	// buy a browser its HttpOnly cookie. See credential.go.
	cred *Credential

	// launchID identifies this boot to a client that must not reuse
	// state minted against a previous one (the SPA's notification
	// replay checkpoint). Opaque and non-credential: it is published in
	// the manifest precisely so nothing else has to be.
	launchID string

	// tlsConfig is what an accepted TLS connection is served with, built
	// once in New from Config.Certificates and nil when there is no
	// source at all. The struct is immutable afterwards and shared by
	// every bind (a Rebind changes which address answers) but the
	// certificate it resolves is read per handshake out of the source, so
	// a renewal or a first issuance takes effect WITHOUT a rebind.
	tlsConfig *tls.Config

	// csp is the one Content-Security-Policy every response on this
	// server carries, resolved from Config.DevAssetProxy in New and
	// immutable afterwards. Rebind does not revisit it: swapping the
	// listener changes where the bundle is reachable from, never which
	// bundle it is.
	csp ContentSecurityPolicy

	// rootCtx + rootCancel scope every connection's lifetime to the
	// server. Shutdown cancels rootCtx so live readLoops exit
	// promptly even when the WS itself is idle. Rebind deliberately
	// reuses this context so a re-bind doesn't kill existing WS
	// connections: only Shutdown should terminate them.
	rootCtx    context.Context
	rootCancel context.CancelCauseFunc

	// serveErr surfaces async errors from the listener goroutine.
	// Buffered 1 so a single failure can be observed without a
	// reader; subsequent errors drop.
	serveErr chan error

	// handlers joins every serve loop and tracked handler (trackHandler).
	// Shutdown waits for it and never stops it.
	handlers  workgroup.Group
	stopOnce  sync.Once
	startOnce sync.Once
	startErr  error
	// shutDown flips true once Shutdown begins. Rebind checks this so
	// a rebind racing a concurrent Shutdown drops cleanly rather than
	// installing a fresh listener that nobody will ever close.
	shutDown atomic.Bool

	ready atomic.Bool
	// startupProgress is what a not-ready bootstrap reports. Nil until the
	// boot sets any, which keeps the bare 503 (startup_progress.go).
	startupProgress atomic.Pointer[startupprogress.Progress]
	// bootFailures is what every hello reports as the boot's failed phases
	// (StartupReporter.BootPhaseFailed). Nil while none has failed.
	bootFailures atomic.Pointer[[]BootFailure]
	// startupMethods is Config.StartupMethods as a set, fixed at New.
	startupMethods map[string]bool

	startupFailed atomic.Bool
	// migrationsPending is the refusal a backend started to refuse pending
	// migrations answers instead of the startup failure (MarkMigrationsPending).
	migrationsPending atomic.Pointer[startupprogress.MigrationsPending]

	// sessionConns is the live-session registry: which upgraded sockets
	// carry which durable session, and how to close them. Built at New
	// and never replaced, because a Rebind must not lose track of the
	// connections it is deliberately keeping alive.
	sessionConns *SessionConns

	// Per-peer request budgets for the credential surfaces. Built at New
	// and never replaced: a Rebind changes which address the server
	// answers on, not how much work one peer may ask for, and rebuilding
	// them would hand every peer a fresh burst on a LAN-bind toggle.
	// Deliberately absent for /healthz and the SPA assets: see
	// ratelimit.go.
	bootstrapLimit *rateLimiter
	pageURLLimit   *rateLimiter
	authLimit      *rateLimiter
	transferLimit  *rateLimiter

	// wsTickets holds the single-use tickets minted at AuthTicketPath and
	// spent on the upgrade. Server-owned rather than Credential-owned
	// because a ticket names a session, and a session outlives no launch
	// but belongs to none either.
	wsTickets *ticketBook

	// The two attachment transfer books (attachmentroutes.go). TWO, not
	// one: a download ticket is minted by a `threads:read` call and an
	// upload ticket by an `attachments:write` one, so a single book would
	// make "can this ticket be presented at the other route" a property of
	// its subject parsing rather than of which book holds it. Separate
	// books make the confusion unrepresentable, cost one field, and let
	// the bounds move independently if reading and writing ever have
	// different shapes of traffic.
	attachmentDownloadTickets *ticketBook
	attachmentUploadTickets   *ticketBook
	// forgeAttachmentTickets is a THIRD book, not a reuse of the
	// download one: a ticket minted for a thread-owned attachment and a
	// ticket minted for a forge cache entry admit different things, and
	// one book would mean a subject minted for either decoding at both.
	forgeAttachmentTickets *ticketBook
	// localImageTickets is a fourth, for the same reason: a resolved
	// local image's content id is not a forge cache id or a thread
	// attachment, and no ticket minted for one may decode at another.
	localImageTickets *ticketBook
	// dictationTickets is a fifth: a recording piece is not an attachment,
	// and its ticket is minted by a `threads:operate` call.
	dictationTickets *ticketBook
	// speechTickets is a sixth: a section to read aloud is none of the
	// above, and its ticket is minted by a `threads:operate` call.
	speechTickets *ticketBook
	// trackerUploadTickets and trackerDownloadTickets are the tracker
	// routes' (trackerroutes.go): a ticket's file is no thread's, and the
	// upload is minted by a `tracker:operate` call, the download by a
	// `tracker:read` one.
	trackerUploadTickets   *ticketBook
	trackerDownloadTickets *ticketBook
	// trackerStall is the tracker download's stall window
	// (TransferStallWindow) and trackerUploadWindow an upload's transfer
	// window for its size (AttachmentTransferWindowFor); fields so a test
	// can shorten them.
	trackerStall        time.Duration
	trackerUploadWindow func(size int64) time.Duration
}

// MaxFrontendTimingMs is the longest Config.FrontendTiming value: the page
// arms each timer with setTimeout, whose delay is a signed 32-bit count of
// milliseconds, so a longer one wraps and fires at once.
const MaxFrontendTimingMs = 1<<31 - 1

// New constructs a Server. Generates a token if one wasn't provided.
// Does not start listening: caller invokes Start.
func New(cfg Config) (*Server, error) {
	if cfg.Dispatcher == nil {
		return nil, fmt.Errorf("transport: Config.Dispatcher is required")
	}
	if cfg.EventBus == nil {
		return nil, fmt.Errorf("transport: Config.EventBus is required")
	}
	if cfg.BindAddr == "" {
		cfg.BindAddr = "127.0.0.1"
	}
	if cfg.Port < 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("transport: Config.Port %d out of range", cfg.Port)
	}
	// The server keeps its own copy: a later write to the caller's map is
	// never served, and an empty map is no timing at all.
	cfg.FrontendTiming = maps.Clone(cfg.FrontendTiming)
	if len(cfg.FrontendTiming) == 0 {
		cfg.FrontendTiming = nil
	}
	if cfg.FrontendTiming != nil && !cfg.Harness {
		return nil, fmt.Errorf("transport: Config.FrontendTiming is served only by a harness boot (Config.Harness)")
	}
	if cfg.ProtocolVersion < 0 {
		return nil, fmt.Errorf("transport: Config.ProtocolVersion must be non-negative, got %d", cfg.ProtocolVersion)
	}
	if cfg.HarnessPageProtocolVersion < 0 {
		return nil, fmt.Errorf("transport: Config.HarnessPageProtocolVersion must be non-negative, got %d", cfg.HarnessPageProtocolVersion)
	}
	if cfg.HarnessPageProtocolVersion != 0 && !cfg.Harness {
		return nil, fmt.Errorf("transport: Config.HarnessPageProtocolVersion is served only by a harness boot (Config.Harness)")
	}
	for name, ms := range cfg.FrontendTiming {
		if strings.TrimSpace(name) == "" || ms <= 0 || ms > MaxFrontendTimingMs {
			return nil, fmt.Errorf("transport: Config.FrontendTiming %q needs a name and a duration of 1 to %dms, got %dms", name, MaxFrontendTimingMs, ms)
		}
	}
	if cfg.HTTPReadHeaderTimeout == 0 {
		cfg.HTTPReadHeaderTimeout = 10 * time.Second
	}
	if cfg.HTTPReadTimeout == 0 {
		cfg.HTTPReadTimeout = 60 * time.Second
	}
	if cfg.HTTPWriteTimeout == 0 {
		cfg.HTTPWriteTimeout = 60 * time.Second
	}
	if cfg.HTTPIdleTimeout == 0 {
		cfg.HTTPIdleTimeout = 120 * time.Second
	}
	cred, err := NewCredential(cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("transport: generate credential: %w", err)
	}
	launchID, err := NewToken()
	if err != nil {
		return nil, fmt.Errorf("transport: generate launch id: %w", err)
	}
	// Copy origin patterns so a caller mutating the Config slice after
	// New can't reach into the live allow-list. The mu-guarded mirror
	// is the only source of truth at handshake time; Config.OriginPatterns
	// is read once here and never again.
	var originPatterns []string
	if len(cfg.OriginPatterns) > 0 {
		originPatterns = append(originPatterns, cfg.OriginPatterns...)
	}
	csp := CSPProduction
	if cfg.DevAssetProxy {
		csp = CSPDevServer
	}
	s := &Server{
		cfg:            cfg,
		cred:           cred,
		launchID:       launchID,
		csp:            csp,
		tlsConfig:      serverTLSConfig(cfg.Certificates),
		originPatterns: originPatterns,
		canonicalHost:  normalizeCanonicalHost(cfg.CanonicalHost),
		serveErr:       make(chan error, 1),
		sessionConns:   newSessionConns(),
		bootstrapLimit: newRateLimiter("/bootstrap.json", bootstrapRateLimit),
		pageURLLimit:   newRateLimiter(PageURLPath, pageURLRateLimit),
		authLimit:      newRateLimiter("/auth", authRateLimit),
		transferLimit:  newRateLimiter("/transfers", rateLimit{burst: 240, perSecond: 64}),
		wsTickets:      newSubjectTicketBook(maxOutstandingWSTickets, maxWSTicketsPerSession, wsTicketTTL),

		attachmentDownloadTickets: newTicketBook(maxOutstandingAttachmentTickets, attachmentTicketTTL),
		attachmentUploadTickets:   newTicketBook(maxOutstandingAttachmentTickets, attachmentTicketTTL),
		forgeAttachmentTickets:    newTicketBook(maxOutstandingAttachmentTickets, attachmentTicketTTL),
		localImageTickets:         newTicketBook(maxOutstandingAttachmentTickets, attachmentTicketTTL),
		dictationTickets:          newTicketBook(maxOutstandingAttachmentTickets, attachmentTicketTTL),
		speechTickets:             newTicketBook(maxOutstandingAttachmentTickets, SpeechTicketTTL),
		trackerUploadTickets:      newTicketBook(maxOutstandingAttachmentTickets, attachmentTicketTTL),
		trackerDownloadTickets:    newTicketBook(maxOutstandingAttachmentTickets, attachmentTicketTTL),
		trackerStall:              TransferStallWindow,
		trackerUploadWindow:       AttachmentTransferWindowFor,

		bindTCP: listenTCPSharing,
	}
	if !cfg.RequireReadyForBootstrap {
		s.ready.Store(true)
	}
	s.startupMethods = make(map[string]bool, len(cfg.StartupMethods))
	for _, name := range cfg.StartupMethods {
		s.startupMethods[name] = true
	}
	return s, nil
}

// Start begins listening. Returns when the listener is bound: caller
// can then read Addr() to discover the resolved address. The HTTP
// server itself is served on a goroutine; async listener errors are
// surfaced via ServeErr().
//
// Start is a one-shot: a second call (after a successful or failed
// first) returns an error rather than installing a parallel listener.
// Use a fresh Server to re-bind.
func (s *Server) Start() error {
	called := false
	s.startOnce.Do(func() {
		called = true
		s.startErr = s.start()
	})
	if !called {
		return fmt.Errorf("transport: Server.Start already called")
	}
	return s.startErr
}

func (s *Server) start() error {
	// rootCtx is the server's lifetime root: Start is called by the
	// process entry point, which hands it no context.
	rootCtx, rootCancel := context.WithCancelCause(context.Background())
	main, loopback, err := s.listen(rootCtx)
	if err != nil {
		rootCancel(err)
		return err
	}
	s.rootCtx, s.rootCancel = rootCtx, rootCancel

	main.srv = s.buildHTTPServer()
	if loopback != nil {
		loopback.srv = s.buildHTTPServer()
	}
	s.mu.Lock()
	s.main = main
	s.loopback = loopback
	s.addr = main.tcp.Addr().String()
	s.mu.Unlock()

	s.serve(main)
	if loopback != nil {
		s.serve(loopback)
	}
	return nil
}

// listen binds the configured address. When the caller asked for a
// specific port as a *preference* (Config.EphemeralPortFallback) and
// the host refuses that port specifically, it retries exactly once on
// an ephemeral port and says so in the log. There is no loop: the
// second bind either succeeds or the whole Start fails carrying both
// errors. The caller learns where it actually landed from Addr():
// internal/boot uses that to re-persist the pinned port.
func (s *Server) listen(ctx context.Context) (main, loopback *endpoint, err error) {
	addr := net.JoinHostPort(s.cfg.BindAddr, strconv.Itoa(s.cfg.Port))
	main, loopback, _, err = s.bindAt(ctx, addr, nil)
	if err == nil {
		return main, loopback, nil
	}
	if !s.cfg.EphemeralPortFallback || s.cfg.Port == 0 || !portUnavailable(err) {
		return nil, nil, fmt.Errorf("transport: listen %s: %w", addr, err)
	}

	ephemeral := net.JoinHostPort(s.cfg.BindAddr, "0")
	log.Printf("transport: listen %s: %v — retrying on an ephemeral port", addr, err)
	main, loopback, _, retryErr := s.bindAt(ctx, ephemeral, nil)
	if retryErr != nil {
		return nil, nil, fmt.Errorf("transport: listen %s: %w (after %s: %v)", ephemeral, retryErr, addr, err)
	}
	log.Printf("transport: bound %s instead of %s", main.tcp.Addr(), addr)
	return main, loopback, nil
}

// endpoint is one bound socket and the http.Server accepting on it.
type endpoint struct {
	// tcp is the socket itself, the handle for its address and options.
	tcp net.Listener
	// ln is what srv accepts from: tcp, or its same-port TLS wrapper.
	ln  net.Listener
	srv *http.Server
}

// loopbackIPv4 is the host the loopback socket beside a wildcard bind
// binds. It is the host the embedded webview and local clients dial.
const loopbackIPv4 = "127.0.0.1"

// wildcardIPv4 reports whether host is the IPv4 unspecified address, the
// one bind host that also receives loopback connections.
func wildcardIPv4(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr == netip.IPv4Unspecified()
}

// listenerPort returns the port ep is bound to as a string.
func listenerPort(ep *endpoint) string {
	_, port, err := net.SplitHostPort(ep.tcp.Addr().String())
	if err != nil {
		return ""
	}
	return port
}

// bindListener is the ONE place this server acquires a listener: the
// bind plus the same-port TLS wrap when a certificate is configured
// (tlssniff.go). Every path that binds goes through it (boot, the
// ephemeral fallback and a rebind) so a listener that terminated TLS
// cannot be replaced by one that quietly does not. A client pinning the
// certificate would read that as the backend disappearing, and only on
// the paths a user reaches by toggling LAN access.
//
// beside, when set, is this server's own loopback socket on the same
// port, which the new wildcard socket must bind next to without either
// closing (sharePort, shareport_linux.go).
//
// A build without remote access binds loopback only: it refuses any other
// requested host. listenTCP refuses a loopback request the kernel did not
// bind to loopback, in every build.
func (s *Server) bindListener(ctx context.Context, addr string, beside *endpoint) (*endpoint, error) {
	network := "tcp"
	host, _, _ := net.SplitHostPort(addr)
	if !buildvariant.RemoteAccess && !loopbackIP(host) {
		return nil, fmt.Errorf("transport: bind %s: %w", addr, buildvariant.ErrRemoteAccessUnavailable)
	}
	if net.ParseIP(host).To4() != nil {
		// Go may promote 0.0.0.0 to an IPv6 dual-stack socket. WSL
		// forwards that family to Windows ::1, stranding IPv4 clients.
		network = "tcp4"
	}
	if beside != nil {
		if err := sharePort(beside.tcp); err != nil {
			return nil, fmt.Errorf("transport: bind %s beside %s: %w", addr, beside.tcp.Addr(), err)
		}
	}
	inner, err := s.bindTCP(ctx, network, addr, beside != nil)
	if err != nil {
		if beside != nil {
			if unshareErr := unsharePort(beside.tcp); unshareErr != nil {
				return nil, fmt.Errorf("%w (restoring %s's exclusive port also failed: %v)", err, beside.tcp.Addr(), unshareErr)
			}
		}
		return nil, err
	}
	return &endpoint{tcp: inner, ln: sniffTLS(inner, s.tlsConfig, s.cfg.HTTPReadHeaderTimeout)}, nil
}

// requireLoopbackBound closes ln and refuses it unless the kernel reports
// it bound to a loopback address. In a build without remote access the
// refusal is ErrRemoteAccessUnavailable.
func requireLoopbackBound(addr string, ln net.Listener) error {
	if loopbackListener(ln) {
		return nil
	}
	refusal := fmt.Errorf("transport: %s bound as %s, which is not loopback", addr, ln.Addr())
	if !buildvariant.RemoteAccess {
		refusal = fmt.Errorf("%w: %w", refusal, buildvariant.ErrRemoteAccessUnavailable)
	}
	if err := ln.Close(); err != nil {
		return fmt.Errorf("%w, and closing it failed: %w", refusal, err)
	}
	return refusal
}

// loopbackListener reports whether the kernel bound ln to a loopback
// address. A listener that is not TCP, such as a tailnet one, is not.
func loopbackListener(ln net.Listener) bool {
	bound, ok := ln.Addr().(*net.TCPAddr)
	return ok && bound.IP.IsLoopback()
}

// loopbackIP reports whether host is a literal loopback address. A name
// is refused: what it resolves to is not this function's to know.
func loopbackIP(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// explicitPortAttempts bounds how often ListenTCP re-probes when another
// process takes the probed port between the probe and the explicit bind.
const explicitPortAttempts = 4

// ListenTCP binds a listener that a Windows process may reach through WSL's
// localhost forwarding. Inside WSL a port-0 request binds an explicit port
// the kernel has just reported free instead: WSL 2.7.x under virtioproxy
// forwards a listener to Windows only when it tracks the bind, and it misses
// port-0 binds made from a thread other than the process leader, which a Go
// goroutine usually is (microsoft/WSL#41039, fixed in WSL 2.9.9). Elsewhere,
// and for an explicit port, it is net.Listen.
func ListenTCP(network, addr string) (net.Listener, error) {
	return listenTCP(network, addr, platform.IsWSL(), func(network, addr string) (net.Listener, error) {
		return net.Listen(network, addr)
	})
}

// listenTCPSharing is ListenTCP for the server's own sockets. sharePort
// binds a socket that may sit beside this server's own socket on the same
// port (shareport_linux.go).
func listenTCPSharing(ctx context.Context, network, addr string, sharePort bool) (net.Listener, error) {
	config := net.ListenConfig{}
	if sharePort {
		config.Control = sharePortControl
	}
	return listenTCP(network, addr, platform.IsWSL(), func(network, addr string) (net.Listener, error) {
		return config.Listen(ctx, network, addr)
	})
}

// A literal loopback request must come back bound to loopback, or the
// listener is closed and refused: WSL virtioproxy has been seen to turn a
// fixed 127.0.0.1 bind into one on every interface, which would serve a
// loopback-only backend (LAN access off, an isolated instance) to the
// network.
func listenTCP(network, addr string, wsl bool, listen func(network, addr string) (net.Listener, error)) (net.Listener, error) {
	ln, err := listenTCPPort(network, addr, wsl, listen)
	if err != nil {
		return nil, err
	}
	if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil && loopbackIP(host) {
		if err := requireLoopbackBound(addr, ln); err != nil {
			return nil, err
		}
	}
	return ln, nil
}

func listenTCPPort(network, addr string, wsl bool, listen func(network, addr string) (net.Listener, error)) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if !wsl || err != nil || port != "0" {
		return listen(network, addr)
	}
	for range explicitPortAttempts {
		probe, err := listen(network, addr)
		if err != nil {
			return nil, err
		}
		_, chosen, err := net.SplitHostPort(probe.Addr().String())
		if closeErr := probe.Close(); closeErr != nil {
			return nil, fmt.Errorf("release probed port %s: %w", probe.Addr(), closeErr)
		}
		if err != nil {
			return nil, fmt.Errorf("read probed port %s: %w", probe.Addr(), err)
		}
		ln, err := listen(network, net.JoinHostPort(host, chosen))
		if err == nil || !addrInUse(err) {
			return ln, err
		}
	}
	return nil, fmt.Errorf("bind %s: %d probed ports were taken before they could be bound", addr, explicitPortAttempts)
}

// portUnavailable reports whether a bind error is attributable to the
// port rather than the bind address: the port is held by someone else
// (EADDRINUSE) or reserved to a privileged process (EACCES). Every
// other failure (an address this host does not own, a malformed one)
// would fail the same way on port 0, so retrying it would only bury
// the real cause. The errno set is per-GOOS (porterr_unix.go /
// porterr_windows.go): Windows surfaces WSAEADDRINUSE/WSAEACCES, which
// errors.Is does not match against the POSIX names.
func portUnavailable(err error) bool {
	return matchesErrno(err, portUnavailableErrnos)
}

// addrInUse reports whether a bind error is "somebody already holds this
// address" (EADDRINUSE / WSAEADDRINUSE): the strictly narrower half of
// portUnavailable. listenTCP re-probes only on it, because a probed
// port someone else took is the one failure a new probe can cure.
func addrInUse(err error) bool {
	return matchesErrno(err, addrInUseErrnos)
}

func matchesErrno(err error, errnos []syscall.Errno) bool {
	for _, errno := range errnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// buildHTTPServer constructs an http.Server with the same handler /
// timeouts / BaseContext used at boot. Extracted so Rebind can spin up
// a parallel server pointing at a fresh listener while the old one
// keeps draining hijacked WS connections.
//
// Loopback paths (/bootstrap.json, /ws) are wrapped in a Host-header
// guard that fires while the live LISTEN ADDRESS is loopback. Loopback
// binding is not by itself a boundary: a foreign origin whose DNS name
// resolves to 127.0.0.1 can navigate the user to
// http://that.name:<our-port>/bootstrap.json, and the request arrives
// over the loopback interface like any other, carrying that name as its
// Host and its origin as the document's. Requiring a loopback Host
// (loopback.HostHeader, which refuses names precisely for this) makes
// the guard about who is asking rather than about which interface the
// packets crossed. The one exception is the configured canonical
// domain. On LAN bind it is a pass-through: origin validation already
// covers the WS handshake, and HTTP callers from the LAN reach the
// server by its LAN host. See loopbackHostGuard.
func (s *Server) buildHTTPServer() *http.Server {
	mux := http.NewServeMux()
	// Rate limiting sits OUTSIDE the host guard on the three credential
	// surfaces, so a peer over budget is refused before any other work is
	// done for it. /ws is not limited here: a WebSocket is one upgrade per
	// long-lived connection, and the request that carries the credential
	// is the same one that starts the connection; the budget that matters
	// for it is the ticket exchange that precedes it. /healthz and the
	// assets are never limited (ratelimit.go says why).
	// The routes a shell page fetches cross-origin carry the CORS answer
	// for that ONE origin (shellorigin.go). It is composed OUTSIDE the
	// rate limiter on purpose: a preflight carries no credential and does
	// no work, and a shell whose preflights were being throttled would
	// fail in a way nothing on the page could explain. The /ws upgrade is
	// deliberately absent: a WebSocket handshake is not subject to CORS,
	// and `OriginAllowed` is what admits the shell there.
	mux.HandleFunc(BootstrapPath, timedRoute(stepBootstrap, withShellCORS(http.MethodGet,
		rateLimited(s.bootstrapLimit, s.loopbackHostGuard(s.handleBootstrap)))))
	mux.HandleFunc(WSPath, s.loopbackHostGuard(s.handleWS))
	mux.HandleFunc(PageURLPath,
		rateLimited(s.pageURLLimit, s.loopbackHostGuard(s.handlePageURL)))
	mux.HandleFunc(HealthPath, timedRoute(stepHealth, s.loopbackHostGuard(s.handleHealthz)))
	// The credential routes share ONE budget, deliberately: they are
	// alternative ways for the same peer to ask this backend for a
	// credential, so a peer that has exhausted its patience on one must
	// not simply move to the next.
	if s.cfg.AuthEndpoints != nil {
		mux.HandleFunc(NearbyPairPath, withShellCORS(http.MethodPost,
			rateLimited(s.authLimit, s.loopbackHostGuard(s.handleNearbyPair))))
		mux.HandleFunc(AuthPairPath, timedRoute(stepPairRoute, withShellCORS(http.MethodPost,
			rateLimited(s.authLimit, s.loopbackHostGuard(s.handleAuthPair)))))
		mux.HandleFunc(AuthTokenRecoverPath, timedRoute(stepRenewRoute, withShellCORS(http.MethodPost,
			rateLimited(s.authLimit, s.loopbackHostGuard(s.handleAuthToken)))))
		mux.HandleFunc(AuthTokenPath, timedRoute(stepRenewRoute, withShellCORS(http.MethodPost,
			rateLimited(s.authLimit, s.loopbackHostGuard(s.handleAuthToken)))))
		// Registered whenever the identity seam exists, not whenever a
		// passkey could be used: availability depends on a setting the owner
		// edits while the process runs, and a route that appeared and
		// vanished with it would make a rebind part of changing a domain.
		// Unavailable is an ANSWER here (`passkey_unavailable`), which is
		// also the only one a client can explain.
		mux.HandleFunc(AuthPasskeyBeginPath, withShellCORS(http.MethodPost,
			rateLimited(s.authLimit, s.loopbackHostGuard(s.handlePasskeyBegin))))
		mux.HandleFunc(AuthPasskeyFinishPath, withShellCORS(http.MethodPost,
			rateLimited(s.authLimit, s.loopbackHostGuard(s.handlePasskeyFinish))))
	}
	// The attachment byte routes. Registered unconditionally, like every
	// route above that answers a ticket rather than a credential: the
	// seam is late-bound (the attachment store opens during the App's
	// startup, after this config is built), so gating registration on it
	// would mean a boot whose routes depended on when the mux happened to
	// be built. With no seam they answer the same 404 a spent ticket gets.
	//
	// No rate limiter, deliberately: the ticket is minted by an
	// authorized RPC and spent once, so there is no request a peer can
	// repeat for free. No Origin allow-list either; both decisions are
	// argued at the top of attachmentroutes.go and recorded in the
	// internal/surfaces rows.
	//
	// Both patterns are METHOD-QUALIFIED, so the mux itself answers 405 to
	// an OPTIONS request and a browser reads that as a refused preflight:
	// the transfer then never starts. Each therefore registers its own
	// OPTIONS pattern, which answers the preflight for an admitted origin
	// and the listener's ordinary 404 for anything else.
	mux.HandleFunc(AttachmentDownloadPath, withShellCORS(http.MethodGet,
		s.loopbackHostGuard(s.handleAttachmentDownload)))
	mux.HandleFunc(AttachmentDownloadPreflightPath, shellPreflightHandler(http.MethodGet))
	mux.HandleFunc(AttachmentUploadPath, withShellCORS(http.MethodPut,
		s.loopbackHostGuard(s.handleAttachmentUpload)))
	mux.HandleFunc(AttachmentUploadPreflightPath, shellPreflightHandler(http.MethodPut))
	// The forge-attachment read, same admission and same subtree. Its
	// literal `forge` segment is strictly more specific than the
	// download route's {threadID}, so the mux prefers it for a path both
	// patterns match and neither registration conflicts with the other.
	mux.HandleFunc(ForgeAttachmentDownloadPath, withShellCORS(http.MethodGet,
		s.loopbackHostGuard(s.handleForgeAttachmentDownload)))
	mux.HandleFunc(ForgeAttachmentDownloadPreflightPath, shellPreflightHandler(http.MethodGet))
	// The local-image read, same admission, same subtree, and the same
	// literal-segment precedence over the download route.
	mux.HandleFunc(LocalImageDownloadPath, withShellCORS(http.MethodGet,
		s.loopbackHostGuard(s.handleLocalImageDownload)))
	mux.HandleFunc(LocalImageDownloadPreflightPath, shellPreflightHandler(http.MethodGet))
	// Recording pieces for dictation, same admission and subtree.
	mux.HandleFunc(DictationUploadPath, withShellCORS(http.MethodPut,
		s.loopbackHostGuard(s.handleDictationUpload)))
	mux.HandleFunc(DictationUploadPreflightPath, shellPreflightHandler(http.MethodPut))
	// Read-aloud audio, same admission and subtree, and the local-image
	// route's literal-segment precedence over the download route.
	mux.HandleFunc(SpeechDownloadPath, withShellCORS(http.MethodGet,
		s.loopbackHostGuard(s.handleSpeechDownload)))
	mux.HandleFunc(SpeechDownloadPreflightPath, shellPreflightHandler(http.MethodGet))
	// The tracker routes, same admission and subtree, and the local-image
	// route's literal-segment precedence over the download route.
	mux.HandleFunc(TrackerUploadPath, withShellCORS(http.MethodPut,
		s.loopbackHostGuard(s.handleTrackerUpload)))
	mux.HandleFunc(TrackerUploadPreflightPath, shellPreflightHandler(http.MethodPut))
	mux.HandleFunc(TrackerDownloadPath, withShellCORS(http.MethodGet,
		s.loopbackHostGuard(s.handleTrackerDownload)))
	mux.HandleFunc(TrackerDownloadPreflightPath, shellPreflightHandler(http.MethodGet))
	// The bundle routes. Registered unconditionally for the reason the
	// attachment pair is: a route whose presence depended on when the mux
	// happened to be built would be a boot whose shape varies. With no
	// Config.Bundle they answer the same 404 a caller with no session
	// gets.
	//
	// No rate limiter. Both demand a live paired session plus its device
	// proof, so there is no request an unadmitted caller can repeat for
	// free, and the one client that IS admitted asks at most twice per
	// update. Method-qualified for the same reason as the attachment
	// pair, so each brings its own OPTIONS pattern.
	mux.HandleFunc(BundleManifestPath, withShellCORS(http.MethodGet,
		s.loopbackHostGuard(s.handleBundleManifest)))
	mux.HandleFunc(BundleManifestPreflightPath, shellPreflightHandler(http.MethodGet))
	mux.HandleFunc(BundleArchivePath, withShellCORS(http.MethodGet,
		s.loopbackHostGuard(s.handleBundleArchive)))
	mux.HandleFunc(BundleArchivePreflightPath, shellPreflightHandler(http.MethodGet))
	// The ticket route needs no AuthEndpoints (it mints from the session
	// the caller already holds) so it is registered whenever a session
	// can be resolved at all.
	if s.cfg.Sessions != nil {
		mux.HandleFunc(AuthTicketPath, timedRoute(stepTicketRoute, withShellCORS(http.MethodPost,
			rateLimited(s.authLimit, s.loopbackHostGuard(s.handleAuthTicket)))))
	}
	if s.cfg.CDPTunnel != nil {
		mux.HandleFunc(CDPTunnelPath, s.loopbackHostGuard(s.handleCDPTunnel))
	}
	// The attached-backend hops, registered only when this installation
	// attaches to anything. Subtree patterns: the backend id is a path
	// component the handlers read, and each is refused by the same three
	// checks (attachedroutes.go). No rate limiter: every one of them
	// demands the page credential this listener minted, so there is no
	// request an unadmitted caller can repeat for free.
	if s.cfg.AttachedBackends != nil {
		mux.HandleFunc(AttachedWSPrefix, s.loopbackHostGuard(s.handleAttachedWS))
		mux.HandleFunc(AttachedBootstrapPrefix, s.loopbackHostGuard(s.handleAttachedBootstrap))
		mux.HandleFunc(AttachedTransferPrefix, s.loopbackHostGuard(s.handleAttachedTransfer))
	}
	if s.cfg.ThreadTransfers != nil {
		mux.HandleFunc(ThreadTransferPrefix, rateLimited(s.transferLimit, s.loopbackHostGuard(s.handleThreadTransfer)))
	}
	assetH := s.cfg.AssetHandler
	if assetH == nil {
		assetH = http.NotFoundHandler()
	}
	assetFinal := withAssetHeaders(assetH, s.csp)
	if s.cfg.CrossOriginIsolate {
		assetFinal = withCrossOriginIsolation(assetFinal)
	}
	mux.Handle("/", assetFinal)
	return &http.Server{
		Handler:           s.trialGuard(s.readinessGuard(mux)),
		ReadHeaderTimeout: s.cfg.HTTPReadHeaderTimeout,
		ReadTimeout:       s.cfg.HTTPReadTimeout,
		WriteTimeout:      s.cfg.HTTPWriteTimeout,
		IdleTimeout:       s.cfg.HTTPIdleTimeout,
		// Per-conn ctx so Shutdown can cancel handlers in flight.
		// Reused across Rebind: a re-bound server shares the same
		// rootCtx so existing handlers don't see a spurious cancel.
		BaseContext: func(_ net.Listener) context.Context { return s.rootCtx },
	}
}

// readinessGuard refuses every route that reaches App state until
// MarkReady. The bootstrap answers for itself (it reports progress), and
// /healthz, the page URL and the SPA assets name the server rather than
// act on the App, so the page can load and show that it is starting. /ws
// stays open to this machine's processes, whose RPCs the connection gates
// by StartupMethods (conn.go), because the launcher asks a backend it is
// abandoning to stop before that backend is ready. Everything else, the
// credential, transfer, bundle and attached-backend routes and an
// off-host upgrade included, is closed without a response, the shape the
// trial guard uses: a client reads it as a transient network failure and
// retries, never as a refused credential.
func (s *Server) readinessGuard(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.Ready() && !servedBeforeReady(mux, r) {
			panic(http.ErrAbortHandler)
		}
		mux.ServeHTTP(w, r)
	})
}

// servedBeforeReady reports whether a not-ready server serves r. "/" is
// the SPA asset handler.
func servedBeforeReady(mux *http.ServeMux, r *http.Request) bool {
	_, pattern := mux.Handler(r)
	switch pattern {
	case "/", BootstrapPath, HealthPath, PageURLPath:
		return true
	case WSPath:
		return loopback.PeerAddress(r.RemoteAddr)
	}
	return false
}

// rpcBeforeReady refuses a method outside StartupMethods until MarkReady.
// temporarily_unavailable is the retryable answer: the caller may ask
// again once the bootstrap reports ready.
func (s *Server) rpcBeforeReady(method string) *FrameError {
	if s.Ready() || s.startupMethods[method] {
		return nil
	}
	return &FrameError{Code: ErrCodeTemporarilyUnavailable, Message: "backend is starting"}
}

func (s *Server) trialGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != HealthPath && s.cfg.WaitForActivation != nil {
			if err := s.cfg.WaitForActivation(r.Context()); err != nil {
				// The client left or this trial is shutting down. Close without
				// an auth-shaped response: older clients treat HTTP failures as
				// evidence that their stored credentials have been revoked.
				panic(http.ErrAbortHandler)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackHostGuard returns a wrapper that rejects non-loopback Host
// headers when the server is in loopback mode (origin allow-list
// empty). This is a DNS-rebinding defence: without it, any site whose
// DNS name resolves to 127.0.0.1 could navigate a browser at
// /bootstrap.json under that name and read the answer as same-origin.
// Returns 404 (not 403) so a LAN scanner can't fingerprint the
// agent-overflow server vs an arbitrary 127.0.0.1 service.
//
// The mode check reads the live LISTEN ADDRESS under mu, so a
// post-Rebind LAN bind stops gating on Host and rebinding back to
// loopback re-enables the guard for the next request. It read the origin
// allow-list's emptiness until wave 8d, which was the same answer for
// every bind the app performed and the WRONG one twice: a boot that
// honored a persisted LAN preference set no patterns at all, so every
// LAN client was answered 404 until the user toggled the setting again,
// and a canonical domain's origins would have switched the guard off for
// every OTHER name as a side effect of naming one. The bind address is
// what "is this listener shared with the network" always meant.
//
// A CONFIGURED CANONICAL DOMAIN adds exactly ONE accepted name, and
// stays inside the guard rather than switching it off. That is the whole
// point of naming it: a backend the user has named must answer to that
// name (including through a proxy on this machine that terminates TLS
// and forwards to the loopback bind, which sends the domain in the Host
// header and was refused before there was a name to compare it against)
// while every OTHER DNS name is still refused, which is the rebinding
// defence above. See SetCanonicalHost.
func (s *Server) loopbackHostGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Only enforce on a loopback bind. A LAN bind has its own
		// origin-validation story for /ws; HTTP /bootstrap.json on LAN
		// must be reachable from any LAN host the user shares.
		if s.boundToLoopback() {
			if !loopback.HostHeader(r.Host) && !s.hostAdmitted(r.Host) {
				http.NotFound(w, r)
				return
			}
		}
		next(w, r)
	}
}

// boundToLoopback reports whether the live listen address is one only
// this machine can reach. An unresolved address (before Start) answers
// true: the strict branch is the safe one, and no request can arrive on
// a listener that does not exist.
func (s *Server) boundToLoopback() bool {
	addr := s.Addr()
	return addr == "" || loopback.EndpointAuthority(addr)
}

// hostAdmitted reports whether an HTTP Host header names something this
// backend answers to besides the loopback spellings: the configured
// canonical domain, or a name an attached AUXILIARY LISTENER is reached
// by. Never true when neither is configured, so the default posture is
// unchanged.
//
// Both are HOST admissions and nothing more. They decide which Host
// header is answered, never who is authorized: every credential check,
// the origin allow-list and the per-call scope gate are identical for a
// request that arrived on one of these names.
func (s *Server) hostAdmitted(host string) bool {
	name := hostLabel(host)
	if name == "" {
		return false
	}
	s.mu.Lock()
	canonical, aux := s.canonicalHost, s.auxHosts
	s.mu.Unlock()
	if canonical != "" && name == canonical {
		return true
	}
	for _, candidate := range aux {
		if name == candidate {
			return true
		}
	}
	return false
}

// hostLabel folds a Host header to the one spelling the comparisons
// above are made against: no port, no trailing root dot, lower case. An
// empty or unusable header answers empty, which matches no configured
// name.
func hostLabel(host string) string {
	if host == "" {
		return ""
	}
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return normalizeCanonicalHost(host)
}

// SetAuxiliaryHosts rotates the Host header names admitted because an
// auxiliary listener answers to them: for the tailnet node, its MagicDNS
// name and its tailnet addresses. Passing nil or an empty slice removes
// them, which is what a node going away must do: a name that stays
// admitted after the listener behind it is gone is an admission nobody
// can reach and nobody meant to keep.
//
// Like SetCanonicalHost, this binds no listener and closes no socket.
func (s *Server) SetAuxiliaryHosts(names []string) {
	normalized := make([]string, 0, len(names))
	for _, name := range names {
		folded := hostLabel(name)
		if folded == "" {
			continue
		}
		normalized = append(normalized, folded)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(normalized) == 0 {
		s.auxHosts = nil
		return
	}
	s.auxHosts = normalized
}

// AuxiliaryHosts returns the live extra Host names, for the tests (here
// and in internal/app) that pin what this listener currently answers to.
func (s *Server) AuxiliaryHosts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auxHosts...)
}

// SetCanonicalHost rotates the one DNS name this backend answers to
// besides the loopback spellings, without binding a new listener: the
// same shape as SetOriginPatterns, and normally called with it. Empty
// clears the name, which returns the Host guard to loopback-only.
//
// The name is a HOST admission and nothing more: it decides which Host
// header is answered, never who is authorized. Every credential check
// downstream is unchanged.
func (s *Server) SetCanonicalHost(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.canonicalHost = normalizeCanonicalHost(name)
}

// CanonicalHost returns the live canonical domain, or empty.
func (s *Server) CanonicalHost() string { return s.currentCanonicalHost() }

func (s *Server) currentCanonicalHost() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.canonicalHost
}

// normalizeCanonicalHost folds a configured name to the one spelling
// comparisons are made against: trimmed, lower-cased, no trailing root
// dot. Done once at the write rather than per request.
func normalizeCanonicalHost(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

// serve runs srv.Serve(listener) on a tracked goroutine. The first
// async failure is published to serveErr; subsequent failures drop.
// Used both by Start and Rebind.
//
// http.ErrServerClosed (graceful Shutdown) and net.ErrClosed (the
// underlying listener was closed directly, as Rebind retires one) are
// both expected lifecycles, not failures, so they're silently dropped.
func (s *Server) serve(ep *endpoint) {
	s.handlers.Go(func() {
		err := ep.srv.Serve(ep.ln)
		if err == nil || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			return
		}
		log.Printf("transport: http serve: %v", err)
		select {
		case s.serveErr <- err:
		default:
		}
	})
}

// ServeErr returns a channel that delivers async listener failures
// (e.g. unexpected Serve return). Buffered 1; subsequent errors after
// the first are logged but dropped.
func (s *Server) ServeErr() <-chan error { return s.serveErr }

// Shutdown stops accepting new connections, drains in-flight requests
// up to ctx's deadline, and closes the event bus. Idempotent.
//
// Order: cancel root ctx (so live read loops exit promptly), then
// http.Server.Shutdown (drains in-flight HTTP), then force-close any
// http.Servers retired by Rebind (their hijacked WS conns), then
// close the event bus (signals subscribers), then wait for the serve
// goroutine to return.
func (s *Server) Shutdown(ctx context.Context) error {
	var shutdownErr error
	s.stopOnce.Do(func() {
		s.shutDown.Store(true)
		if s.rootCancel != nil {
			s.rootCancel(errServerShutdown)
		}
		s.mu.Lock()
		var current []*http.Server
		for _, ep := range []*endpoint{s.main, s.loopback} {
			if ep != nil {
				current = append(current, ep.srv)
			}
		}
		former := s.formerSrvs
		s.formerSrvs = nil
		s.mu.Unlock()
		var errs []error
		for _, srv := range current {
			errs = append(errs, srv.Shutdown(ctx))
		}
		shutdownErr = errors.Join(errs...)
		// Former servers are already mid-Shutdown from Rebind, but
		// hijacked WS connections on them ignore Shutdown: Close()
		// is what severs those underlying TCP connections so the
		// process can exit. The error is logged but not aggregated;
		// the active server's Shutdown error is what callers care about.
		for _, prev := range former {
			if err := prev.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("transport: close former http server: %v", err)
			}
		}
		// Auxiliary listeners run on http.Servers neither list holds, so
		// they are detached here: before the wait below, which would
		// otherwise sit on serve goroutines nothing had told to stop.
		s.closeAuxListeners()
		if s.cfg.EventBus != nil {
			s.cfg.EventBus.Close()
		}
		s.joinHandlers(ctx)
	})
	return shutdownErr
}

// joinHandlers waits for every handler. The wait is not bounded by ctx: a
// handler still running when the caller tears down what it uses is worse
// than a visible hang. A join that outlasts ctx says so once, with the
// goroutine profile that names what it waits on, and keeps waiting.
func (s *Server) joinHandlers(ctx context.Context) {
	if s.handlers.WaitContext(ctx) == nil {
		return
	}
	log.Printf("transport: shutdown: connection handlers are still running past the drain deadline (%v); waiting for them. Goroutine profile follows.", context.Cause(ctx))
	if err := goroutinedump.WriteAggregated(log.Writer()); err != nil {
		log.Printf("transport: shutdown: %v", err)
	}
	s.handlers.Wait()
}

// trackHandler admits the calling handler to handlers and returns the
// func that ends its membership. handlers is never stopped, so admission
// cannot fail.
func (s *Server) trackHandler() (leave func()) {
	leave, _ = s.handlers.Enter()
	return leave
}

// SetOriginPatterns rotates the WS origin allow-list without binding a
// new listener. Useful when a frontend lifecycle event (e.g. user
// changes the trusted-origins setting) needs to update the policy
// without disrupting the listener. Pass an empty slice to clear the
// allow-list: equivalent to "loopback / InsecureSkipVerify" mode.
//
// Already-upgraded WebSockets are unaffected; origin is a handshake-
// time check, so the new policy applies to subsequent upgrades.
func (s *Server) SetOriginPatterns(patterns []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if patterns == nil {
		s.originPatterns = nil
		return
	}
	s.originPatterns = append([]string(nil), patterns...)
}

// currentOriginPatterns returns a snapshot of the live allow-list
// under mu. The returned slice is safe for the caller to read but must
// not be mutated: the in-server slice is shared.
func (s *Server) currentOriginPatterns() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.originPatterns
}

// Addr returns the resolved listen address (e.g. "127.0.0.1:54321").
// Empty before Start. Updated atomically by Rebind so concurrent
// readers see either the pre-rebind or post-rebind value, never a
// torn string.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Token returns this launch's session credential: the carrier for
// clients that are not browsers. A browser never receives it: it holds
// the page cookie instead (see credential.go).
func (s *Server) Token() string { return s.cred.Token() }

// Certificates returns the certificate source this listener resolves
// every TLS handshake through, or nil for a boot that terminates no TLS.
//
// It is how the half of the process that ACQUIRES certificates reaches
// the half that PRESENTS them without either importing the other: the
// boot installs the self-signed one, and internal/app installs the
// canonical domain's whenever an issuance, a renewal or a settings
// change produces one. Handing back the live source rather than a setter
// per slot keeps a single object owning "what this listener presents".
func (s *Server) Certificates() *CertificateSource { return s.cfg.Certificates }

// ServesDomain reports whether this listener can complete a handshake for
// the given name right now. Answers false for a boot that terminates no
// TLS, so a caller does not have to nil-check the source. The share URL
// asks before it says https://.
func (s *Server) ServesDomain(name string) bool {
	if s.cfg.Certificates == nil {
		return false
	}
	return s.cfg.Certificates.ServesDomain(name)
}

// LaunchID returns the opaque identifier for this boot that the manifest
// publishes. Not a credential.
func (s *Server) LaunchID() string { return s.launchID }

// PageMarker returns the authenticated harness-page marker, if this server
// is serving a harness. It is intentionally read-only and immutable after
// construction so page URLs and bootstrap manifests cannot drift.
func (s *Server) PageMarker() string { return s.cfg.PageMarker }

// LastCallUnixNano is when a method call through this server's dispatcher
// last started or returned (Dispatcher.LastCallUnixNano).
func (s *Server) LastCallUnixNano() int64 { return s.cfg.Dispatcher.LastCallUnixNano() }

// SweepAgedFrames releases the frames older than RingRetainFor from the
// server's event bus now (EventBus.SweepAged), for an idle release that
// returns memory ahead of the bus's next sweep.
func (s *Server) SweepAgedFrames() { s.cfg.EventBus.SweepAged() }

// SessionConns is the live-session registry: the connections currently
// carrying each durable session, and the teardown a revocation runs.
//
// Handed to internal/identity's session core at boot, which reaches it
// through its own one-method interface so neither package imports the
// other. Never nil for a server built by New.
func (s *Server) SessionConns() *SessionConns { return s.sessionConns }

// sessionStillLive asks the session core whether a session id admits work
// right now. Missing authority refuses named sessions.
func (s *Server) sessionStillLive(sessionID string) bool {
	return s.checkSession(sessionID).Refusal == ""
}

// SessionLive is the exported form of the same conjunction every path in
// here consults: a session admits work only while its own row and its
// DEVICE's row are both unrevoked. Exported for the preview gateway,
// which runs its own listeners and has to re-ask on every request.
func (s *Server) SessionLive(sessionID string) bool { return s.sessionStillLive(sessionID) }

// MarkReady releases a readiness-gated bootstrap endpoint.
func (s *Server) MarkReady() { s.ready.Store(true) }

// MarkStartupFailed makes a readiness-gated bootstrap endpoint return
// a terminal startup failure instead of "still booting".
func (s *Server) MarkStartupFailed() { s.startupFailed.Store(true) }

// MarkMigrationsPending makes a readiness-gated bootstrap endpoint answer
// that the boot refused to migrate its database live, with m, instead of
// "still booting". It is terminal, as MarkStartupFailed is: the launcher
// stops this backend and migrates the database through a trial.
func (s *Server) MarkMigrationsPending(m startupprogress.MigrationsPending) {
	s.migrationsPending.Store(&m)
}

// Ready reports whether /bootstrap.json is allowed to return the
// manifest. Servers without RequireReadyForBootstrap start ready.
func (s *Server) Ready() bool { return s.ready.Load() }

// Origin returns this server's own origin ("http://host:port"), with no
// credential on it. Callers that want a page to navigate to want AppURL;
// this is for the callers that only need to name the server: the session
// command's endpoint, the harness's page-origin check.
//
// Empty before Start, for the same reason AppURL is.
func (s *Server) Origin() string {
	host, port, ok := s.hostPort()
	if !ok {
		return ""
	}
	return fmt.Sprintf("http://%s:%s", host, port)
}

// AppURL returns the HTTP URL a browser should load, carrying a FRESHLY
// MINTED one-time page ticket. Every call mints its own, so a caller
// that hands out two URLs has handed out two independently usable ones,
// and the reload path (internal/boot/desktop.go's Ctrl+R getter) always produces
// a URL that works even if the page it replaces already spent its
// ticket.
//
// The ticket is not the session token. It buys the browser one HttpOnly
// cookie at /bootstrap.json and is spent doing so; the SPA then scrubs
// it from the URL. See credential.go.
//
// Pre-Start (no listener bound yet) returns "" so callers can detect
// the not-ready state. internal/boot's `runDesktop` asserts non-empty before
// passing the URL to Wails, turning that case into a loud boot error
// rather than letting Wails fall through to its built-in scheme.
func (s *Server) AppURL() string {
	host, port, ok := s.hostPort()
	if !ok {
		return ""
	}
	ticket, err := s.cred.MintPageTicket()
	if err != nil {
		log.Printf("transport: AppURL: mint page ticket: %v", err)
		return ""
	}
	return fmt.Sprintf("http://%s:%s/?%s=%s", host, port, PageTicketParam, ticket)
}

// WebviewPageURL is AppURL's answer for a host that owns the window it
// is about to load: a BARE page URL, no ticket on it, marked as
// webview-hosted so the SPA waits for one to be injected instead
// (internal/pagehost).
//
// It mints nothing, and that is the difference that matters beside
// AppURL. A ticketed URL is single-use, so producing one is producing a
// credential; a bare one is just an address, so a host may re-read it on
// every reload without churning the ticket book. The credential comes
// from MintPageTicket, once per document, at the moment that document
// asks for it.
//
// Pre-Start returns "" for the same reason AppURL does.
func (s *Server) WebviewPageURL() string {
	host, port, ok := s.hostPort()
	if !ok {
		return ""
	}
	return pagehost.MarkWebview(fmt.Sprintf("http://%s:%s/", host, port))
}

// MintPageTicket hands out a one-time page ticket for a URL this package
// does not build itself (the LAN share URL, which names a discovered
// interface address rather than the listener's own host) and for a
// window host re-ticketing a document it did not navigate (uiwindow's
// per-load delivery).
func (s *Server) MintPageTicket() (string, error) { return s.cred.MintPageTicket() }

// MintWindowTicket hands out a page ticket for a document in the window
// this backend's own process shows, which marks that document's
// connections as the host window (Credential.MintWindowTicket).
func (s *Server) MintWindowTicket() (string, error) { return s.cred.MintWindowTicket() }

// decoratePageURL applies the boot's extra page-URL parameters, if it
// supplied any. The empty base passes through, since every caller
// already reads "" as "no page to open yet".
func (s *Server) decoratePageURL(base string) string {
	if base == "" || s.cfg.DecoratePageURL == nil {
		return base
	}
	return s.cfg.DecoratePageURL(base)
}

// hostPort resolves the host and port a page URL should name, reporting
// false when no listener is bound.
//
// Post-Start, if the cached addr string fails to parse for any reason,
// we fall back to the live listener address (net.Listener.Addr() is
// always well-formed). Either way the result points at this server,
// never at port 80 (which an earlier fallback path produced when
// SplitHostPort failed).
func (s *Server) hostPort() (string, string, bool) {
	addr := s.Addr()
	if addr == "" {
		// Pre-Start: no listener exists yet, so there is no port we
		// could plausibly point a webview at. Report not-ready and let
		// the caller (typically internal/boot) decide that's a fatal boot
		// condition: better than silently emitting a port-less URL
		// that hits port 80 on first navigation.
		return "", "", false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		// Cached addr is malformed: should be impossible because we
		// only ever store listener.Addr() into it, which net/http
		// guarantees parseable. Fall back to the live listener Addr()
		// directly so we keep a real port and don't accidentally produce
		// a port 80 URL.
		s.mu.Lock()
		live := ""
		if s.main != nil {
			live = s.main.tcp.Addr().String()
		}
		s.mu.Unlock()
		log.Printf("transport: page URL: split %q: %v (falling back to listener.Addr() %q)", addr, err, live)
		if live == "" {
			return "", "", false
		}
		host, port, err = net.SplitHostPort(live)
		if err != nil {
			// Both addr forms unparseable: report not-ready rather than
			// emit a port-less URL.
			log.Printf("transport: page URL: live addr %q also unparseable: %v", live, err)
			return "", "", false
		}
	}
	if host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return host, port, true
}

// PageURLPath serves a freshly minted page URL to a client that already
// holds the session token: the Windows launcher pointing its WebView2 at
// the WSL backend and re-pointing it on reload, `ao-harness open` /
// `attach`, the e2e rig opening one browser context per test. Each of
// those navigates more than once over a backend's life, and a page URL
// is single-use by design, so the URL is minted on demand rather than
// stored.
//
// It grants nothing the caller does not already have: presenting the
// session token is already full access to this wire.
//
// Two answer shapes, one per consumer class. A caller pointing a BROWSER
// at this backend gets the plain-text ticketed URL, because a URL is the
// only channel a browser has. A caller that owns the WINDOW it is about
// to navigate asks with `?host=webview` and gets a bare URL and the
// ticket as separate JSON fields, so nothing credential-shaped reaches
// the URL at all: see WebviewPageURL and internal/pagehost.
const PageURLPath = "/pageurl"

// BootstrapPath and WSPath are the two routes every client of this wire
// reaches, and the two that were restated the most.
//
// Named for the reason PageURLPath already is: four
// packages spell these paths without linking this server;
// `internal/relaysession` derives one from the other, `internal/clientmode`
// proxies onto both, `internal/deviceclient` dials both, and the Windows
// launcher links neither this package nor a copy of its mux. A rename here
// would leave every one of them dialling a route that no longer exists,
// and the only symptom would be a client that cannot connect. Exported
// constants give those packages something to pin against; the surfaces
// gate reads a constant as readily as a literal.
const (
	BootstrapPath = "/bootstrap.json"
	WSPath        = "/ws"
)

// CDPTunnelPath is the route handleCDPTunnel serves, spelled as a literal
// here rather than reached for as webview2host.CDPTunnelPath because
// internal/surfaces' AST gate resolves a route pattern only from a literal
// or a package-level constant in the REGISTERING package. The launcher
// dials the other spelling, so the two must agree;
// TestCDPTunnelPathMatchesWebview2Host is the pin.
const CDPTunnelPath = "/browser-cdp"

// handlePageURL answers PageURLPath. The default shape is one URL and a
// newline: plain text because every browser-pointing consumer wants
// exactly the string, and the two non-Go ones (a shell, the e2e rig)
// should not need a parser.
func (s *Server) handlePageURL(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	if !loopback.PeerAddress(r.RemoteAddr) || hasExplicitSessionHeader(r) {
		http.NotFound(w, r)
		return
	}
	if !OriginAllowed(r, s.currentOriginPatterns()) || !s.cred.Authenticate(r) {
		http.NotFound(w, r)
		return
	}
	// An ambient page cookie riding alongside a live paired session cookie
	// must not mint a local host page URL. A validated explicit launch token
	// (Authorization Bearer / ?token=) still succeeds.
	if !s.cred.AuthenticateExplicit(r) {
		blocked, unavailable := s.pairedSessionBlocksHostHTTP(r)
		if unavailable {
			http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
			return
		}
		if blocked {
			http.NotFound(w, r)
			return
		}
	}
	if r.URL.Query().Get(pagehost.Param) == pagehost.Webview {
		s.writeWebviewPageURL(w, r)
		return
	}
	pageURL := s.decoratePageURL(s.AppURL())
	if pageURL == "" {
		http.Error(w, "page url unavailable", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	WriteSecurityHeaders(h, s.csp)
	h.Set("Cache-Control", "no-store, max-age=0")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = io.WriteString(w, pageURL+"\n")
}

// writeWebviewPageURL answers the same route for a caller that owns the
// window it is about to navigate: the bare URL and the ticket, as JSON,
// because the two have to arrive as separate strings and a plain-text
// answer would need a delimiter nobody else wants.
//
// The two callers on this branch are Go (the Windows launcher, which
// decodes pagehost.Answer without linking this package), so the parser
// the plain-text form exists to spare a shell is not needed here.
func (s *Server) writeWebviewPageURL(w http.ResponseWriter, r *http.Request) {
	pageURL := s.decoratePageURL(s.WebviewPageURL())
	if pageURL == "" {
		http.Error(w, "page url unavailable", http.StatusServiceUnavailable)
		return
	}
	// The caller owns the window it loads this into (the Windows
	// launcher), so the document is the host window.
	ticket, err := s.cred.MintWindowTicket()
	if err != nil {
		log.Printf("transport: page url: mint page ticket: %v", err)
		http.Error(w, "page url unavailable", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	WriteSecurityHeaders(h, s.csp)
	h.Set("Cache-Control", "no-store, max-age=0")
	h.Set("Content-Type", "application/json; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = json.NewEncoder(w).Encode(pagehost.Answer{URL: pageURL, Ticket: ticket})
}

// handleBootstrap answers the SPA's manifest fetch and is the one place
// a page ticket is exchanged for the page cookie.
//
// The origin check runs first and for the same reason it does on the
// upgrade: this route sets a cookie, and a request another origin
// initiated must not be able to spend a ticket or be handed a session.
// A same-origin GET carries no Origin header at all, so the SPA's own
// fetch passes without one.
func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	if !OriginAllowed(r, s.currentOriginPatterns()) {
		http.NotFound(w, r)
		return
	}
	isLoopback := loopback.PeerAddress(r.RemoteAddr)
	var pageAuthed, windowAuthed, localHost bool
	if hasExplicitSessionHeader(r) {
		// An explicit paired session header (even empty) must never fall back
		// to ambient page cookie authority or receive a local page cookie,
		// attachments, or host-window privileges: even when proxied over
		// loopback. Resolve once so single-use device-proof replay protection
		// is not spent twice.
		res := s.resolveSession(r)
		if res.Outcome == SessionAuthUnavailable {
			http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
			return
		}
		if res.Outcome != SessionAuthAdmitted || res.SessionID == "" {
			http.NotFound(w, r)
			return
		}
		status := s.checkSession(res.SessionID)
		if status.Refusal == "temporarily_unavailable" {
			http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
			return
		}
		if status.Refusal != "" {
			http.NotFound(w, r)
			return
		}
		localHost = isLoopback && status.LocalChannel
	} else if authed, win := s.cred.ExchangeExplicit(w, r); authed {
		// A validated explicit launch proof (valid Authorization Bearer /
		// ?token=, or a freshly consumed valid ?t= page/window ticket) always
		// recovers local host posture, even if the browser still holds a stale
		// or paired ambient session cookie.
		pageAuthed, windowAuthed, localHost = true, win, isLoopback
	} else {
		// No valid explicit launch proof (ambient cookies only, or a bogus /
		// already-spent ?t= or token). If the request carries a live paired
		// session cookie, that admitted paired session controls posture so an
		// ambient page cookie cannot elevate to local host or overwrite the
		// paired session cookie.
		var localSession *SessionStatus
		res := s.resolveSession(r)
		if res.Outcome == SessionAuthUnavailable {
			http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
			return
		}
		if res.Outcome == SessionAuthAdmitted && res.SessionID != "" {
			status := s.checkSession(res.SessionID)
			if status.Refusal == "temporarily_unavailable" {
				http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
				return
			}
			if status.Refusal == "" {
				if !status.LocalChannel {
					localHost = false
					goto bootstrapAuthed
				}
				localSession = &status
			}
		}
		if s.cred.Authenticate(r) {
			pageAuthed = true
			windowAuthed = s.cred.HostWindow(r)
			localHost = isLoopback
		} else if localSession != nil {
			localHost = isLoopback && localSession.LocalChannel
		} else {
			http.NotFound(w, r)
			return
		}
	}
bootstrapAuthed:

	// CORS not strictly needed (same origin), but emit no-store so a
	// manifest from a previous launch is never replayed from a cache.
	// Security headers match the asset handler's so the bootstrap
	// response can't be framed, sniffed, or referrer-leaked from a
	// foreign page.
	h := w.Header()
	h.Set("Cache-Control", "no-store, max-age=0")
	WriteSecurityHeaders(h, s.csp)
	if m := s.migrationsPending.Load(); m != nil {
		startupprogress.WriteMigrationsPending(w, *m)
		return
	}
	if s.startupFailed.Load() {
		h.Set("Content-Type", "text/plain; charset=utf-8")
		http.Error(w, "backend startup failed", http.StatusInternalServerError)
		return
	}
	if !s.Ready() {
		if s.writeStartupProgress(w) {
			return
		}
		h.Set("Content-Type", "text/plain; charset=utf-8")
		http.Error(w, "backend not ready", http.StatusServiceUnavailable)
		return
	}
	h.Set("Content-Type", "application/json")
	// The local page's session credential rides the SAME exchange the
	// page credential does, so a local client acquires both in one round
	// trip and neither needs a route of its own. Written after the
	// readiness checks above because the credential does not exist until
	// the App's startup has minted it, and a page that arrives early gets
	// it on the refetch its reconnect already performs.
	//
	// Two gates, and they refuse different requests. The PAGE credential:
	// a request the session fallback admitted holds a device-bound
	// session, and planting the local channel's credential on it would
	// hand that device the one session this surface refuses to revoke.
	// The PEER: that credential is `loopback-only` by class, so handing it
	// to an off-host page would mint a credential its own class does not
	// let it present; the share URL loads the page (deliberately, so the
	// person holding it sees the pairing prompt) and gets no local
	// channel with it. The presentation side refuses such a credential
	// anyway (internal/app bindingAdmitsPeer); not planting it is the
	// other end of the same rule, so a page is never handed a credential
	// that would be refused the moment it used one.
	if issue := s.cfg.PageSessionCredential; issue != nil && pageAuthed && localHost {
		WriteSessionCookie(w, r, issue())
	}
	backendID, replicaGeneration := "", ""
	if s.cfg.BackendIdentity != nil {
		backendID, replicaGeneration = s.cfg.BackendIdentity()
	}
	// The attached machines, named only for a page that could actually
	// use them: those routes demand this listener's page credential from
	// a loopback peer, so listing them for anyone else would be a menu of
	// doors that answer 404. The same condition the local session
	// credential is planted under, for the same reason.
	var attached []AttachedBackendEntry
	if pageAuthed && localHost {
		attached = s.attachedBackendEntries(r)
	}
	routes := s.computerRoutes(backendID)
	_ = json.NewEncoder(w).Encode(Bootstrap{
		// Build the wsUrl from the request's Host header so a LAN
		// client gets a LAN-reachable URL even though the server's
		// internal addr might say "0.0.0.0:port" (unconnectable).
		WSURL:    deriveWSURL(r),
		LaunchID: s.launchID,
		// Matches handleWS's admitted hostPresent so a paired browser
		// behind a same-host reverse proxy sees Remote=true.
		Remote:                     !localHost,
		Harness:                    s.cfg.Harness,
		HostWindow:                 s.hostWindow(r, pageAuthed && localHost, windowAuthed),
		PageMarker:                 s.cfg.PageMarker,
		HarnessTiming:              s.cfg.FrontendTiming,
		HarnessPageProtocolVersion: s.cfg.HarnessPageProtocolVersion,
		BackendID:                  backendID,
		BackendName:                s.backendName(),
		ReplicaGeneration:          replicaGeneration,
		PasskeysAvailable:          s.passkeysAvailableFor(r, true),
		Backends:                   attached,
		Routes:                     routes,
	})
}

// hostWindow reports whether a request comes from the host's own window:
// a loopback peer holding the page credential and the host-window cookie,
// or buying both with a window ticket (Credential.MintWindowTicket). A
// harness has no window of its own, and the pages it opens stand in for it.
func (s *Server) hostWindow(r *http.Request, pageAuthed, windowAuthed bool) bool {
	if !pageAuthed || !loopback.PeerAddress(r.RemoteAddr) {
		return false
	}
	return windowAuthed || s.cfg.Harness
}

// hostWindowPeer answers hostWindow for a WebSocket upgrade from what the
// request presents. The origin is checked here as well as by the upgrade:
// the cookies are read, and another port's document is sent them too.
func (s *Server) hostWindowPeer(r *http.Request) bool {
	if !OriginAllowed(r, s.currentOriginPatterns()) {
		return false
	}
	return s.hostWindow(r, s.cred.Authenticate(r), s.cred.HostWindow(r))
}

// pairedSessionBlocksHostHTTP reports whether r carries a live paired
// (non-local) durable session credential that must block host-only HTTP
// routes, or whether session verification was temporarily unavailable.
func (s *Server) pairedSessionBlocksHostHTTP(r *http.Request) (blocked, unavailable bool) {
	res := s.resolveSession(r)
	if res.Outcome == SessionAuthUnavailable {
		return false, true
	}
	if res.Outcome != SessionAuthAdmitted || res.SessionID == "" {
		return false, false
	}
	status := s.checkSession(res.SessionID)
	if status.Refusal == "temporarily_unavailable" {
		return false, true
	}
	return status.Refusal == "" && !status.LocalChannel, false
}

// HealthPath is the one route on this listener that consults no
// credential. Its two consumers (the SPA's pre-WS compatibility check
// and the update watchdog) run precisely when no valid credential is
// held, so gating it would answer 404 for a restarted backend, which is
// indistinguishable from down and is the exact condition it exists to
// detect. Reasoning and posture: internal/surfaces.
const HealthPath = "/healthz"

// Health is the /healthz document: what backend this is, what version it runs,
// and whether passkey sign-in is configured. It answers "is the thing I expect
// still there, is it still the build I was talking to, and can a bare browser
// sign in with a passkey"; readiness keeps its own channel (/bootstrap.json's
// 503) rather than being folded in here, because a health probe that conflates
// "booting" with "unreachable" is the failure mode both consumers are trying
// to avoid.
//
// Additive-only, like every other wire shape: a field may be appended,
// never repurposed.
type Health struct {
	// Version is Config.Version, the semantic version stamped at link
	// time. Empty on an unstamped build, which reads as unknown.
	Version string `json:"version"`
	// BackendID identifies this backend. Empty until the history store
	// opens: the same "unknown, never a wildcard" rule the bootstrap
	// manifest carries.
	BackendID string `json:"backendId,omitempty"`
	// PasskeysAvailable reports whether this backend has a passkey relying
	// party configured, so a bare browser that received 404 from
	// /bootstrap.json can still offer "Sign in with a passkey".
	PasskeysAvailable bool `json:"passkeysAvailable,omitempty"`
	// ProtocolVersion is the wire protocol dialect this backend speaks.
	// Omitted by releases before this field existed, which callers read as 1
	// (NormalizeProtocolVersion).
	ProtocolVersion int `json:"protocolVersion,omitempty"`
}

// advertisedProtocolVersion returns the wire protocol version this server
// announces on /healthz and every hello frame.
func (s *Server) advertisedProtocolVersion() int {
	if s.cfg.ProtocolVersion > 0 {
		return s.cfg.ProtocolVersion
	}
	return ProtocolVersion
}

// requestPasskeyHost extracts the normalized host label a passkey ceremony or
// availability probe targets: the Origin header's host when present (validated
// as a strict web origin so a malformed Origin never falls back to r.Host),
// otherwise r.Host. Selection only; security relies on the WebAuthn ceremony's
// pinned RelyingParty origins and signed rpIdHash.
func requestPasskeyHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		normalized := normalizeWebOrigin(origin)
		if normalized == "" {
			return ""
		}
		if u, err := url.Parse(normalized); err == nil && u.Host != "" {
			return strings.ToLower(strings.TrimSpace(u.Hostname()))
		}
		return ""
	}
	return hostLabel(r.Host)
}

// normalizeWebOrigin canonicalizes an HTTP(S) origin string to
// "scheme://host" or "scheme://host:port" (stripping default ports :443/:80
// and lowercasing scheme and host, while preserving any trailing dot so
// selection agrees with go-webauthn's origin comparison). Rejects non-http(s)
// schemes, userinfo, paths, queries, fragments, and bare ?/# delimiters.
func normalizeWebOrigin(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "?#") {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return ""
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	return scheme + "://" + host
}

// requestPasskeyOrigin resolves the canonical scheme://host[:port] origin for
// passkey availability and ceremony checks. Unauthenticated GET /healthz
// passes trustOriginHeader=false so a caller on another admitted Host cannot
// probe arbitrary Origin headers. Authenticated /bootstrap.json, Origin-checked
// POST /auth/passkey/begin, and /ws upgrades may consult a valid Origin header.
func (s *Server) requestPasskeyOrigin(r *http.Request, trustOriginHeader bool) string {
	if r == nil {
		return ""
	}
	if trustOriginHeader {
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			return normalizeWebOrigin(origin)
		}
	}
	rawHost := strings.TrimSpace(r.Host)
	if rawHost == "" {
		return ""
	}
	// Preserve any trailing dot on r.Host so originless /healthz and
	// /bootstrap.json probes agree with go-webauthn's dotted-origin check
	// (while Host admission still normalizes DNS dots separately).
	u, err := url.Parse("http://" + rawHost)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return ""
	}
	port := u.Port()
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if loopback.PeerAddress(r.RemoteAddr) {
		// A same-host TLS-terminating reverse proxy forwards a non-localhost
		// canonical domain over loopback HTTP for default port 443.
		isLocalhost := host == "localhost" || strings.HasSuffix(host, ".localhost")
		if canon := s.CanonicalHost(); canon != "" && !isLocalhost && host == canon && (port == "" || port == "443") {
			scheme = "https"
		}
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	return scheme + "://" + host
}

func (s *Server) passkeysAvailableFor(r *http.Request, trustOriginHeader bool) bool {
	if s.cfg.AuthEndpoints == nil {
		return false
	}
	target := s.requestPasskeyOrigin(r, trustOriginHeader)
	if target == "" {
		return false
	}
	return s.cfg.AuthEndpoints.PasskeysAvailableFor(target)
}

// healthPasskeysAvailable reports whether /healthz should advertise passkey
// sign-in for THIS request. Requires readiness and delegates to the live
// in-memory relying-party resolver using the request authority (never an
// arbitrary Origin header), so pre-ready boots, plain HTTP listeners, and
// non-passkey hostnames never advertise a ceremony that would fail.
func (s *Server) healthPasskeysAvailable(r *http.Request) bool {
	return s.Ready() && s.passkeysAvailableFor(r, false)
}

// handleHealthz serves the unauthenticated health document. The posture
// decision and its reasoning live on the route's row in
// internal/surfaces; the enforcement here is: GET or HEAD only, no
// credential consulted, no CORS header (so a foreign page may issue the
// request but can never read the answer), no-store, and the same
// security headers every other route sends.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	s.writeRefreshRecoveryCapability(h)
	WriteSecurityHeaders(h, s.csp)
	h.Set("Cache-Control", "no-store, max-age=0")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	backendID := ""
	if s.cfg.BackendIdentity != nil {
		backendID, _ = s.cfg.BackendIdentity()
	}
	h.Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Health{
		Version:           s.cfg.Version,
		BackendID:         backendID,
		PasskeysAvailable: s.healthPasskeysAvailable(r),
		ProtocolVersion:   s.advertisedProtocolVersion(),
	})
}

// withAssetHeaders wraps the asset handler with caching + security
// headers. Cache headers are content- and peer-aware: Vite-hashed asset
// paths (/assets/*) get a year of immutable caching for remote peers
// but no-store for loopback ones (see below), while index.html and "/"
// go out as no-cache so a fresh deploy isn't shadowed by a stale shell.
//
// Security headers come from WriteSecurityHeaders so the rule set stays
// in sync between this server and clientmode's stub.
func withAssetHeaders(next http.Handler, csp ContentSecurityPolicy) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		WriteSecurityHeaders(h, csp)
		switch {
		case strings.HasPrefix(r.URL.Path, "/assets/"):
			if loopback.PeerAddress(r.RemoteAddr) {
				// The only loopback consumer is the embedded webview,
				// which loads the SPA once per process and never
				// renavigates: a cached asset can never be reused.
				// Images it remounts (the per-turn working sprite)
				// stay loaded in the page instead: see
				// frontend/src/lib/workingIndicator/retain.ts.
				// Cacheable scripts DO cost: Blink's in-memory HTTP
				// cache retains their decoded text for the page's
				// lifetime (megabytes in the renderer's
				// web_cache/Script_resources). no-store keeps assets
				// out of that cache; the rare manual reload refetches
				// embedded bytes over loopback.
				h.Set("Cache-Control", "no-store")
				break
			}
			// Vite emits hashed filenames under /assets/, so the response
			// is content-addressable forever: a content change ships a
			// new path, never overwrites this one. Remote clients reload
			// across sessions, so the cache genuinely pays off there.
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		default:
			// "/" and "/index.html" are the SPA entry shell; a deploy
			// must invalidate them immediately so users don't run an
			// old shell that fetches new asset URLs from a stale manifest.
			h.Set("Cache-Control", "no-cache, must-revalidate")
		}
		next.ServeHTTP(w, r)
	})
}

// withCrossOriginIsolation stamps the diagnostic isolation headers on
// every response of the wrapped handler.
func withCrossOriginIsolation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteCrossOriginIsolationHeaders(w.Header())
		next.ServeHTTP(w, r)
	})
}

// DeriveWSURL turns the inbound HTTP request's Host into the matching
// ws:// URL on the same authority. Falls back to a loopback path only
// when r.Host is empty (synthetic test requests).
//
// Exported for internal/clientmode, whose stub answers a manifest for
// the page it serves and must name its own /ws the same way this server
// names its own: the SPA requires a same-origin wsUrl on every path.
func DeriveWSURL(r *http.Request) string { return deriveWSURL(r) }

func deriveWSURL(r *http.Request) string {
	host := r.Host
	if host == "" {
		host = "127.0.0.1"
	}
	scheme := "ws"
	if requestIsHTTPS(r) {
		scheme = "wss"
	}
	return fmt.Sprintf("%s://%s/ws", scheme, strings.TrimSpace(host))
}

// ForwardedProtoHeader is the de-facto header a TLS-terminating proxy
// uses to say what scheme the client actually spoke. Exported so the
// one test that has to send it, and any future reader, name the same
// string this one does.
const ForwardedProtoHeader = "X-Forwarded-Proto"

// requestIsHTTPS reports whether the page that will use this manifest
// was served over TLS: by this server, or by a proxy that terminated it
// (docs/specs/remote-access.md §7, "Termination by someone else's
// proxy").
//
// The forwarded header is honored HERE and nowhere else. A page served
// as https: and handed a ws:// socket URL is refused by the browser as
// mixed content, so the scheme has to follow the page rather than the
// listener; a caller that sets the header on a request nobody proxied
// only hands ITSELF a URL that will not connect. That is the whole
// consequence, which is why this reads a caller-supplied header while
// the authorization checks beside it refuse to: `OriginAllowed` still
// derives its scheme from the TLS state alone, so a proxied deployment
// needs its origin allow-listed explicitly rather than talking its way
// past the check with a header. The Secure cookie flag stays on r.TLS
// for the same reason plus one of its own (see pageCookie).
//
// Only the declared spelling `https` promotes the scheme. `http` is the
// other value a proxy is allowed to send and means what this server
// already assumed; everything else (the comma-joined list a chain of
// proxies produces, a scheme nobody declared) is ignored rather than
// guessed at, and lands on that same cleartext answer.
func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get(ForwardedProtoHeader)), "https")
}

// CDPTunnelEndpoint consumes the launcher's CDP relay connection. The
// transport owns the route, the credential and the locality rule; what the
// bytes mean is the endpoint's business (internal/cdprelay).
type CDPTunnelEndpoint interface {
	ServeCDPTunnel(ctx context.Context, conn *websocket.Conn)
}

// handleCDPTunnel upgrades the Windows launcher's CDP relay connection.
//
// Same credential and same direction as the notification bridge it rides
// beside: the launcher dials this backend's loopback with the launch
// token, and nothing ever crosses the WSL boundary inbound. The peer is
// another process on this host, never a browser, so the connection is
// refused outright for a non-loopback peer instead of leaning on the
// origin allow-list: a LAN client that reached this route would be
// handed a byte pipe to whatever the launcher relays.
func (s *Server) handleCDPTunnel(w http.ResponseWriter, r *http.Request) {
	// Track BEFORE upgrade so a slow handshake also blocks Shutdown.
	defer s.trackHandler()()

	if !loopback.PeerAddress(r.RemoteAddr) || hasExplicitSessionHeader(r) || !s.cred.AuthenticateExplicit(r) {
		// 404, not 403: indistinguishable from "no such path", the same
		// unfingerprintable refusal /bootstrap.json and /rpc give. Only the
		// native launcher carrying an explicit launch token may open the CDP
		// tunnel; ambient browser page cookies are never accepted here.
		http.NotFound(w, r)
		return
	}
	// No origin patterns: the peer is a Go process with no browser origin
	// to present, and OriginAllowed passes a request that carries none.
	// Compression off: CDP payloads are already the bulk traffic on a
	// local pipe, and the launcher's writes are frame-sized. Explicit launch
	// token authentication already ran above (sessionProven=true avoids
	// re-checking ambient cookies inside upgrade).
	conn, err := upgrade(w, r, s.cred, nil, false, true)
	if err != nil {
		// upgrade has already written the HTTP error code.
		return
	}
	s.cfg.CDPTunnel.ServeCDPTunnel(s.rootCtx, conn)
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	// Track BEFORE upgrade so a slow handshake also blocks Shutdown.
	defer s.trackHandler()()
	// The ws_accept slow step runs to the hello written (runConnHandler),
	// or to the refusal here.
	acceptStarted := time.Now()
	refuse := func() {
		http.NotFound(w, r)
		logging.LogSlowStep(slowStepComponent, stepWSAccept, acceptStarted, logging.StatusOutcome(http.StatusNotFound))
	}

	// Capture the peer's loopback-ness BEFORE upgrade: the WebSocket
	// connection wraps the underlying net.Conn and websocket.Conn doesn't
	// re-expose the original RemoteAddr. r.RemoteAddr is the kernel-
	// reported peer address; we only mark a connection loopback when
	// that address sits on a loopback interface.
	isLoopback := loopback.PeerAddress(r.RemoteAddr)

	// Reject disallowed origins before resolving sessions or consuming
	// tickets so unauthenticated cross-origin probes cannot trigger session
	// lookups, refusal audit writes, or ticket burns.
	originPatterns := s.currentOriginPatterns()
	if !OriginAllowed(r, originPatterns) {
		refuse()
		return
	}

	// Resolve the durable session BEFORE the upgrade, so a credential
	// that has been revoked is refused with the same unfingerprintable
	// 404 a bad launch credential gets. Refusing after the upgrade would
	// hand the client a live socket first and close it a moment later,
	// which a reconnect ladder reads as a flaky network rather than as a
	// dead credential.
	//
	// Nil hook means no client presents a session yet, and every request
	// proceeds naming none: which the peer rule below then admits only
	// from this machine.
	//
	// A ticket on the URL takes precedence, and is spent whether or not
	// the upgrade goes on to succeed: that is what single use means. It
	// names the session; it does not authorize the connection, so the
	// session it names is re-checked for liveness before it is believed.
	// A ticket for a session revoked during the seconds it was in flight
	// must not resurrect it.
	sessionID := ""
	ticketProven := false
	// Parse the raw query explicitly and refuse malformed query strings before
	// selecting credentials so a malformed ticket parameter (including an
	// encoded key name like ?%74icket=%ZZ) can never fall back to a
	// lower-priority cookie or header.
	queryValues, queryErr := url.ParseQuery(r.URL.RawQuery)
	if queryErr != nil {
		refuse()
		return
	}
	if queryValues.Has(WSTicketParam) {
		ticket := queryValues.Get(WSTicketParam)
		subject, spent := s.wsTickets.consume(ticket)
		if !spent {
			refuse()
			return
		}
		status := s.checkSession(subject)
		if status.Refusal == "temporarily_unavailable" {
			http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
			logging.LogSlowStep(slowStepComponent, stepWSAccept, acceptStarted, logging.StatusOutcome(http.StatusServiceUnavailable))
			return
		}
		if status.Refusal != "" || (status.LoopbackOnly && !isLoopback) {
			refuse()
			return
		}
		sessionID = subject
		// The spent ticket authenticates this connection: it was minted
		// moments ago by a request presenting the session's credential,
		// and a paired device holds no page credential after a backend
		// restart. The ambient-cookie arm below does NOT get this waiver:
		// a cookie is the browser's default behavior, not a deliberate
		// per-connection proof.
		ticketProven = true
	} else {
		res := s.resolveSession(r)
		if res.Outcome == SessionAuthUnavailable {
			http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
			logging.LogSlowStep(slowStepComponent, stepWSAccept, acceptStarted, logging.StatusOutcome(http.StatusServiceUnavailable))
			return
		}
		if res.Outcome == SessionAuthRefused {
			refuse()
			return
		}
		sessionID = res.SessionID
	}

	// A peer that is not on this machine must NAME a session (spec §4,
	// "Local clients"). The launch credential says which BACKEND LAUNCH a
	// client belongs to and nothing about WHICH client it is, so a
	// connection carrying only that credential is unattributable and
	// unrevocable: CloseSession has no id to reach it by, and the
	// per-RPC gate has no grant set to read. That is tolerable exactly
	// while the peer is one of this host's own processes (the embedded
	// webview, ao-harness, the e2e rig, the WSL launcher's notification
	// socket, a --connect stub carrying its page's socket), and it is not
	// tolerable off-host.
	//
	// This narrows what a sessionless credentialled connection may be; it
	// loosens nothing. A session-naming peer still had to clear
	// SessionForRequest above, and the launch credential is still
	// demanded by upgrade() wherever it was demanded before.
	//
	// The refusal is the same unfingerprintable http.NotFound a bad
	// credential and a missing route both get: a LAN scanner learns
	// nothing from which of the three refused it.
	if !isLoopback && sessionID == "" {
		refuse()
		return
	}

	// Read the live (post-rebind) allow-list, not Config's static value.
	// A LAN-bind toggle rotates the allow-list under the same mu-guarded
	// swap as the listener; the upgrader must see whichever policy was
	// in effect when this handshake began.
	conn, err := upgrade(w, r, s.cred, originPatterns, !isLoopback, ticketProven)
	if err != nil {
		// upgrade has already written the HTTP error code.
		logging.LogSlowStep(slowStepComponent, stepWSAccept, acceptStarted, "refused")
		return
	}

	profile := connProfile{
		isLoopback: isLoopback,
		remoteAddr: r.RemoteAddr,
		sessionID:  sessionID,
		// Read from the pre-upgrade request: websocket.Conn does not
		// re-expose the handshake URL, and the identity has to be in place
		// before the first RPC is dispatched.
		client:        ParseClientIdentity(r.URL.Query()),
		hostWindow:    s.hostWindowPeer(r),
		requestHost:   requestPasskeyHost(r),
		requestOrigin: s.requestPasskeyOrigin(r, true),
	}

	backendID := ""
	if s.cfg.BackendIdentity != nil {
		backendID, _ = s.cfg.BackendIdentity()
	}

	// The bundle this backend serves, for the one client that has to
	// compare it against something it already holds. Read per accept
	// because the manifest is cached behind a sync.Once: the first
	// connection of a process pays the walk on this goroutine, and every
	// later one is a struct copy. A backend whose manifest cannot be
	// built omits all four fields rather than advertising a partial
	// answer; the failure is logged where the routes serve it.
	bundleID, bundleVersion, minShellBuild, shellBuild := "", "", 0, 0
	if s.cfg.Bundle != nil {
		if manifest, err := s.cfg.Bundle.Manifest(); err == nil {
			bundleID = manifest.ID
			bundleVersion = manifest.Version
			minShellBuild = manifest.MinShellBuild
			shellBuild = s.cfg.ShellBuild
		}
	}

	// A connection admitted before MarkReady (a process on this machine,
	// served StartupMethods only) gets a hello without the fields the App
	// supplies: routes, the browser capability and the backend name read
	// state the running App.Start is still writing.
	var (
		routes           []computerroute.Route
		browserAvailable func() bool
		backendName      string
	)
	if s.Ready() {
		routes = s.computerRoutes(backendID)
		browserAvailable = s.cfg.BrowserAvailable
		backendName = s.backendName()
	}

	// Use the server's root context so Shutdown can cancel us promptly,
	// not r.Context() which net/http only cancels on connection close.
	runConnHandler(s.rootCtx, conn, s.cfg.Dispatcher, s.cfg.EventBus, connSettings{
		acceptStarted:     acceptStarted,
		readLimit:         s.cfg.ReadLimit,
		maxConcurrentRPCs: s.cfg.MaxConcurrentRPCs,
		keepaliveInterval: s.cfg.KeepaliveInterval,
		pongTimeout:       s.cfg.KeepalivePongTimeout,
		watermarkInterval: s.cfg.WatermarkInterval,
		coalesceWindow:    s.cfg.CoalesceWindow,
		sessionConns:      s.sessionConns,
		sessions:          s.cfg.Sessions,
		stepUpProof:       s.cfg.StepUpProof,
		rpcBeforeReady:    s.rpcBeforeReady,
		sessionRecheck:    s.cfg.SessionRecheckInterval,
		maxLifetime:       s.cfg.MaxRemoteConnLifetime,
		hello: helloFrame{
			ProtocolVersion: s.advertisedProtocolVersion(),
			Routes:          routes,
			// Resolved per accept, not at boot: the browser Manager picks
			// its engine during the App's startup, which runs after this
			// Config is built.
			Capabilities: advertisedCapabilities(browserAvailable, s.cfg.ThreadTransfers != nil, s.cfg.FilePreviews, s.cfg.ThreadToolsOlderThan, s.cfg.omittedCapabilities()),
			BackendID:    backendID,
			LaunchID:     s.launchID,
			BackendName:  backendName,
			// Sampled per accept: the field's whole purpose is letting a
			// client measure its own skew against this backend, which a
			// value cached at boot would silently corrupt by the process
			// uptime.
			ServerTimeMs:  time.Now().UnixMilli(),
			BundleID:      bundleID,
			BundleVersion: bundleVersion,
			MinShellBuild: minShellBuild,
			ShellBuild:    shellBuild,
			BootFailures:  s.bootFailureList(),
		},
	}, profile)
	s.closeConn(conn)
}

// closeConn ends an accepted WebSocket once its handler has returned. A
// read error above usually means the socket is already closed; otherwise a
// normal closure completes the handshake for the peer. Once Shutdown has
// begun the socket closes at once instead: Shutdown joins this handler, and
// a read loop that saw the cancellation before its next read leaves the
// socket open, so a normal closure would wait up to the library's 5s for a
// peer that never replies.
func (s *Server) closeConn(conn *websocket.Conn) {
	if s.rootCtx.Err() != nil {
		_ = conn.CloseNow()
		return
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func (s *Server) backendName() string {
	if s.cfg.BackendNameGetter != nil {
		return s.cfg.BackendNameGetter()
	}
	return s.cfg.BackendName
}

func (s *Server) computerRoutes(backendID string) []computerroute.Route {
	if backendID == "" || s.cfg.ComputerRoutes == nil {
		return nil
	}
	return computerroute.Merge(nil, s.cfg.ComputerRoutes())
}

// omittedCapabilities are the capabilities a harness boot standing in for an
// older build leaves out of its hello frame.
func (c Config) omittedCapabilities() []string {
	var omit []string
	if c.OmitRunMembersOnSight {
		omit = append(omit, CapabilityRunMembersOnSight)
	}
	if c.OmitWorkflowRemote {
		omit = append(omit, CapabilityWorkflowRemote)
	}
	return omit
}
