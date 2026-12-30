// Package surfaces is the authored inventory of every network surface
// this repository opens, plus the origins those surfaces serve bytes
// from. It holds no behaviour: nothing dispatches on it, and importing
// it costs one slice of structs. Its value is that the gate in
// internal/treecheck/surfaces_gate_test.go reads the source tree and fails
// when a listener or an HTTP route exists here without a row — so a new
// surface cannot arrive unnoticed, only unremarked-upon.
//
// Why an inventory rather than a review habit. The worked case is
// /design/, which served agent-written files at the SPA origin with no
// credential, no response headers, no per-thread check and symlinks
// unresolved. It was found by an audit and closed by deleting the
// feature. Nothing about its construction was unusual; what was unusual
// was that somebody happened to look. This package is the part that does
// not depend on somebody happening to look.
//
// Each row records the four properties that decide what a surface is
// worth: where it binds, what credential it demands, what bytes leave
// it, and a Why in the register internal/transport's channelPolicies
// uses — the reasoning, not a restatement of the fields. The point of
// the Why is the case where the credential is weaker than the capability
// behind it. The browser MCP endpoint is the live example: an
// unguessable path is all that stands in front of page evaluation and
// workspace file reads, which is a much larger grant than "carries no
// session credential" makes it sound.
//
// Scope is docs/specs/remote-access.md §13. Listeners, HTTP routes, and
// content origins landed in phase 0 and are enumerated ROW BY ROW,
// because each one is a decision somebody made once. RPC methods and
// event channels landed in phase 3 and are enumerated as REGISTRIES —
// one row each, naming the authored table and the gate that reads it —
// because 360 methods and 72 channels are generated or table-driven, and
// copying them here would produce a second list whose only reliable
// property is disagreeing with the first. The Registry row records what
// this package can say that the tables cannot say about themselves:
// which listener carries them, over which routes, and what decides one
// entry for one caller.
package surfaces

// BindingClass is what a listener's bind address admits. It is a
// property of the address the code can be configured to bind, not of the
// address a particular boot happened to use: a listener that reaches the
// LAN only when the user turns it on is still LAN-capable.
type BindingClass string

const (
	// BindLoopback means the bind address is loopback and stays
	// loopback — either a hard-coded literal or a configured value the
	// code refuses unless it is loopback. Reachability is then bounded
	// by the host, and every process on that host is inside the
	// boundary.
	BindLoopback BindingClass = "loopback"

	// BindLANCapable means the bind address is configurable and can
	// name an interface other hosts can reach. Everything about the
	// surface has to hold against a peer that is not on this machine.
	BindLANCapable BindingClass = "lan-capable"
)

// Credential is what a caller must present to be answered. It names the
// strongest thing checked before dispatch; validation that is not a
// secret (peer locality, Origin, Content-Type) belongs in the Why,
// because a check the caller cannot fail is not a credential.
type Credential string

const (
	// CredPageSession is the transport's page credential: an HttpOnly
	// port-qualified cookie, an Authorization: Bearer header, or
	// ?token= for clients that can only build a URL. One validation
	// function, three carriers (internal/transport/credential.go).
	CredPageSession Credential = "page session credential"

	// CredBearerToken is a process-lifetime random token presented in
	// an Authorization header and compared in constant time.
	CredBearerToken Credential = "bearer token"

	// CredTransferGrant is a durable random bearer bound to one authorized
	// conversation handoff, never a reusable device credential.
	CredTransferGrant Credential = "single-operation transfer grant"

	// CredCapabilityHeader is a process-lifetime random token presented
	// in a purpose-named header rather than Authorization, because the
	// caller is a provider hook rather than an HTTP client we wrote.
	CredCapabilityHeader Credential = "capability token header"

	// CredUnguessablePath is a random component of the request path and
	// nothing else. It is a real secret, but it travels in the request
	// line rather than a header, so it lands in any log that records
	// URLs.
	CredUnguessablePath Credential = "unguessable path"

	// CredPeerLocality is no secret at all: the surface answers any
	// caller whose kernel-reported peer address is loopback. Every
	// process on the host is authorized.
	CredPeerLocality Credential = "peer locality only"

	// CredSessionCredential is a durable, signed session credential
	// (internal/identity): it names a device, a user, and a scope set,
	// verifies against a stored signing key, and stops working the
	// instant its row is revoked. The only credential on this list a
	// person can withdraw.
	CredSessionCredential Credential = "session credential"

	// CredPairingToken is a single-use pairing token, spent by the first
	// caller that presents it and dead within minutes either way. It
	// authenticates nothing about WHO is asking — that is what the
	// device key and the owner's verification-number match are for — it
	// authenticates only that the caller received a link the owner
	// produced.
	CredPairingToken Credential = "single-use pairing token"

	// CredRefreshSecret is one link of a rotating refresh chain,
	// presented together with the device key it was issued to. Spending
	// a link twice is what reveals a copy, so this credential's value is
	// as much in its reuse being detectable as in its being secret.
	CredRefreshSecret Credential = "rotating refresh secret"

	// CredPasskeyAssertion is a WebAuthn signature over a challenge this
	// backend issued moments ago, made by a credential the owner
	// registered from an already-authenticated surface. Not a bearer
	// secret at all: nothing transmitted here can be replayed, because
	// the challenge is single-use and the private key never leaves the
	// authenticator.
	CredPasskeyAssertion Credential = "passkey assertion"

	// CredTransferTicket is a single-use ticket minted by an RPC the
	// per-call scope gate already authorized, bound to ONE transfer —
	// which attachment, or which thread plus exactly how many bytes —
	// spent by the first request that presents it, and dead in seconds
	// either way.
	//
	// Weaker than a session credential in one respect and stronger in
	// another, and both belong in the same sentence. Weaker: it travels
	// in the query string, so it lands in any log that records URLs, as
	// CredUnguessablePath does. Stronger: what a copy of it buys is one
	// request for bytes somebody was already authorized to move, within
	// seconds, and only if nobody spent it first — while a session
	// credential names everything its grants reach, for as long as it
	// lives.
	CredTransferTicket Credential = "single-use transfer ticket"

	// CredNone is no check of any kind. Only defensible on a listener
	// that serves nothing, or one whose entire boundary is the bind
	// address plus an explicit opt-in.
	CredNone Credential = "none"
)

// ContentPosture is what leaves the surface, judged by what an engine
// would do with it rather than by what the handler calls it.
type ContentPosture string

const (
	// PostureAppOrigin is HTML, JavaScript and CSS that execute as the
	// application at that origin. Only the build's own bundle may ever
	// carry this posture; see Origin and BytesAuthor.
	PostureAppOrigin ContentPosture = "app origin"

	// PostureStructured is JSON or a framed protocol. Nothing an engine
	// treats as a document, which is what X-Content-Type-Options:
	// nosniff is there to keep true.
	PostureStructured ContentPosture = "structured"

	// PostureProxied is bytes relayed unchanged from a fixed upstream.
	// The posture is the upstream's; this process adds nothing and
	// inspects nothing.
	PostureProxied ContentPosture = "proxied"

	// PostureDiagnostic is developer-facing diagnostic output: an HTML
	// index and binary profile blobs, served with no security headers
	// because the stdlib handler writes them and we do not wrap it.
	PostureDiagnostic ContentPosture = "diagnostic"

	// PostureOpaqueMedia is bytes an engine PAINTS and never parses: an
	// image served under a Content-Type from a closed allow-list, with
	// nosniff, from a payload whose format was verified by reading its
	// signature bytes rather than by believing a header.
	//
	// It exists because attachment bytes are the first content on this
	// tree's own origin that a person or a provider authored, and calling
	// them PostureStructured would be a lie about what they are while
	// calling them PostureAppOrigin would be a lie about what an engine
	// does with them. The distinction is the whole of what
	// TestAuthoredBytesNeverExecute protects: a document executes at the
	// origin that served it, and a PNG does not. Nothing about this
	// posture is safe for a format that can carry script — SVG is
	// deliberately absent from the attachment store's allow-list, and
	// adding it there would make this row wrong rather than making SVG
	// acceptable.
	PostureOpaqueMedia ContentPosture = "opaque media"

	// PostureNone is a listener that serves no bytes at all.
	PostureNone ContentPosture = "none"
)

// BytesAuthor says who wrote the bytes an Origin serves. The rule the
// inventory exists to keep is that AuthorAgentOrUser never appears
// beside PostureAppOrigin: bytes an agent or the user authored do not
// execute where the application executes. TestAuthoredBytesNeverExecute
// enforces it.
type BytesAuthor string

const (
	// AuthorBuild is the embedded frontend bundle. Its bytes are fixed
	// at build time and change only by shipping a new binary.
	AuthorBuild BytesAuthor = "build"

	// AuthorRuntime is this process describing itself — JSON answers,
	// protocol frames, diagnostic output.
	AuthorRuntime BytesAuthor = "runtime"

	// AuthorUpstream is a remote service's bytes, relayed unchanged.
	AuthorUpstream BytesAuthor = "upstream"

	// AuthorAgentOrUser is content a provider process or the person
	// using the app produced. Two origins carry it: attachment bytes on
	// the app transport (opaque media, never a document) and the
	// dev-server preview origin (documents that execute, on a port of
	// their own precisely so they execute nowhere near the app). The
	// rule the pairing with Posture keeps is the one above — never
	// PostureAppOrigin — so adding a third is a decision somebody writes
	// down rather than a property nobody names.
	AuthorAgentOrUser BytesAuthor = "agent or user"
)

// Listener is one bound port.
type Listener struct {
	// Name identifies the surface in prose and in gate failures.
	Name string

	// Package is the import path suffix that owns the bind, without the
	// module prefix ("internal/transport").
	Package string

	Binding    BindingClass
	Credential Credential
	Posture    ContentPosture

	// Sites are the repository-relative source files whose code creates
	// this listener. The gate matches by file rather than by line so an
	// unrelated edit above the bind does not invalidate the row. One
	// file belongs to exactly one row: a file that ever creates two
	// distinct surfaces has to be split, which is the better outcome
	// anyway.
	//
	// Empty exactly when Implicit is set.
	Sites []string

	// Implicit marks a listener a child process opens on our behalf.
	// The gate cannot find it by scanning our source, so nothing but
	// this row records that it exists.
	Implicit bool

	Why string
}

// Route is one pattern registered on an http.ServeMux.
type Route struct {
	// Pattern is the registration string verbatim, method prefix and
	// all ("POST /register", "/{$}"). Verbatim so the gate compares
	// what the source says rather than an interpretation of it.
	Pattern string

	// Listener is the Name of the Listener this route is served from.
	Listener string

	Credential Credential
	Posture    ContentPosture
	Why        string
}

// Origin is a scheme+host+port that serves bytes, described by whose
// bytes they are.
type Origin struct {
	Name string

	// Listener is the Name of the Listener that serves this origin.
	Listener string

	Author  BytesAuthor
	Posture ContentPosture
	Why     string
}

// Registry is a policy table that decides what a caller reaches THROUGH
// a surface, rather than a surface of its own. Two exist: the RPC method
// table and the event-channel table.
//
// A Registry row is a REFERENCE, not a copy. It names where the authored
// table lives, what every row of it must carry, and which function reads
// it at call time — the facts that go stale when somebody moves or
// renames a gate, which is exactly what happened to this tree's origin
// partition. The entries themselves stay in their own package, gated by
// their own tests, because two lists of the same 360 names would agree
// only until the first edit.
type Registry struct {
	// Name identifies the registry in prose and in gate failures.
	Name string

	// Listener is the Name of the Listener that carries it, and Routes
	// are the Patterns on that listener a caller reaches it over. Both
	// are checked against the rows above, so a registry cannot outlive
	// the surface it rides.
	Listener string
	Routes   []string

	// Source is the repository-relative file holding the authored table,
	// and Symbol is the declaration inside it whose elements are the
	// rows. The gate finds them; a rename or a move fails here.
	Source string
	Symbol string

	// RowFields are the fields EVERY element of Symbol must set. They
	// are the decisions the registry exists to record, so an element
	// that omits one is an entry somebody added without classifying —
	// the failure this reference is worth having.
	RowFields []string

	// Gates are the functions that decide one entry for one caller,
	// repository-relative file first. Named because a deleted gate is
	// the drift this row cannot otherwise notice: a table nothing reads
	// still looks complete.
	Gates []string

	Why string
}

// Listeners is every port this repository's code opens, plus the ones
// its child processes open on its behalf.
//
// Verified against the tree on 2026-10-01: 15 listeners across 12
// packages, one of them implicit.
var Listeners = []Listener{
	{
		Name: "nearby computer discovery", Package: "internal/nearby",
		Binding: BindLANCapable, Credential: CredNone, Posture: PostureStructured,
		Sites: []string{"internal/nearby/nearby.go"},
		Why:   "Bounded DNS-SD discovery on private IPv4 interfaces. The responder advertises only an open owner-approved pairing window: display name, backend ID and address, never credentials, certificate pins or project data. Replies are untrusted hints, verified by probing the bootstrap endpoint and then a separately approved SAS exchange. Discovery cannot enroll a device.",
	},
	{
		Name: "Windows LAN forwarding", Package: "internal/nativenetwork",
		Binding: BindLANCapable, Credential: CredNone, Posture: PostureProxied,
		Sites: []string{"internal/nativenetwork/relay.go"},
		Why:   "Opt-in LAN access binds physical Windows private interfaces and forwards raw TCP to this launcher's WSL backend at a non-loopback private address. TLS and all application admission remain at that backend; no owner credential or header is injected. The non-loopback upstream preserves remote peer classification. The relay grants no additional access; its lifecycle follows the authenticated native owner bridge, with bounded concurrent connections and dialing.",
	},
	{
		Name:       "app transport",
		Package:    "internal/transport",
		Binding:    BindLANCapable,
		Credential: CredPageSession,
		Posture:    PostureAppOrigin,
		Sites:      []string{"internal/transport/server.go"},
		Why: "The whole application. Everything the app can do to the " +
			"machine is reachable through the WebSocket this listener " +
			"upgrades, so it is the only surface here whose credential " +
			"is proportionate by construction rather than by being small. " +
			"LAN-capable because Rebind moves it to a routable address at " +
			"the user's request; every bind — boot, ephemeral fallback, " +
			"rebind, rebind retry, rollback — goes through one helper in " +
			"server.go, so the address can change without the posture " +
			"changing with it. It terminates TLS on that SAME port when " +
			"the boot resolved a certificate (internal/servercert): the " +
			"first byte of a connection decides, so a client that pinned " +
			"the self-signed certificate the pairing payload named gets " +
			"an encrypted channel while a browser, which cannot pin, " +
			"keeps the cleartext one. WHICH certificate answers is per " +
			"handshake: a request whose SNI names the user's canonical " +
			"domain is served that domain's certificate — obtained by " +
			"internal/acmecert over DNS-01, or the external pair the user " +
			"configured — and everything else is served the self-signed " +
			"one, so a browser reaches the same listener over real HTTPS " +
			"without un-pinning any paired client. TLS here is " +
			"CONFIDENTIALITY, never authorization — the credential below " +
			"is unchanged by which half a request arrived on. Three " +
			"checks run ahead of it: an Origin allow-list derived from " +
			"the request's own authority, a Host-header guard that on a " +
			"loopback bind rejects every DNS name except the configured " +
			"canonical domain, and — once a call is authenticated — the " +
			"per-call scope gate over the session's grants.",
	},
	{
		Name:       "dev-server preview",
		Package:    "internal/transport",
		Binding:    BindLANCapable,
		Credential: CredTransferTicket,
		Posture:    PostureProxied,
		Sites:      []string{"internal/transport/previewlisten.go", "internal/transport/previewcontent.go"},
		Why: "The shared preview ticket/grant boundary also serves confined HTML " +
			"directories (internal/filepreview) on separately allocated ports. " +
			"Remote content uses the same TLS sources; the on-host file path " +
			"alone binds literal 127.0.0.1 over HTTP, with a non-Secure cookie. " +
			"Each directory has a fresh grant book, os.Root containment, no " +
			"hidden files or directory listings, and no service workers. " +
			"For dev servers, one TLS listener per port in this machine's PREVIEW SET, " +
			"each reverse-proxying to the dev server on the same port " +
			"number of loopback (docs/specs/remote-access.md §7). It is " +
			"the only listener in this tree that carries somebody else's " +
			"application, so three properties are load-bearing at once. " +
			"The FORWARDING SET is an allow-list, never an argument: only " +
			"ports the scan attributed to a thread's own session or " +
			"terminal, plus ports the owner named by hand — a loopback " +
			"proxy that forwarded anywhere would reach every host-local " +
			"service on the box. The ORIGIN is never the app's: a " +
			"different port is a different browser origin, so nothing " +
			"served here reaches the SPA's scripts or storage, and the " +
			"cookie below is named per port because a shared HOST is what " +
			"browsers scope cookies by. The CREDENTIAL never arrives: a " +
			"minted URL carries a single-use 60s ticket bound to " +
			"(principal, port), the first hit spends it for an opaque " +
			"cookie and redirects to the same address without it, and " +
			"every later request re-checks the principal against the live " +
			"session store — so a revoked device loses its previews on the " +
			"next request and a restart ends them all. TLS on network paths, " +
			"because the cookie is Secure and a browser will not store one " +
			"from a cleartext origin that is not localhost. This row is " +
			"the LAN leg; the tailnet leg's bind is the node's own " +
			"(internal/tailnet, the row below).",
	},
	{
		Name:       "tailnet node",
		Package:    "internal/tailnet",
		Binding:    BindLANCapable,
		Credential: CredPageSession,
		Posture:    PostureAppOrigin,
		Sites:      []string{"internal/tailnet/node.go"},
		Why: "The same application as the transport row above, reached from " +
			"the owner's own tailnet instead of the LAN. Off by default and " +
			"lazily constructed: while the setting is false this package " +
			"builds nothing, opens nothing and writes nothing. When it is " +
			"on, an embedded userspace node (tsnet, netstack — no TUN and " +
			"no privilege) accepts on a virtual address only devices the " +
			"owner enrolled can route to, and hands the listener to " +
			"internal/transport's ServeAuxiliary, so the credential, the " +
			"origin allow-list, the Host guard and the per-call scope gate " +
			"are the SAME objects the main bind uses — there is no second " +
			"API and no second credential class. LAN-capable is the " +
			"honest class: the peer is not on this machine, so everything " +
			"about the surface has to hold against an off-host caller, and " +
			"the transport's own rule that a non-loopback upgrade must " +
			"name a live session applies unchanged (the peer address is " +
			"the node's 100.64/10 tailnet IP). What the tailnet itself " +
			"adds is transport-level: every byte is already encrypted and " +
			"authenticated by WireGuard between two enrolled devices " +
			"before this process sees it, which is why no TLS sniffer is " +
			"installed on the cleartext listener. A SECOND listener on 443 " +
			"is attached when the tailnet has HTTPS enabled, terminating a " +
			"certificate tsnet obtains and renews for the node's own ts.net " +
			"name; nothing in this repository mints, stores or presents " +
			"that certificate.",
	},
	{
		Name:       "same-side loopback listener",
		Package:    "internal/app",
		Binding:    BindLoopback,
		Credential: CredPageSession,
		Posture:    PostureAppOrigin,
		Sites:      []string{"internal/app/app_local_listener.go"},
		Why: "The same application as the transport row, on an ephemeral " +
			"::1 port for clients on the backend's side of any WSL " +
			"boundary: the ao CLI that provider sessions run, and the " +
			"local control client. It exists because WSL's virtioproxy " +
			"networking relays in-distro 127.0.0.1 through Windows, which " +
			"refuses bursts of connects, while ::1 stays in the Linux " +
			"kernel. Like the tailnet node it is handed to " +
			"internal/transport's ServeAuxiliary, so the credential, " +
			"origin allow-list, Host guard and scope gate are the main " +
			"bind's own. It never moves off ::1 and Rebind does not touch " +
			"it, so the main bind's LAN capability does not extend to it.",
	},
	{
		Name:       "--connect client stub",
		Package:    "internal/clientmode",
		Binding:    BindLANCapable,
		Credential: CredPageSession,
		Posture:    PostureAppOrigin,
		Sites:      []string{"internal/clientmode/clientmode.go"},
		Why: "Serves the same embedded bundle against a backend on another " +
			"host. It mints its OWN page credential and keeps the upstream " +
			"one server-side, carrying /ws through a reverse proxy with that " +
			"credential attached in Go — the page never holds a credential " +
			"for the upstream, and SPA code is identical across embedded, " +
			"--connect and remote-browser boots. Which upstream credential " +
			"depends on how the stub was started: the backend's launch token " +
			"as a bearer header, or — when it was started from a pairing " +
			"link — the rotating device session it holds durably, presented " +
			"over TLS pinned to the certificate the payload named " +
			"(internal/deviceclient). LAN-capable for the same reason as the " +
			"transport: BindAddr is the user's.",
	},
	{
		Name:       "harness control plane",
		Package:    "internal/harness/control",
		Binding:    BindLoopback,
		Credential: CredBearerToken,
		Posture:    PostureStructured,
		Sites:      []string{"internal/harness/control/server.go"},
		Why: "How mock providers collect their scenario assignment and " +
			"report what they were sent, and how the fake forge CLI " +
			"(ao-mockforge) gets its answers. Present only in a --harness " +
			"or --soak boot, " +
			"but enumerated unconditionally: a listener that exists in some " +
			"boots is a listener. The token is per-process random and " +
			"compared in constant time, and a failed check answers 404 " +
			"rather than 401 so an unauthenticated caller cannot " +
			"distinguish a wrong token from a wrong port.",
	},
	{
		Name:       "harness fake forge API",
		Package:    "internal/harnessrpc",
		Binding:    BindLoopback,
		Credential: CredBearerToken,
		Posture:    PostureStructured,
		Sites:      []string{"internal/harnessrpc/forge.go"},
		Why: "The fake forge's HTTP listener: what an isolated boot's " +
			"forge API transport (internal/forgeapi, Options.Isolated) " +
			"talks to instead of GitHub and GitLab. Present only in a " +
			"--harness or --soak boot. Behind the token is the seeded " +
			"forge fixture, read-only apart from the invocation log. The " +
			"token is per-process random, travels as a header a browser " +
			"navigation cannot send, and is compared in constant time; a " +
			"failed check answers 401 as a forge would, because the app's " +
			"handling of that answer is what the fake exists to exercise.",
	},
	{
		Name:       "built-in MCP endpoints",
		Package:    "internal/threadmcp",
		Binding:    BindLoopback,
		Credential: CredUnguessablePath,
		Posture:    PostureStructured,
		Sites:      []string{"internal/threadmcp/server.go"},
		Why: "The row this inventory exists for. Behind the path sit page " +
			"evaluation and workspace file reads — a far larger grant than " +
			"'holds no session credential' suggests, and the credential is " +
			"a path component, which is the carrier most likely to be " +
			"written to a log. It cannot bind lazily: the URL rides the " +
			"provider CLI's argv at spawn. Three checks narrow who can " +
			"reach it, none of which is a secret and so none of which is " +
			"the Credential: the peer must be loopback per the accepted " +
			"socket's RemoteAddr, the request must carry no Origin (a " +
			"local process never sends one, a document always does), and " +
			"it must declare Content-Type: application/json, which forces " +
			"a preflight that the 405 on OPTIONS then refuses.",
	},
	{
		Name:       "claudetui hook relay",
		Package:    "internal/provider/claudetui",
		Binding:    BindLoopback,
		Credential: CredCapabilityHeader,
		Posture:    PostureStructured,
		Sites:      []string{"internal/provider/claudetui/hookrelay.go"},
		Why: "Receives Claude Code's hook callbacks and turns them back " +
			"into envelopes for the parser, including the compaction " +
			"lifecycle and AskUserQuestion answers. The token goes in " +
			"X-AO-Hook-Token rather than Authorization because the caller " +
			"is a hook command we configure, not an HTTP client we wrote, " +
			"and the peer-locality check runs first.",
	},
	{
		Name:       "claudetui upstream gateway",
		Package:    "internal/provider/claudetui",
		Binding:    BindLoopback,
		Credential: CredPeerLocality,
		Posture:    PostureProxied,
		Sites:      []string{"internal/provider/claudetui/gateway.go"},
		Why: "Injected as ANTHROPIC_BASE_URL for the spawned claude so the " +
			"app can classify and drive turns. It forwards to a FIXED " +
			"upstream and injects no credential of its own — the caller's " +
			"headers are the only authorization — so peer locality is a " +
			"proportionate boundary here in a way it would not be on a " +
			"surface that held a credential. Rejecting a non-loopback peer " +
			"also removes the asymmetry with the hook relay beside it.",
	},
	{
		Name:       "pprof diagnostics",
		Package:    "internal/observability/pprofserve",
		Binding:    BindLoopback,
		Credential: CredNone,
		Posture:    PostureDiagnostic,
		Sites:      []string{"internal/observability/pprofserve/pprofserve.go"},
		Why: "Off unless AGENT_OVERFLOW_PPROF enables it (a bare enable " +
			"binds [::1]:6363). The requested address is refused unless it " +
			"is loopback, and the bound listener is closed unless the " +
			"kernel reports a loopback address, since WSL virtioproxy has " +
			"turned a fixed 127.0.0.1 bind into one on every interface. " +
			"The opt-in plus the bind constraint are the entire boundary — " +
			"there is no credential to add without inventing a second " +
			"one. Heap and goroutine dumps disclose whatever the process " +
			"holds, so widening the bind is not a configuration change but " +
			"a different surface.",
	},
	{
		Name:       "CDP relay endpoint",
		Package:    "internal/cdprelay",
		Binding:    BindLoopback,
		Credential: CredPeerLocality,
		Posture:    PostureProxied,
		Sites:      []string{"internal/cdprelay/endpoint.go"},
		Why: "The WSL half of the embedded browser pane. It exists only " +
			"where the executable built a relay (the WSL deployment), and " +
			"it binds an ephemeral ::1 port so chromedp inside the backend can dial " +
			"a CDP endpoint that actually lives in the Windows launcher. " +
			"Peer locality is the whole check, and the capability behind " +
			"it is large: a caller reaching it drives the pane's WebView2 " +
			"controllers. What keeps that proportionate is the second " +
			"half of the pair — a stream only goes anywhere once the " +
			"launcher has dialled /browser-cdp with the launch " +
			"credential, so an unauthenticated local caller finds " +
			"ErrTunnelDown and nothing else. Direction is the property: " +
			"the launcher dials the backend, never the reverse.",
	},
	{
		Name:       "WebView2 debug-port reservation",
		Package:    "internal/webview2host",
		Binding:    BindLoopback,
		Credential: CredNone,
		Posture:    PostureNone,
		Sites:      []string{"internal/webview2host/host_windows.go"},
		Why: "Not a server: freeLoopbackPort binds 127.0.0.1:0 to learn a " +
			"free port number and closes it in the same function, so no " +
			"handler is ever attached and no byte is ever written. The " +
			"number then goes to Chromium's --remote-debugging-port, and " +
			"the surface that ends up on it is the 'managed Chrome " +
			"DevTools port' row below, not this one. Enumerated because " +
			"the gate matches on the bind.",
	},
	{
		Name:       "loopback test servers",
		Package:    "internal/loopback/loopbacktest",
		Binding:    BindLoopback,
		Credential: CredNone,
		Posture:    PostureNone,
		Sites:      []string{"internal/loopback/loopbacktest/server.go"},
		Why: "Used only by tests; no application package imports it. It " +
			"moves an httptest server " +
			"from 127.0.0.1 to loopback.EphemeralIPv6 so that a test " +
			"dialing localhost through loopback.Dialer, which tries ::1 " +
			"first, reaches that server and not an unrelated listener on " +
			"the same port number. The handler is the test's own.",
	},
	{
		Name:       "managed Chrome DevTools port",
		Package:    "internal/threadmcp",
		Binding:    BindLoopback,
		Credential: CredUnguessablePath,
		Posture:    PostureStructured,
		Implicit:   true,
		Why: "The implicit one, and the reason Implicit exists as a field. " +
			"No line of this repository binds it: chromedp's ExecAllocator " +
			"appends --remote-debugging-port=0 whenever the caller has not " +
			"set the flag (verified in chromedp v0.16.0 allocate.go:165), " +
			"Chrome binds it on 127.0.0.1, and chromedp reads the resulting " +
			"URL from the child's stderr. Behind it is full control of the " +
			"managed browser, guarded by the random browser-target id in " +
			"the WebSocket path. It went unnamed by any inventory until " +
			"the 2026-08-30 audit, which is the case for enumerating what " +
			"our children open and not only what we open.",
	},
	{
		Name:       "hosted push relay",
		Package:    "cmd/ao-push-relay",
		Binding:    BindLANCapable,
		Credential: CredCapabilityHeader,
		Posture:    PostureStructured,
		Sites:      []string{"cmd/ao-push-relay/main.go"},
		Why: "Standalone Cloud Run HTTP server that forwards end-to-end " +
			"encrypted push envelopes from paired AO hosts to Google FCM " +
			"(and future APNs). Never runs inside the desktop or headless " +
			"AO binary. Enrollment (/v1/installations/challenge) is rate-limited " +
			"and requires silent push nonce receipt; all grant management " +
			"and sends require a per-installation or per-grant 256-bit " +
			"bearer secret in X-AO-Authorization (hashed with SHA-256 at " +
			"rest in Firestore). The relay never receives plaintext titles, " +
			"bodies, routes, or AO credentials.",
	},
}

// Routes is every pattern registered on an http.ServeMux in the tree.
//
// The spec asks phase 0 for the transport and --connect muxes. The rows
// below cover all four muxes instead, because scoping the gate to two
// packages would mean an exclusion rule for the other two, and an
// exclusion rule is the shape of thing this package exists to avoid. The
// extra cost is eight rows.
var Routes = []Route{
	// internal/transport — the dev-server preview mux. One pattern,
	// because the whole port is one route: everything under it is the
	// dev server's own path space and this process interprets none of it.
	{
		Pattern:    "/",
		Listener:   "dev-server preview",
		Credential: CredTransferTicket,
		Posture:    PostureProxied,
		Why: "The whole port, served by a confined HTML directory handler or " +
			"forwarded to the dev server on the same port " +
			"number of loopback. The ticket buys a per-port cookie on the " +
			"first hit and the cookie's principal is re-checked on every " +
			"request after it; a request with neither gets one plain-text " +
			"sentence and nothing else. Deliberately NOT wrapped in " +
			"WriteSecurityHeaders — the bytes are the dev server's, the " +
			"posture is theirs, and a Content-Security-Policy this process " +
			"invented would silently break somebody's application. It is " +
			"the one route excluded by name from " +
			"TestEveryHTTPRouteCarriesThePolicy, with devgateway_contract_test.go " +
			"holding the rules that replace it: the exchange, the cookie " +
			"flags, the per-request session check, the Host/Origin rewrite " +
			"and the Location rewrite.",
	},

	// internal/transport — the app transport mux.
	{
		Pattern:    "/bootstrap.json",
		Listener:   "app transport",
		Credential: CredPageSession,
		Posture:    PostureStructured,
		Why: "Exchanges a one-time ?t= ticket for the HttpOnly page " +
			"cookie and returns the connection parameters. The one route " +
			"that mints a credential rather than spending one, which is " +
			"why the Host guard and the Origin allow-list both cover it. " +
			"A live durable session also admits it (without the cookie " +
			"mint): the paired-device page holds no page credential " +
			"after a backend restart, and the manifest must not be " +
			"stricter than the /ws upgrade it describes. Until the backend " +
			"is ready it answers 503 with the boot's phase and step, behind " +
			"the same credential checks, and every route except this one, " +
			"/healthz, /pageurl and the assets closes without an answer.",
	},
	{
		Pattern:    "/ws",
		Listener:   "app transport",
		Credential: CredPageSession,
		Posture:    PostureStructured,
		Why: "The WebSocket upgrade: every RPC and every event, so the " +
			"whole authorization model hangs off this route. Origin is " +
			"validated in our own code because a handshake is not subject " +
			"to the cross-origin read rules, and a foreign Origin is " +
			"refused on loopback too. The launch credential alone admits " +
			"a peer on THIS machine; a peer that is not must also name a " +
			"live durable session, because a connection with no session " +
			"id is one no revocation can reach.",
	},
	{
		Pattern:    "/pageurl",
		Listener:   "app transport",
		Credential: CredPageSession,
		Posture:    PostureStructured,
		Why: "Answers a freshly minted page URL, for consumers that " +
			"navigate more than once and cannot reuse a single-use ticket " +
			"— the Windows launcher's reload, ao-harness, the e2e rig. " +
			"Two shapes: plain text with the ticket on the URL for a " +
			"browser, JSON with the two halves apart for a host that " +
			"owns its window and injects the ticket instead. Loopback-only: " +
			"off-host peers are rejected with 404 before authentication or " +
			"ticket minting. Minting a credential requires presenting one.",
	},
	{
		Pattern:    "/healthz",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureStructured,
		Why: "The only route on this listener that checks nothing, and " +
			"deliberately: its consumers — the SPA's pre-WS compatibility " +
			"check, bare-URL passkey discovery, and the update watchdog — " +
			"run precisely when no valid credential is held, and a gated " +
			"health route answers 404 for a restarted backend, which is " +
			"indistinguishable from down and is the exact condition it " +
			"exists to detect. What it discloses is the version string, " +
			"the backend id, and whether passkey sign-in is ready on this " +
			"host (reported only once ready and only for a live relying " +
			"party host such as the canonical domain or active tailnet " +
			"HTTPS host, from live in-memory state), none of " +
			"which authorizes anything. Two checks it does keep, neither a " +
			"credential: the same Host guard as the credentialled routes, " +
			"and no Access-Control-Allow-Origin, so a foreign page may " +
			"issue the request and can never read the answer. Readiness " +
			"stays on /bootstrap.json's 503 rather than being folded in " +
			"here — a probe that conflates booting with unreachable is " +
			"what its consumers are trying to avoid.",
	},
	{
		Pattern:    "/auth/pair/nearby",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureStructured,
		Why:        "Owner-opened, bounded committed-DH pairing bootstrap. Discovery and the exchange grant no access. Only the committed client can decrypt the invitation, which enrolls an inert session through /auth/pair; owner comparison of independently derived digits activates it. Shares auth origin, host, body and peer budgets. No comparison digits or plaintext invitation leave this route.",
	},
	{
		Pattern:    "/auth/pair",
		Listener:   "app transport",
		Credential: CredPairingToken,
		Posture:    PostureStructured,
		Why: "Pairing redemption, and the one route whose caller is " +
			"expected to hold nothing else — a device that has never met " +
			"this backend has only the token from the owner's link. What " +
			"stands in front of it is not a stronger credential but a " +
			"weaker grant: the token is single-use and minutes old, the " +
			"device must present the key it generated first, and the " +
			"session it produces admits NOTHING until the owner matches a " +
			"verification number derived from that same key. Registered " +
			"only when Config.AuthEndpoints is set.",
	},
	{
		Pattern:    "/auth/token/recover",
		Listener:   "app transport",
		Credential: CredRefreshSecret,
		Posture:    PostureStructured,
		Why: "Recoverable rotation requires the predecessor, a saved successor " +
			"and a fresh device proof bound to this path. Identity checks possession " +
			"before recovering or declaring reuse; one durable transaction changes " +
			"the refresh generation and rechecks revocation. This separate path " +
			"prevents an older server from ignoring the successor and spending " +
			"the predecessor as a legacy renewal. Unsupported or incomplete " +
			"recovery requests never reach the credential issuer.",
	},
	{
		Pattern:    "/auth/token",
		Listener:   "app transport",
		Credential: CredRefreshSecret,
		Posture:    PostureStructured,
		Why: "Credential rotation. The secret alone is deliberately not " +
			"enough on any listener, loopback included: the device key " +
			"rides X-AO-Device-Key and is checked before the secret is " +
			"spent, so a copy of the secret cannot self-renew. Presenting " +
			"a SPENT secret revokes the whole family rather than being " +
			"answered, which is what makes a copy detectable at all.",
	},
	{
		Pattern:    "/auth/passkey/begin",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureStructured,
		Why: "Starts a passkey sign-in ceremony for a browser that holds " +
			"nothing at all — which is the point of the route, since a " +
			"passkey is how a device this backend has never seen signs in " +
			"with no code to type. What it hands back authorizes nothing: " +
			"a random challenge, spendable only by producing a signature " +
			"from a credential the owner registered here earlier, single " +
			"use, and expiring in minutes. It names no account and accepts " +
			"no body, so it cannot be asked whether a given person has a " +
			"passkey. Registered whenever Config.AuthEndpoints is set; a " +
			"backend with no canonical domain answers the typed " +
			"passkey_unavailable rather than making the route come and go " +
			"with a setting.",
	},
	{
		Pattern:    "/auth/passkey/finish",
		Listener:   "app transport",
		Credential: CredPasskeyAssertion,
		Posture:    PostureStructured,
		Why: "Completes a sign-in ceremony and answers with the same " +
			"credential pair pairing redemption produces, because what a " +
			"device holds afterwards is identical. The assertion is " +
			"verified against the challenge this backend issued, at the " +
			"relying party it pinned when it issued it, and the ceremony " +
			"is deleted on the FIRST attempt whether it verified or not. " +
			"A device key rides X-AO-Device-Key exactly as it does on " +
			"/auth/pair: the passkey proves the person, and the device row " +
			"is what a revocation later reaches.",
	},
	{
		Pattern:    "/auth/ticket",
		Listener:   "app transport",
		Credential: CredSessionCredential,
		Posture:    PostureStructured,
		Why: "Mints the single-use, seconds-lived ticket a client presents " +
			"on the /ws upgrade, so a session credential never rides a " +
			"WebSocket URL — where it would land in history, proxy logs " +
			"and screenshots. Authenticated through the same hook the " +
			"upgrade uses, so it can never be a way around a proof that " +
			"path demands. A caller naming no session gets the " +
			"unfingerprintable 404: there is nothing to bind a ticket to.",
	},
	{
		Pattern:    "GET /attachments/{threadID}/{attachmentID}",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureOpaqueMedia,
		Why: "One attachment's bytes, streamed. It exists because the " +
			"alternative was worse in a way no credential fixes: every " +
			"attachment byte used to ride base64 inside a single WebSocket " +
			"RPC frame, so a 10 MiB image became a ~13.4 MB frame on the " +
			"same socket as the live event stream. The ticket is minted by " +
			"a threads:read call the per-RPC gate authorized, names ONE " +
			"(thread, attachment) pair, and is spent by the first request " +
			"— and the path is compared against that subject rather than " +
			"read from it, so a request naming a different attachment is " +
			"refused rather than served whatever the ticket said. What " +
			"leaves is an image under a Content-Type from the attachment " +
			"store's closed allow-list, verified at upload time by its " +
			"signature bytes rather than by a header, with nosniff and " +
			"Cache-Control: no-store — the URL carried a single-use " +
			"credential, so a shared cache holding the response would hold " +
			"the attachment past the one request authorized to read it. " +
			"Deliberately NOT behind the Origin allow-list that guards /ws " +
			"and /bootstrap.json: that check exists to stop a foreign page " +
			"spending an ambient cookie, and nothing here is authorized by " +
			"one, so a foreign page can cause the request and cannot " +
			"produce the ticket that makes it mean anything. One origin " +
			"may READ the answer, and only that one: the phone shell's " +
			"fixed page origin (transport.ShellOrigin), which runs the " +
			"same client code every other boot runs and cannot be " +
			"same-origin by construction. No credentials flag rides that " +
			"answer, so no browser is invited to attach an ambient " +
			"credential here either. Deliberately not rate " +
			"limited either: a peer cannot repeat a request whose " +
			"admission was spent, and the work behind it was authorized " +
			"one attachment at a time by a call that already passed the " +
			"budgeted socket.",
	},
	{
		Pattern:    "OPTIONS /attachments/{threadID}/{attachmentID}",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The CORS preflight for the download route, and it exists " +
			"only because that route is registered method-qualified: the " +
			"mux answers an unmatched method with 405, which a browser " +
			"reads as a refused preflight, and the transfer then never " +
			"starts. It checks no credential because a preflight carries " +
			"none by specification — a browser strips them — and it does " +
			"no work and discloses nothing: an admitted origin (the phone " +
			"shell's fixed one, transport.ShellOrigin) gets 204 and the " +
			"allow headers, and every other caller gets the same 404 the " +
			"listener gives a path that does not exist. What may actually " +
			"be read is decided by the real request's ticket, which this " +
			"route neither sees nor mints.",
	},
	{
		Pattern:    "GET /attachments/forge/{contentID}",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureOpaqueMedia,
		Why: "One forge-hosted PR/MR attachment's bytes, streamed. The " +
			"media a review references lives behind the author's gh / " +
			"glab login — a GitLab /uploads/ image, a GitHub " +
			"user-attachments video — so a phone, a browser on another " +
			"machine, and any private instance behind a VPN all showed " +
			"it as broken. The backend that owns the pull request fetches " +
			"it with the user's own CLI session and serves it here, which " +
			"is the same answer the review pane already gives for a diff " +
			"and a CI log. Admission is the same single-use, " +
			"subject-bound ticket its sibling download route uses, minted " +
			"by a git:operate call that validated the PR reference and " +
			"the reference's own shape before any subprocess ran; the " +
			"subject is an opaque cache id, the path is compared against " +
			"it rather than read from, and an id the bounded cache " +
			"expired answers the same 404 a spent ticket does. What " +
			"leaves is narrowed by KIND, decided from the payload's " +
			"signature rather than from its extension or the forge's own " +
			"header: an image, video or audio body goes out under the " +
			"type its bytes proved (an image possibly as a display-size " +
			"derivative held under its own id, and an SVG also with an " +
			"attachment disposition, because it is markup that can run " +
			"script), and EVERYTHING else goes out as " +
			"application/octet-stream with an attachment disposition, so " +
			"a PDF or an HTML document a comment linked can never render " +
			"at the SPA origin. nosniff and Cache-Control: no-store as " +
			"on every ticketed transfer. Not Origin-guarded and not rate " +
			"limited, for the reasons argued on the row above: no ambient " +
			"credential is in play, and the admission is already a " +
			"bounded-issuance token spent by its first presentation.",
	},
	{
		Pattern:    "OPTIONS /attachments/forge/{contentID}",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The forge-attachment route's preflight, for the reason its " +
			"two siblings have one: that route is registered " +
			"method-qualified, and the mux answers an unmatched method " +
			"with 405, which a browser reads as a refused preflight. No " +
			"credential to check, no work done, 204 with the allow " +
			"headers for the one admitted origin and the listener's " +
			"ordinary 404 for anybody else.",
	},
	{
		Pattern:    "GET /attachments/image/{contentID}",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureOpaqueMedia,
		Why: "One local image rendered markdown references by path, " +
			"one side of a review diff file (GetReviewDiffImage, " +
			"GetEditDiffImage, files:read), or an image blob of a " +
			"workspace's repository by its id (GetGitBlobImage, " +
			"files:read), streamed. These used to ride base64 inside a single RPC " +
			"answer, the cost the attachment download route exists to " +
			"remove, and could not be served smaller than the file. The " +
			"backend that owns the thread gates the path through the " +
			"editor-link gate, proves by signature that the bytes are an " +
			"image a browser displays, and holds either the file's " +
			"identity (path, size, modification time), a display-size " +
			"derivative, a review diff side's bytes read at the " +
			"diff's pinned sides, or a blob's bytes or derivative, " +
			"under an opaque cache id; the files:read call " +
			"that did that mints the ticket. Admission is the same " +
			"single-use, subject-bound ticket its siblings use, from a " +
			"book of its own so no other route's ticket is spendable " +
			"here; the path is compared against the subject, and an id " +
			"the bounded cache expired, or an original whose file changed " +
			"since it was resolved, answers the same 404 a spent ticket " +
			"does. Nothing but an image reaches the route, under the type " +
			"its bytes proved. An SVG also carries an attachment " +
			"disposition and a sandboxed policy that allows no script: " +
			"it is markup that can run script, and a navigation to this " +
			"URL must download it rather than render it at the SPA " +
			"origin. nosniff and Cache-Control: no-store " +
			"as on every ticketed transfer. Not Origin-guarded and not " +
			"rate limited, for the reasons argued on the download row.",
	},
	{
		Pattern:    "OPTIONS /attachments/image/{contentID}",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The local-image route's preflight, for the reason its " +
			"siblings have one: that route is registered method-qualified, " +
			"and the mux answers an unmatched method with 405, which a " +
			"browser reads as a refused preflight. No credential to check, " +
			"no work done, 204 with the allow headers for the one admitted " +
			"origin and the listener's ordinary 404 for anybody else.",
	},
	{
		Pattern:    "OPTIONS /attachments/upload",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The upload route's preflight, for the reason its download " +
			"sibling has one. Same shape: no credential to check, no work " +
			"done, 204 with the allow headers for the one admitted origin " +
			"and the listener's ordinary 404 for anybody else.",
	},
	{
		Pattern:    "OPTIONS /attachments/dictation",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The dictation upload's preflight, for the reason the " +
			"attachment upload has one. No credential to check, no work " +
			"done, 204 with the allow headers for the one admitted origin " +
			"and the listener's ordinary 404 for anybody else.",
	},
	{
		Pattern:    "/transfers/",
		Listener:   "app transport",
		Credential: CredTransferGrant,
		Posture:    PostureStructured,
		Why: "Computer-to-computer handoff status, bounded archive chunks, preparation and activation. " +
			"A live lookup binds the bearer to one operation authorized through bound RPCs; " +
			"cookies and launch credentials grant nothing. TLS is required off loopback. " +
			"Activation separately requires the source secret released after durable retirement. " +
			"No CORS, no credentials in URLs, no arbitrary file paths. A separate per-peer " +
			"budget bounds authorization work without spending pairing/reconnect budgets.",
	},
	{
		Pattern:    "PUT /attachments/upload",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureStructured,
		Why: "The write half, and the one route on this listener whose " +
			"body is large by design. The ticket is minted by an " +
			"attachments:write call that refused an over-cap size BEFORE " +
			"minting, and its subject carries everything the stored row " +
			"will say about these bytes — thread, filename, content type, " +
			"exact length. The request contributes the bytes and nothing " +
			"else: a filename read off a header would be a caller " +
			"describing a payload it is in the middle of sending. The cap " +
			"is enforced DURING the read rather than from Content-Length, " +
			"because a declared length is a claim and a chunked body " +
			"declares nothing; a body that overruns is cut off mid-stream " +
			"and answered 413, and one that under-delivers is refused " +
			"rather than stored short. It answers the created row as JSON, " +
			"which is why the posture is structured while its sibling's is " +
			"not. Single-shot: a failed upload is retried by minting " +
			"again, since resumable transfer is deferred to the phone " +
			"waves and every body here is at most 10 MiB.",
	},
	{
		Pattern:    "PUT /attachments/dictation",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureNone,
		Why: "One piece of a recording uploaded for dictation while the " +
			"client records. The ticket is minted by a threads:operate call " +
			"on the connection that opened the recording, and its subject " +
			"names the recording, the piece's place in it and its exact " +
			"length; the request contributes the bytes and nothing else. " +
			"The length is capped DURING the read, as on the attachment " +
			"upload, and the recording itself refuses a piece out of order " +
			"or past its size cap. Answers 204 with no body. The bytes stay " +
			"in memory until the recording is finished or abandoned.",
	},
	{
		Pattern:    "PUT /attachments/tracker/upload",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureStructured,
		Why: "One file attached to an issue tracker ticket. The ticket is " +
			"minted by a tracker:operate call on the computer that holds " +
			"the tracker connection, which refused a tracker that stores " +
			"no files and a size over the largest file it stores; its " +
			"subject names the connection, the ticket, the filename and " +
			"the exact length, and the request contributes the bytes and " +
			"nothing else. The bytes stream through to the tracker as they " +
			"arrive, under the declared length and capped DURING the read; " +
			"a body that ends short, runs long or stops arriving fails the " +
			"tracker request before it completes, so nothing is attached. " +
			"Answers the write's outcome as JSON, or a refusal's code and " +
			"sentence as JSON with a 4xx. nosniff and Cache-Control: " +
			"no-store as on every ticketed transfer. Not Origin-guarded and " +
			"not rate limited, for the reasons argued on the attachment " +
			"download row.",
	},
	{
		Pattern:    "OPTIONS /attachments/tracker/upload",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The tracker upload's preflight, for the reason the " +
			"attachment upload has one. No credential to check, no work " +
			"done, 204 with the allow headers for the one admitted origin " +
			"and the listener's ordinary 404 for anybody else.",
	},
	{
		Pattern:    "GET /attachments/tracker/{attachmentID}",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureOpaqueMedia,
		Why: "One attachment of an issue tracker ticket, streamed from the " +
			"tracker as it arrives. The ticket is minted by a tracker:read " +
			"call that found the attachment on the ticket a subscription " +
			"shows, with no tracker request; the path is compared against " +
			"its subject. Whatever the file is, it goes out as " +
			"application/octet-stream with an attachment disposition, so " +
			"nothing a tracker user attached can render at the SPA origin. " +
			"The status waits for the first byte, so a failure before it " +
			"answers a refusal's code and sentence as JSON; one after it " +
			"ends the response short. nosniff and Cache-Control: no-store " +
			"as on every ticketed transfer. Not Origin-guarded and not " +
			"rate limited, for the reasons argued on the attachment " +
			"download row.",
	},
	{
		Pattern:    "OPTIONS /attachments/tracker/{attachmentID}",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The tracker download's preflight, for the reason its " +
			"siblings have one. No credential to check, no work done, 204 " +
			"with the allow headers for the one admitted origin and the " +
			"listener's ordinary 404 for anybody else.",
	},
	{
		Pattern:    "GET /attachments/speech/{speechID}",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureOpaqueMedia,
		Why: "One section read aloud in an OpenAI voice, as a WAV file. " +
			"The threads:operate call that admitted the section (bounded " +
			"in count, length and lifetime by internal/readaloud) mints the " +
			"ticket, from a book of its own, and the path is compared " +
			"against its subject. The fetch is what spends the user's key: " +
			"the backend re-checks the Settings > Voice switch, reads the " +
			"key, asks OpenAI under the request's context so an aborted " +
			"fetch cancels the call, as does a write to the switch, and " +
			"answers audio/wav it built itself around OpenAI's PCM. A " +
			"failure answers a 4xx or 5xx (403 only for the switch being " +
			"off or written since the section was admitted) with a " +
			"short plain-text message this tree wrote, OpenAI's text only " +
			"after the openai package scrubbed it. nosniff and " +
			"Cache-Control: no-store as on every ticketed transfer. Not " +
			"Origin-guarded and not rate limited, for the reasons argued " +
			"on the download row; concurrent syntheses are capped by the " +
			"backend instead, a clip holds its place under that cap until " +
			"its response is written, and the whole fetch has a two minute " +
			"window.",
	},
	{
		Pattern:    "OPTIONS /attachments/speech/{speechID}",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The read-aloud route's preflight, for the reason its " +
			"siblings have one: that route is registered method-qualified, " +
			"and the mux answers an unmatched method with 405, which a " +
			"browser reads as a refused preflight. No credential to check, " +
			"no work done, 204 with the allow headers for the one admitted " +
			"origin and the listener's ordinary 404 for anybody else.",
	},
	{
		Pattern:    "GET /bundle/manifest.json",
		Listener:   "app transport",
		Credential: CredSessionCredential,
		Posture:    PostureStructured,
		Why: "The SHA-256 manifest of the SPA this backend serves, and " +
			"half of the phone shell's update channel (internal/bundle, " +
			"docs/specs/remote-access.md §9). The credential is the PAIRED " +
			"session and deliberately not the page cookie — the same check " +
			"/bootstrap.json falls back to, session credential plus the " +
			"device proof its enrolment bound. That is a property of the " +
			"consumer rather than a hardening choice: the consumer is a " +
			"page at transport.ShellOrigin, which holds no cookie for this " +
			"backend and could not be sent one, so admitting the cookie " +
			"would only widen the door to something this surface cannot " +
			"revoke. A caller naming no session gets the same 404 an " +
			"unpaired remote gets at the manifest, loopback pages included. " +
			"What leaves is a list of paths, digests and sizes — no bytes " +
			"of the bundle itself — under no-store, because a cached copy " +
			"would let a shell decide against a manifest the backend has " +
			"already replaced. TIER RULE (spec §9): only owner-tier " +
			"backends may supply bundles, since one that misbehaves can " +
			"reach the phone's device key through an update; every session " +
			"this backend can issue today is owner-tier, so the comparison " +
			"has nothing to compare and the gate to add when peer and hub " +
			"sessions exist belongs in bundleSessionAdmits. Not rate " +
			"limited: a live paired session is required, so no unadmitted " +
			"caller can repeat the request for free.",
	},
	{
		Pattern:    "OPTIONS /bundle/manifest.json",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The manifest route's CORS preflight, and it exists only " +
			"because that route is registered method-qualified: the mux " +
			"answers an unmatched method with 405, which a browser reads " +
			"as a refused preflight and the fetch never starts. No " +
			"credential by specification (a browser strips them from a " +
			"preflight), no work, and nothing disclosed: 204 with the " +
			"allow headers for the one admitted origin, and the " +
			"listener's ordinary 404 for anybody else.",
	},
	{
		Pattern:    "GET /bundle/archive.zip",
		Listener:   "app transport",
		Credential: CredSessionCredential,
		Posture:    PostureAppOrigin,
		Why: "The other half: the deflated zip of exactly the files the " +
			"manifest names, which a paired shell unzips and then RUNS as " +
			"its application. It is the build's own bundle, which is what " +
			"makes PostureAppOrigin the honest classification even though " +
			"nothing executes it at THIS origin — the bytes are the app, " +
			"and the surface that hands them over is handing over code. " +
			"Same credential and same tier rule as the manifest beside it, " +
			"for the same reason; the spec's ruling (2026-09-01) is that " +
			"release signing is cut and the paired session over pinned TLS " +
			"IS the integrity boundary, with each file verified against " +
			"the manifest served on that same session, so a bundle is " +
			"exactly as trusted as the backend the device chose to pair " +
			"with. Served through http.ServeContent so Range comes free — " +
			"a phone that lost a 5 MB transfer at 90% resumes it — under " +
			"no-store and with the transfer window that replaces the " +
			"server's 60s write timeout, since this is the largest body " +
			"this listener serves. No modification time is published: the " +
			"archive carries none by construction, and inventing one would " +
			"invite revalidation against a clock rather than against the " +
			"content id the hello frame already gave the client.",
	},
	{
		Pattern:    "OPTIONS /bundle/archive.zip",
		Listener:   "app transport",
		Credential: CredNone,
		Posture:    PostureNone,
		Why: "The archive route's preflight, for the reason its manifest " +
			"sibling has one. Same shape, same answers.",
	},
	{
		Pattern:    "/browser-cdp",
		Listener:   "app transport",
		Credential: CredPageSession,
		Posture:    PostureProxied,
		Why: "The Windows launcher's CDP relay connection, registered only " +
			"when Config.CDPTunnel is set — the WSL deployment and nowhere " +
			"else, so on every other build the path does not exist. Three " +
			"checks, none optional: the loopback Host guard, the launch " +
			"credential through the same upgrade /ws uses (never a session " +
			"ticket), and the kernel-reported peer address. A caller that " +
			"got through would be driving real browser windows on the " +
			"user's desktop. Once upgraded it carries no RPC and no event " +
			"ring: the socket is handed whole to internal/cdprelay, which " +
			"owns the codec, so no method table or channel policy applies.",
	},
	{
		Pattern:    "/ws/backend/",
		Listener:   "app transport",
		Credential: CredPageSession,
		Posture:    PostureProxied,
		Why: "One page socket carried to a machine that is not this one, " +
			"registered only when Config.AttachedBackends is set. It is " +
			"how a desktop drives several computers from one window " +
			"without the page ever holding more than one credential: the " +
			"page presents THIS listener's cookie, and the pinned device " +
			"session for the far machine is attached inside this process " +
			"and never reaches the browser. Narrower than /ws by one " +
			"check, deliberately — the peer must be on this machine. An " +
			"off-host client realizes the same seam by opening its own " +
			"socket to each backend with its own paired session, so " +
			"carrying it through here would lend a device this machine's " +
			"credential for a machine it never paired with. Once carried " +
			"the bytes are opaque: internal/backendproxy splices the 101 " +
			"and no method table or channel policy applies on this side.",
	},
	{
		Pattern:    "/bootstrap/",
		Listener:   "app transport",
		Credential: CredPageSession,
		Posture:    PostureStructured,
		Why: "One attached machine's manifest, answered with that " +
			"machine's own reply narrowed to a closed list: what " +
			"identifies its history store, what to call it, and which " +
			"launch it is. Its wsUrl is REWRITTEN to name this listener, " +
			"because that is where the page's socket goes and the only " +
			"wsUrl the SPA accepts. The far side's harness bit, page " +
			"marker and passkey availability describe the listener a page " +
			"loaded from and are dropped rather than forwarded. Same three " +
			"checks as the carried socket, and no ticket exchange: the " +
			"page could not have reached this route without the cookie it " +
			"already holds.",
	},
	{
		Pattern:    "/backend/",
		Listener:   "app transport",
		Credential: CredTransferTicket,
		Posture:    PostureProxied,
		Why: "One attached machine's attachment bytes. The far side's " +
			"admission is the single-use ticket already on the query, " +
			"minted by a carried RPC, so this hop attaches no credential " +
			"of its own — the same arrangement /attachments/ has on this " +
			"listener and the same one internal/clientmode makes. What " +
			"this listener contributes is which backend, as a path prefix " +
			"that is stripped before the request crosses. The subtree " +
			"carries the upstream's attachment routes and nothing else: a " +
			"path under it naming anything else is a 404 rather than a " +
			"hop.",
	},
	{
		Pattern:    "/",
		Listener:   "app transport",
		Credential: CredPageSession,
		Posture:    PostureAppOrigin,
		Why: "The SPA bundle, and the only route serving bytes an engine " +
			"executes. Backed by http.FS over the embedded frontend/dist " +
			"(never http.Dir, which would make the developer's filesystem " +
			"traversable), and wrapped so every response carries the " +
			"Content-Security-Policy and nosniff. In a dev boot the same " +
			"pattern proxies the Vite server, which is why the policy has " +
			"a dev variant chosen once at construction.",
	},

	// internal/clientmode — the --connect stub mux.
	{
		Pattern:    "/{$}",
		Listener:   "--connect client stub",
		Credential: CredPageSession,
		Posture:    PostureAppOrigin,
		Why: "The SPA shell, and the exact root only. Registered as {$} " +
			"rather than / so root-level bundle files reach the file " +
			"server below instead of being answered with HTML: under " +
			"nosniff that made /boot-theme.js unrunnable and silently " +
			"disabled the first-paint theme stamp on this origin alone.",
	},
	{
		Pattern:    "/",
		Listener:   "--connect client stub",
		Credential: CredPageSession,
		Posture:    PostureAppOrigin,
		Why: "The rest of the same embedded bundle, from one file server, " +
			"matching what the transport does with the same FS. Unknown " +
			"paths 404 rather than returning the shell — the SPA has no " +
			"client-side router, so an unknown path is a missing bundle " +
			"file and saying so is more useful than hiding it.",
	},
	{
		Pattern:    "/bootstrap.json",
		Listener:   "--connect client stub",
		Credential: CredPageSession,
		Posture:    PostureStructured,
		Why: "Issues this origin's own page cookie. Deliberately not a " +
			"proxy of the upstream's bootstrap: the stub cannot set a " +
			"cookie for another origin, so the page's credential has to be " +
			"minted here. The one upstream body it passes on is a starting " +
			"report, re-encoded from its parsed fields.",
	},
	{
		Pattern:    "/ws",
		Listener:   "--connect client stub",
		Credential: CredPageSession,
		Posture:    PostureProxied,
		Why: "Validates this origin's page credential, then carries the " +
			"socket to the upstream with the upstream's own credential " +
			"attached server-side: the launch token as a bearer header, or " +
			"a single-use ticket minted per upgrade when the stub holds a " +
			"paired device session, which is the whole of what admits an " +
			"off-host peer. Two credentials meet here and neither crosses: " +
			"the page's stops at the stub, the upstream's never reaches the " +
			"page.",
	},
	{
		Pattern:    "/attachments/",
		Listener:   "--connect client stub",
		Credential: CredPageSession,
		Posture:    PostureProxied,
		Why: "Attachment bodies, in both directions, for a page this stub " +
			"serves. One subtree pattern covers every upstream byte route, " +
			"because this hop does not read the URL — the path names the " +
			"attachment and the query carries the ticket, both minted by the " +
			"upstream for the upstream, and rewriting either would only be a " +
			"way to get them wrong. The credential listed is the one checked " +
			"HERE and it stops here: without it a peer that can reach this " +
			"LAN-capable listener would have a relay to the backend's " +
			"transfer routes, which is worth more to a caller than this " +
			"stub's own surface. Unlike /ws this hop attaches NO upstream " +
			"credential, because the routes it reaches accept none — the " +
			"single-use ticket already on the query is the whole admission, " +
			"and it was obtained through a carried RPC that the upstream's " +
			"scope gate authorized. The per-request timeouts are widened to " +
			"the backend's own transfer window so a hop cannot cut a body " +
			"the backend would have finished.",
	},

	// internal/harness/control — the mock-provider and mock-forge control plane.
	{
		Pattern:    "POST /register",
		Listener:   "harness control plane",
		Credential: CredBearerToken,
		Posture:    PostureStructured,
		Why:        "A mock provider announces itself and receives its scenario assignment.",
	},
	{
		Pattern:    "GET /commands",
		Listener:   "harness control plane",
		Credential: CredBearerToken,
		Posture:    PostureStructured,
		Why:        "A mock provider polls for the next instruction in its scenario.",
	},
	{
		Pattern:    "POST /report",
		Listener:   "harness control plane",
		Credential: CredBearerToken,
		Posture:    PostureStructured,
		Why: "A mock provider reports what it was sent on the wire. The " +
			"body carries the exact prompt text and the mock's cwd, which " +
			"is why the token is not decorative even on a loopback bind.",
	},
	{
		Pattern:    "POST /forge",
		Listener:   "harness control plane",
		Credential: CredBearerToken,
		Posture:    PostureStructured,
		Why: "ao-mockforge forwards one gh or glab invocation (argv, cwd, " +
			"stdin) and receives the fake forge's stdout, stderr and exit " +
			"status as JSON. The request body is size-capped and strictly " +
			"decoded; a boot with no fake forge answers 503.",
	},

	// internal/observability/pprofserve — the opt-in profiling mux.
	{
		Pattern:    "/debug/pprof/",
		Listener:   "pprof diagnostics",
		Credential: CredNone,
		Posture:    PostureDiagnostic,
		Why: "The stdlib index, which serves HTML and links every profile " +
			"below. Unwrapped, so it carries none of the response headers " +
			"the app's own routes do — acceptable only because the " +
			"listener is opt-in and loopback-bound.",
	},
	{
		Pattern:    "/debug/pprof/cmdline",
		Listener:   "pprof diagnostics",
		Credential: CredNone,
		Posture:    PostureDiagnostic,
		Why:        "The process's own argv, which includes whatever paths the boot was given.",
	},
	{
		Pattern:    "/debug/pprof/profile",
		Listener:   "pprof diagnostics",
		Credential: CredNone,
		Posture:    PostureDiagnostic,
		Why: "A CPU profile for ?seconds=N. Streams for its full duration, " +
			"which is why the server sets no WriteTimeout.",
	},
	{
		Pattern:    "/debug/pprof/symbol",
		Listener:   "pprof diagnostics",
		Credential: CredNone,
		Posture:    PostureDiagnostic,
		Why:        "Resolves program counters to function names.",
	},
	{
		Pattern:    "/debug/pprof/trace",
		Listener:   "pprof diagnostics",
		Credential: CredNone,
		Posture:    PostureDiagnostic,
		Why:        "An execution trace, streamed for its full duration.",
	},
}

// Origins is every scheme+host+port that serves bytes, recorded by whose
// bytes they are. Listeners absent from this list serve none: a port
// probe binds to learn a number and never attaches a handler.
var Origins = []Origin{
	{
		Name: "nearby computer DNS-SD", Listener: "nearby computer discovery",
		Author: AuthorRuntime, Posture: PostureStructured,
		Why: "DNS records describe the open pairing window's public name, identity and endpoint. Display names remain data in a bounded DNS-SD protocol, never executable documents or trusted enrollment material.",
	},
	{
		Name: "upstream TLS (Windows LAN)", Listener: "Windows LAN forwarding",
		Author: AuthorUpstream, Posture: PostureProxied,
		Why: "Raw TLS streams belong to the fixed WSL backend and retain its certificate, admission and content-origin rules. The native launcher neither terminates TLS nor inserts local credentials or authored documents.",
	},
	{
		Name:     "SPA origin (embedded webview and remote browser)",
		Listener: "app transport",
		Author:   AuthorBuild,
		Posture:  PostureAppOrigin,
		Why: "The application itself. Every EXECUTABLE byte served here is " +
			"the embedded frontend/dist bundle, fixed at build time. " +
			"Content a provider or the user authored reaches the page as " +
			"DATA over the WebSocket and is rendered by bundle code — it " +
			"is never served as a document at this origin, which is the " +
			"property /design/ broke and TestAuthoredBytesNeverExecute now " +
			"holds. Since wave 6b one class of authored content also " +
			"leaves this origin as BYTES rather than as data: attachment " +
			"images, on the two ticketed routes above. That is the row " +
			"below, and it is separate precisely because the two answers " +
			"differ in the only two fields this table records — whose " +
			"bytes they are, and what an engine does with them.",
	},
	{
		Name:     "attachment bytes (app transport)",
		Listener: "app transport",
		Author:   AuthorAgentOrUser,
		Posture:  PostureOpaqueMedia,
		Why: "The same scheme+host+port as the row above, and a row of its " +
			"own because folding it in would leave one of the two facts " +
			"unrecorded: these bytes were authored by the person using the " +
			"app (a pasted screenshot, a dropped photo), not by the build. " +
			"It is the first content on this tree's own origin that " +
			"AuthorAgentOrUser honestly describes, which turns " +
			"TestAuthoredBytesNeverExecute from a tripwire over an empty " +
			"set into a check with something in it. What keeps it from " +
			"being /design/ again is that nothing here is a DOCUMENT: the " +
			"format is decided by reading the payload's signature bytes at " +
			"upload time against a five-entry image allow-list, the " +
			"response Content-Type comes from that verified answer rather " +
			"than from anything a caller said, nosniff is set, and SVG — " +
			"the one image format that can carry script — is deliberately " +
			"not on the list. Adding it there would make this row wrong, " +
			"not make SVG acceptable.",
	},
	{
		Name:     "SPA origin (tailnet node)",
		Listener: "tailnet node",
		Author:   AuthorBuild,
		Posture:  PostureAppOrigin,
		Why: "The same embedded bundle from the same mux, reached at the " +
			"node's own name instead of a LAN address. It is a DISTINCT " +
			"browser origin all the same — a different authority means " +
			"separate storage and a separate page cookie — which is why it " +
			"gets a row rather than being folded into the transport's. " +
			"Nothing about the bytes differs: the handler is the same " +
			"object, so the Content-Security-Policy and the " +
			"authored-content rule above hold here unchanged.",
	},
	{
		Name:     "SPA origin (same-side loopback listener)",
		Listener: "same-side loopback listener",
		Author:   AuthorBuild,
		Posture:  PostureAppOrigin,
		Why: "The same embedded bundle from the same mux at an [::1] " +
			"authority, a distinct browser origin from the main bind's " +
			"for the same reason as the tailnet row. Its clients are " +
			"native, and the page URL it mints names the main bind, so no " +
			"desktop window loads from it; the handler is the same object " +
			"either way, so the Content-Security-Policy and the " +
			"authored-content rule hold here unchanged.",
	},
	{
		Name:     "SPA origin (--connect stub)",
		Listener: "--connect client stub",
		Author:   AuthorBuild,
		Posture:  PostureAppOrigin,
		Why: "The same embedded bundle on a second origin, under the same " +
			"Content-Security-Policy. Same posture by construction: the " +
			"stub serves Config.Assets and nothing else, and its /ws " +
			"proxy carries frames rather than documents.",
	},
	{
		Name:     "dev-server preview origin",
		Listener: "dev-server preview",
		Author:   AuthorAgentOrUser,
		Posture:  PostureProxied,
		Why: "Somebody's application, either an os.Root-confined generated " +
			"HTML directory with hidden paths, directory listings and service " +
			"workers refused, or relayed unchanged: a dev server an " +
			"agent started, or one the owner named by hand. The bytes are " +
			"authored by an agent or the person, and unlike the attachment " +
			"row above they ARE documents and they DO execute — which is " +
			"exactly why this is a different browser origin from the SPA's " +
			"and not a route on it. A different port is a different " +
			"authority, so a script here reaches none of the app's " +
			"storage, none of its cookies and none of its scripts. That " +
			"separation is the whole reason the spec ruled port-distinct " +
			"listeners on one node rather than a second tailnet node: the " +
			"one thing a shared HOST still leaks is cookies, and the app's " +
			"page cookie is honoured only by routes that also check an " +
			"exact-port Origin allow-list (internal/treecheck's " +
			"page_cookie_test.go enumerates every reader and " +
			"pagecookie_contract_test.go proves each refuses a request " +
			"from a preview origin). Dev-server headers remain the upstream's; " +
			"confined file responses use no-store, nosniff and no-referrer " +
			"without adding a script policy that breaks the generated page.",
	},
	{
		Name:     "upstream relay (claudetui gateway)",
		Listener: "claudetui upstream gateway",
		Author:   AuthorUpstream,
		Posture:  PostureProxied,
		Why: "Anthropic's API responses, relayed unchanged to the spawned " +
			"claude process. No engine renders these bytes and this " +
			"process authors none of them; it classifies requests on the " +
			"way through and forwards the response body as it arrives.",
	},
	{
		Name:     "upstream relay (CDP tunnel)",
		Listener: "CDP relay endpoint",
		Author:   AuthorUpstream,
		Posture:  PostureProxied,
		Why: "CDP frames from the pane's WebView2 controllers in the " +
			"Windows launcher, relayed unchanged to the chromedp client " +
			"inside this backend. This process authors none of them and " +
			"no engine renders them: the only reader is a CDP client, and " +
			"the one HTTP document on the path (/json/version) is the " +
			"launcher's, read under a byte cap so a wedged endpoint " +
			"cannot make the backend allocate without bound.",
	},
	{
		Name:     "harness control plane",
		Listener: "harness control plane",
		Author:   AuthorRuntime,
		Posture:  PostureStructured,
		Why:      "JSON this process writes about scenario state and fake forge answers. Read by mock providers and ao-mockforge only.",
	},
	{
		Name:     "harness fake forge API",
		Listener: "harness fake forge API",
		Author:   AuthorAgentOrUser,
		Posture:  PostureStructured,
		Why: "Forge JSON, job logs and attachment bytes a test seeded " +
			"through HarnessForgeSeed, served with nosniff to one reader: " +
			"the backend's own forge transport, which parses them as data " +
			"and never as a document.",
	},
	{
		Name:     "built-in MCP endpoints",
		Listener: "built-in MCP endpoints",
		Author:   AuthorRuntime,
		Posture:  PostureStructured,
		Why: "JSON-RPC results. Tool output can embed page content the " +
			"managed browser fetched, but it crosses as a string inside a " +
			"JSON result — this origin never serves it as a document, and " +
			"nothing loads this origin in a browsing context.",
	},
	{
		Name:     "claudetui hook relay",
		Listener: "claudetui hook relay",
		Author:   AuthorRuntime,
		Posture:  PostureStructured,
		Why:      "JSON acknowledgements and question answers for Claude Code's hook commands.",
	},
	{
		Name:     "pprof diagnostics",
		Listener: "pprof diagnostics",
		Author:   AuthorRuntime,
		Posture:  PostureDiagnostic,
		Why: "The stdlib profiling handlers' own HTML and binary blobs. " +
			"Authored by the standard library rather than by us, but it is " +
			"this process describing itself, so AuthorRuntime is the " +
			"honest label.",
	},
	{
		Name:     "managed Chrome DevTools port",
		Listener: "managed Chrome DevTools port",
		Author:   AuthorRuntime,
		Posture:  PostureStructured,
		Why: "The DevTools protocol: a JSON target list and a WebSocket of " +
			"CDP frames, authored by the Chrome process we launched. " +
			"Recorded here because \"our child opened an origin\" is exactly " +
			"the thing an inventory of our own code would miss.",
	},
	{
		Name:     "hosted push relay",
		Listener: "hosted push relay",
		Author:   AuthorRuntime,
		Posture:  PostureStructured,
		Why: "Small JSON status, installation challenge/confirm, and grant " +
			"minting responses authored by cmd/ao-push-relay on Cloud Run; " +
			"never loaded in a browsing context and never reflects plaintext " +
			"notification content.",
	},
}

// Registries is every policy table that decides what a caller reaches
// through a surface above.
//
// Verified against the tree on 2026-08-31: 360 RPC methods and 72 event
// channels. Those counts are an observation rather than a claim the gate
// holds — a new method or channel is an ordinary edit, and a count here
// would make every one of them edit this file for nothing.
var Registries = []Registry{
	{
		Name:      "RPC methods",
		Listener:  "app transport",
		Routes:    []string{"/ws"},
		Source:    "internal/transport/methods_gen.go",
		Symbol:    "GeneratedMethods",
		RowFields: []string{"Name", "ID", "Scope", "Route"},
		Gates: []string{
			"internal/transport/authorize.go:AuthorizeSessionMethod",
			"internal/transport/dispatcher.go:ResolveForOrigin",
		},
		Why: "Every exported method on the App receiver is a wire RPC by " +
			"construction, so the table is GENERATED from the //ao:scope " +
			"directive each one carries and methodgen fails the run on a " +
			"method that carries none — there is no default and no silent " +
			"row. Two gates read it. AuthorizeSessionMethod compares a " +
			"session's grants against the row's scope on every call, " +
			"re-reading the grants each time so a revocation lands inside " +
			"an open connection; ResolveForOrigin is the narrower one, and " +
			"judges the RECEIVER rather than the method — the harness " +
			"registers RegisterOptions{LocalOnly} and is refused off-host " +
			"with the same method_not_found shape an unregistered method " +
			"returns, so host tooling stays unenumerable. The per-METHOD " +
			"origin partition that used to sit beside them is deleted: " +
			"every off-host connection names a session, and its grants are " +
			"the answer. `host` is the scope no session may hold. The Route " +
			"column is the same table's second classification and no gate " +
			"here reads it: one connection is one backend, so routing is " +
			"the CLIENT's decision, made against the generated mirror at " +
			"frontend/src/lib/transport/methodRoutes.ts. It is listed as a " +
			"required field for the reason the scope is — a row nobody " +
			"routed is a call a multi-backend client answers from whichever " +
			"socket happened to be first.",
	},
	{
		Name:      "event channels",
		Listener:  "app transport",
		Routes:    []string{"/ws"},
		Source:    "internal/transport/event_channels.go",
		Symbol:    "channelPolicies",
		RowFields: []string{"Channel", "Audience", "Retention", "Scope", "Why"},
		Gates: []string{
			"internal/transport/event_visibility.go:eventVisibleToOrigin",
			"internal/transport/event_visibility.go:sessionScopeFilter",
		},
		Why: "Server push is the THIRD DOOR, and it is the one an RPC " +
			"inventory misses: a channel fans out to every subscriber " +
			"regardless of who armed it, so a stream a local pane opened " +
			"reaches a remote client unless a row says otherwise. Each row " +
			"carries three decisions — the audience a frame may reach, " +
			"whether it is retained for replay on reconnect, and the scope " +
			"a session needs to receive it — and both filters run per " +
			"event per subscriber AND per event per connection. The " +
			"spelling half of the table is internal/eventchan, which " +
			"imports nothing so every emitting layer can name a channel; a " +
			"cross-check test fails on either half missing its counterpart, " +
			"which is what makes adding a channel two edits and no more.",
	},
}
