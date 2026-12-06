package transport

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// The device-facing credential routes (docs/specs/remote-access.md §4).
//
// Five POSTs, one shape: a device that holds no page credential presents
// what it does hold, and is answered with a typed reason code when that is
// not enough. They are the only routes on this listener a client reaches
// WITHOUT the launch credential, because they are how a client that has
// never met this backend gets one.
//
// What this package owns is the wire: the carriers, the JSON shapes, the
// method and Origin checks, and the budgets. What a pairing token means,
// whether a refresh secret was already spent, and what a reason code
// stands for belong to internal/identity, which this package must not
// import. The seam is AuthEndpoints below, declared here and satisfied by
// an app-side adapter so transport stays store-free.
//
// The owner-facing half of pairing — minting a link, reading the
// verification number, confirming or cancelling — is deliberately NOT
// here. Those calls are made from an already-authenticated surface that
// runs in this process, so they are Go API on the session core; putting
// them on the wire would add an unauthenticated-by-construction surface
// for a caller that does not exist.

// AuthPairPath redeems a pairing link. The one route whose caller is
// expected to hold nothing at all.
const AuthPairPath = "/auth/pair"

// AuthTokenPath rotates a device's credential pair.
const AuthTokenPath = "/auth/token"

// AuthTokenRecoverPath is separate so a downgraded host cannot ignore the
// proposed successor and accidentally consume a recoverable client's secret.
const AuthTokenRecoverPath = "/auth/token/recover"

// AuthTicketPath mints a single-use WebSocket ticket for the session the
// caller already holds.
const AuthTicketPath = "/auth/ticket"

// AuthPasskeyBeginPath starts a passkey SIGN-IN ceremony, and only that
// one. The other two ceremonies — registering a credential, and proving
// step-up — are made from a surface that already holds a session, so they
// are bound methods on the wire rather than routes here. Putting them on
// an unauthenticated route would add a way to ask for a challenge that no
// caller needs, and registration in particular must never be reachable
// without a session: it is what a later sign-in trusts.
const AuthPasskeyBeginPath = "/auth/passkey/begin"

// AuthPasskeyFinishPath completes a sign-in ceremony and answers with a
// credential pair, exactly as pairing redemption does.
const AuthPasskeyFinishPath = "/auth/passkey/finish"

// SessionCredentialHeader carries a session credential for a client that
// can set headers. The cookie below is for the one that cannot.
const SessionCredentialHeader = "X-AO-Session"

// DeviceKeyHeader carries a paired client's proof of possession.
//
// Named for the KEY rather than for one encoding of it, which is what let
// phase 5 swap the VALUE without moving a single call site. Two shapes
// ride it now, and this package does not distinguish them — which one a
// given device may present is internal/identity's answer, from the device
// row (`proof_kind`, migration v81):
//
//   - a compact JWS signed over this request, for a device that enrolled
//     an ECDSA P-256 key. A signature, so a copy of the string admits
//     nothing: it is bound to one method and path, carries a single-use
//     identifier, and expires in minutes.
//   - the bare enrollment thumbprint, for a device that could not enroll a
//     key. A plain-HTTP LAN page is not a secure context, so it has no
//     `crypto.subtle` at all; spec §15 constraint 6 states that there is
//     deliberately no LAN-HTTP proof path, and this is that class.
//
// A device that enrolled a key is never accepted on the second shape. The
// wire allows both because two kinds of device exist, not because either
// device gets to choose.
const DeviceKeyHeader = "X-AO-Device-Key"

// WSTicketParam carries a WebSocket ticket on the upgrade URL. A ticket,
// never a credential: it is single-use, expires in seconds, and names a
// session rather than authorizing one.
const WSTicketParam = "ticket"

// sessionCookiePrefix names the page's session cookie. Port-qualified for
// the same reason the page cookie is (see pageCookieName): two backends on
// one host would otherwise overwrite each other's value.
const sessionCookiePrefix = ReservedCookiePrefix + "session_"

// maxAuthBody bounds one credential request. These bodies carry a token,
// a thumbprint, and two labels — hundreds of bytes. The cap keeps a wedged
// client from making the backend allocate on its behalf.
const maxAuthBody = 16 << 10

// wsTicketTTL is how long a WebSocket ticket stays spendable. A client
// mints one immediately before it dials, so the window only has to cover a
// round trip and a handshake; anything longer is a token sitting in a
// client's memory for no reason.
const wsTicketTTL = 30 * time.Second

// maxOutstandingWSTickets bounds the ticket book. A reconnect ladder mints
// one per attempt and spends or abandons it within the TTL, so the bound
// is reached only by a client that mints without ever dialling — and
// maxWSTicketsPerSession is what keeps such a client's evictions inside
// its own session rather than un-ticketing every other device.
const (
	maxOutstandingWSTickets = 64
	maxWSTicketsPerSession  = 8
)

// PairingRedemption is what a device presents to spend a pairing link.
// A dumb DTO: this package neither validates nor interprets any field.
type PairingRedemption struct {
	// Token is the pairing token from the link's URL fragment.
	Token string `json:"token"`
	// KeyThumbprint identifies the keypair this device generated BEFORE
	// redeeming. There is no path that enrolls a device which presented
	// none.
	//
	// The BEARER carrier only, and the body is the right place for it
	// precisely because it is not a proof: it is an identifier the device
	// asks to be known by. A device that can sign presents DeviceProof
	// instead, from the header, and this field is then never read — see
	// that field.
	KeyThumbprint string `json:"keyThumbprint"`
	// DeviceProof is the signed proof from DeviceKeyHeader, for a device
	// that generated a real key. Never from the body: a proof a caller may
	// write into the same document it is proving something about is not a
	// proof.
	//
	// When present it decides the enrollment ALONE — the thumbprint the
	// backend records is derived from the key inside it, so KeyThumbprint
	// is not consulted and a request carrying both cannot name a key other
	// than the one it proved.
	DeviceProof string `json:"-"`
	// Method and Path are what a signed proof binds, filled in by this
	// package from the request itself. Never from the body, for the reason
	// above: a proof that names its own target proves nothing about where
	// it was presented.
	Method string `json:"-"`
	Path   string `json:"-"`
	// Label and Platform are what the device calls itself in the owner's
	// device list. Advisory, and replaceable from the host later.
	Label    string `json:"label,omitempty"`
	Platform string `json:"platform,omitempty"`
	// Peer is the request's remote address, filled in by this package for
	// the audit trail. Never read from the body.
	Peer string `json:"-"`
}

// SessionRenewal is what a device presents to rotate its credential pair.
type SessionRenewal struct {
	// RefreshSecret is the secret issued alongside the credential this
	// call replaces.
	RefreshSecret     string `json:"refreshSecret"`
	NextRefreshSecret string `json:"nextRefreshSecret,omitempty"`
	// DeviceProof comes from DeviceKeyHeader, never from the body: a proof
	// a caller may write into the same document it is proving something
	// about is not a proof. A signed JWS or a bare thumbprint, per that
	// constant.
	DeviceProof string `json:"-"`
	// Method and Path are what a signed proof binds, read off the request
	// by this package.
	Method string `json:"-"`
	Path   string `json:"-"`
	// Peer is the request's remote address, for the audit trail.
	Peer string `json:"-"`
}

// TokenGrant is one credential pair as it goes on the wire. Shared by
// redemption and renewal because they issue the same thing; a device that
// just paired and a device that just rotated hold identical state
// afterwards, and two shapes would invite a client to handle them apart.
type TokenGrant struct {
	// SessionID is stable across every renewal of this session. Clients
	// may key state on it.
	SessionID string `json:"sessionId"`
	// Credential is the signed session credential.
	Credential string `json:"credential"`
	// ExpiresAtMs is when Credential stops verifying, in Unix
	// milliseconds. Absolute rather than a duration because a client that
	// receives a duration has to decide when its own clock started
	// counting.
	ExpiresAtMs int64 `json:"expiresAtMs"`
	// RefreshSecret renews the pair once, and once only. Empty for a
	// binding class that does not renew.
	RefreshSecret      string `json:"refreshSecret,omitempty"`
	RefreshExpiresAtMs int64  `json:"refreshExpiresAtMs,omitempty"`
	// AwaitingConfirmation reports that this credential is real and admits
	// nothing yet: the owner has not matched VerificationNumber. The
	// client's move is to show the number and retry.
	AwaitingConfirmation bool `json:"awaitingConfirmation,omitempty"`
	// VerificationNumber is the six digits the redeeming device displays
	// so the owner can compare them with the minting surface. Redemption
	// only.
	VerificationNumber string `json:"verificationNumber,omitempty"`
	// PairingID names the link this grant came from, so a client can poll
	// or cancel it. Redemption only.
	PairingID string `json:"pairingId,omitempty"`
	// Scopes is the grant set the issued session holds, so the device can
	// answer "which surfaces do I have" from the response that enrolled or
	// renewed it, rather than one refusal per control
	// (docs/specs/remote-access.md §5, frontend capability model).
	//
	// Always present, never null — the same rule the hello frame's
	// capability list follows, and for the same reason: a missing field
	// would be indistinguishable from a backend too old to send one, while
	// `[]` says plainly that this session was granted nothing. The producer
	// normalises it (internal/app localGrant).
	//
	// It is disclosure, not authorization. A client that edits its copy
	// changes what its own screens offer and nothing else; every RPC is
	// re-checked against the session row.
	Scopes []string `json:"scopes"`
}

// PasskeyChallenge is a ceremony this backend just started: an opaque
// handle and the options a browser hands to `navigator.credentials`.
//
// Options is raw JSON, never a typed struct. The shape is the WebAuthn
// specification's, the library that produced it owns every field, and a
// mirror here would be a second definition that agrees with the first only
// until the library adds a field. This package carries the bytes.
type PasskeyChallenge struct {
	// CeremonyID names the challenge to finish against. Opaque to the
	// client, single-use on the backend, and NOT a credential: it admits
	// nothing on its own, and answering the challenge it names requires a
	// key this backend already knows.
	CeremonyID string `json:"ceremonyId"`
	// Options is the `publicKey` member for navigator.credentials.get,
	// verbatim from the ceremony.
	Options json.RawMessage `json:"options"`
}

// PasskeyAssertion is what a device presents to finish a sign-in ceremony.
//
// A dumb DTO like the two above: nothing here verifies a signature, and
// the fields it fills in itself are exactly the ones a caller must not be
// able to state about its own request.
type PasskeyAssertion struct {
	// CeremonyID names the challenge this answers.
	CeremonyID string `json:"ceremonyId"`
	// Response is the browser's PublicKeyCredential, JSON-encoded with its
	// binary members base64url — the shape the WebAuthn library parses.
	// Raw JSON for the same reason PasskeyChallenge.Options is.
	Response json.RawMessage `json:"response"`
	// KeyThumbprint identifies the keypair this device generated before
	// signing in, exactly as PairingRedemption's does, and is ignored
	// whenever DeviceProof is present. A passkey proves the PERSON; the
	// device row is what a revocation reaches, so a sign-in still enrolls
	// or re-adopts a device.
	KeyThumbprint string `json:"keyThumbprint"`
	// DeviceProof is the signed proof from DeviceKeyHeader. Never from the
	// body, for the reason PairingRedemption.DeviceProof is not.
	DeviceProof string `json:"-"`
	// Method and Path are what a signed proof binds, filled in here from
	// the request itself.
	Method string `json:"-"`
	Path   string `json:"-"`
	// Label and Platform are what a newly enrolled device calls itself.
	Label    string `json:"label,omitempty"`
	Platform string `json:"platform,omitempty"`
	// Peer is the request's remote address, for the audit trail.
	Peer string `json:"-"`
}

// authRefusal is the body of a refused credential request. One field,
// because the code is the whole message: prose belongs to the client's
// presentation module (frontend/src/lib/transport/authReason.ts), which
// can phrase it for the surface the person is actually looking at.
type authRefusal struct {
	Reason string `json:"reason"`
}

// AuthEndpoints is the narrow app-side identity surface behind the
// device-facing routes. The app satisfies it with an adapter over
// internal/identity; this package never learns what a session row is.
//
// Both methods answer a reason CODE rather than an error: every refusal
// on this surface is a typed, client-actionable outcome, and an error
// would invite a call site to log it and answer something generic. An
// empty code means the call succeeded.
type AuthEndpoints interface {
	// RedeemPairing spends a pairing link and enrolls the device that
	// presented it.
	RedeemPairing(req PairingRedemption) (TokenGrant, string)
	// RenewSession rotates one credential pair.
	RenewSession(req SessionRenewal) (TokenGrant, string)
	// PasskeysAvailableFor reports whether a sign-in ceremony can be started
	// right now for target (normalized origin "scheme://host[:port]" or bare
	// hostname).
	//
	// A method rather than a Config bool because the answer moves while the
	// process runs: it depends on live relying parties (the canonical domain
	// and active tailnet HTTPS host), both of which can change without a
	// restart. Must read only live in-memory state because /healthz calls it.
	PasskeysAvailableFor(target string) bool
	// BeginPasskeySignIn starts a discoverable-credential ceremony for target
	// (normalized origin or bare hostname). No caller identity is named, and
	// none could be: which credential answers is the authenticator's business,
	// and a backend that asked "which account" would be answering an
	// enumeration question for free.
	BeginPasskeySignIn(target string) (PasskeyChallenge, string)
	// FinishPasskeySignIn verifies an assertion and issues a credential
	// pair — the same TokenGrant redemption and rotation produce, because
	// what a device holds afterwards is identical.
	FinishPasskeySignIn(req PasskeyAssertion) (TokenGrant, string)
}

// handleAuthPair answers AuthPairPath.
//
// No credential is consulted, by design: the pairing token in the body IS
// the credential, and a device redeeming one has nothing else. What still
// applies is everything that is not a secret — the method, the Origin
// allow-list, the Host guard the mux wraps this in, and the per-peer
// budget.
func (s *Server) handleAuthPair(w http.ResponseWriter, r *http.Request) {
	endpoints := s.cfg.AuthEndpoints
	if endpoints == nil || !s.acceptAuthPost(w, r) {
		return
	}
	var req PairingRedemption
	if !decodeAuthBody(w, r, &req) {
		return
	}
	req.DeviceProof = r.Header.Get(DeviceKeyHeader)
	req.Method, req.Path = r.Method, r.URL.Path
	req.Peer = r.RemoteAddr
	grant, reason := endpoints.RedeemPairing(req)
	writeAuthResult(w, s.csp, grant, reason)
}

// handleAuthToken answers AuthTokenPath.
//
// The device key comes from the header and the secret from the body. Both
// are required on every listener including loopback: a credential that
// could renew itself from possession of the secret alone would make
// rotation bookkeeping rather than a control.
func (s *Server) handleAuthToken(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == AuthTokenRecoverPath && !s.supportsRefreshRecovery() {
		http.NotFound(w, r)
		return
	}
	endpoints := s.cfg.AuthEndpoints
	if endpoints == nil || !s.acceptAuthPost(w, r) {
		return
	}
	var req SessionRenewal
	if !decodeAuthBody(w, r, &req) {
		return
	}
	if r.URL.Path == AuthTokenRecoverPath && req.NextRefreshSecret == "" {
		http.Error(w, "renewal successor required", http.StatusBadRequest)
		return
	}
	req.DeviceProof = r.Header.Get(DeviceKeyHeader)
	req.Method, req.Path = r.Method, r.URL.Path
	req.Peer = r.RemoteAddr
	grant, reason := endpoints.RenewSession(req)
	writeAuthResult(w, s.csp, grant, reason)
}

// handlePasskeyBegin answers AuthPasskeyBeginPath with a fresh challenge.
//
// No credential is consulted, for the reason /auth/pair consults none: the
// caller is a browser that has never met this backend and holds nothing.
// The challenge it receives authorizes nothing — spending it means
// producing a signature from a key this backend already registered — so
// what stands in front of the route is everything that is not a secret:
// the method, the Origin allow-list, the Host guard, and the shared budget.
//
// The request carries no body at all. There is nothing a caller could
// usefully say here, and a body would be a place to say which account —
// which is the question a discoverable ceremony exists not to ask.
func (s *Server) handlePasskeyBegin(w http.ResponseWriter, r *http.Request) {
	endpoints := s.cfg.AuthEndpoints
	if endpoints == nil || !s.acceptAuthPost(w, r) {
		return
	}
	challenge, reason := endpoints.BeginPasskeySignIn(s.requestPasskeyOrigin(r, true))
	writePasskeyChallenge(w, s.csp, challenge, reason)
}

// handlePasskeyFinish answers AuthPasskeyFinishPath with a credential pair.
//
// Same shape as redemption, and deliberately: a verified assertion and a
// spent pairing link both mean "the owner said yes", so both end in one
// TokenGrant and a client handles neither specially.
func (s *Server) handlePasskeyFinish(w http.ResponseWriter, r *http.Request) {
	endpoints := s.cfg.AuthEndpoints
	if endpoints == nil || !s.acceptAuthPost(w, r) {
		return
	}
	var req PasskeyAssertion
	if !decodeAuthBody(w, r, &req) {
		return
	}
	req.DeviceProof = r.Header.Get(DeviceKeyHeader)
	req.Method, req.Path = r.Method, r.URL.Path
	req.Peer = r.RemoteAddr
	grant, reason := endpoints.FinishPasskeySignIn(req)
	writeAuthResult(w, s.csp, grant, reason)
}

// writePasskeyChallenge writes a started ceremony or the typed refusal
// that replaced it, in the shape writeAuthResult uses for a grant: 401
// with `{"reason": code}`, so a client reads one refusal envelope on
// every route of this family.
func writePasskeyChallenge(w http.ResponseWriter, csp ContentSecurityPolicy, challenge PasskeyChallenge, reason string) {
	if reason != "" {
		writeAuthRefusal(w, csp, reason)
		return
	}
	writeAuthJSON(w, csp, challenge)
}

// writeAuthRefusal is the ONE status rule for a typed refusal on this
// family of routes: `{"reason": code}` under 401, except
// `temporarily_unavailable`, which is 503. A backend that could not read
// its own store is not a verdict about the caller, and both clients
// classify on the status before the code — the Go client ends a pairing on
// nothing but an authentication verdict, and its confirmation wait ends on
// ANY typed refusal — so a transient failure under 401 was read as one.
func writeAuthRefusal(w http.ResponseWriter, csp ContentSecurityPolicy, reason string) {
	h := w.Header()
	WriteSecurityHeaders(h, csp)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "application/json")
	status := http.StatusUnauthorized
	if reason == "temporarily_unavailable" {
		status = http.StatusServiceUnavailable
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(authRefusal{Reason: reason})
}

func writeAuthJSON(w http.ResponseWriter, csp ContentSecurityPolicy, body any) {
	h := w.Header()
	WriteSecurityHeaders(h, csp)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// ticketGrant is the body of a minted WebSocket ticket.
type ticketGrant struct {
	// Ticket is spent by the next upgrade that presents it.
	Ticket string `json:"ticket"`
	// ExpiresAtMs is when it stops being spendable.
	ExpiresAtMs int64 `json:"expiresAtMs"`
}

// handleAuthTicket answers AuthTicketPath with a ticket bound to the
// session the caller already holds.
//
// Authenticated by the session credential itself, through the same
// SessionForRequest hook the upgrade uses — so whatever proof that hook
// demands of a request (today: the device key, for a session whose device
// enrolled one) is demanded here too, and this route can never be a way
// around it.
//
// A caller that names no session gets the unfingerprintable 404 rather
// than a refusal: there is nothing to bind a ticket to, and saying so
// would distinguish "this backend has sessions" from "this path does not
// exist".
func (s *Server) handleAuthTicket(w http.ResponseWriter, r *http.Request) {
	if !s.acceptAuthPost(w, r) {
		return
	}
	authority := s.cfg.Sessions
	if authority == nil {
		http.NotFound(w, r)
		return
	}
	res := s.resolveSession(r)
	if res.Outcome == SessionAuthUnavailable {
		http.Error(w, "session verification unavailable", http.StatusServiceUnavailable)
		return
	}
	if res.Outcome != SessionAuthAdmitted || res.SessionID == "" {
		http.NotFound(w, r)
		return
	}
	sessionID := res.SessionID
	ticket, err := s.wsTickets.mint(sessionID)
	if err != nil {
		http.Error(w, "ticket unavailable", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	WriteSecurityHeaders(h, s.csp)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ticketGrant{
		Ticket:      ticket,
		ExpiresAtMs: time.Now().Add(wsTicketTTL).UnixMilli(),
	})
}

// acceptAuthPost applies the checks every credential route shares,
// writing the refusal itself and reporting whether the handler should
// continue.
//
// Origin before anything else, for the reason it runs first on the
// bootstrap exchange: these routes hand out credentials, and a request
// another origin initiated must never be answered with one.
func (s *Server) acceptAuthPost(w http.ResponseWriter, r *http.Request) bool {
	s.writeRefreshRecoveryCapability(w.Header())
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !OriginAllowed(r, s.currentOriginPatterns()) {
		http.NotFound(w, r)
		return false
	}
	return true
}

// decodeAuthBody reads exactly one JSON document of at most maxAuthBody
// bytes. Reject trailing documents so authorization cannot rely on a body
// that another component could interpret differently.
func decodeAuthBody(w http.ResponseWriter, r *http.Request, into any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody))
	if err := decoder.Decode(into); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

// writeAuthResult writes a grant or the typed refusal that replaced it.
//
// 401 for every refusal, whatever refused it. The reason code is in the
// body where the client's presentation module reads it, and mapping codes
// onto distinct statuses would put the same fact in two places and let
// them disagree.
func writeAuthResult(w http.ResponseWriter, csp ContentSecurityPolicy, grant TokenGrant, reason string) {
	if reason != "" {
		writeAuthRefusal(w, csp, reason)
		return
	}
	writeAuthJSON(w, csp, grant)
}

// hasExplicitSessionHeader reports whether the request explicitly included
// X-AO-Session (even with an empty value). A present explicit session header
// is authoritative and must never silently fall back to ambient cookies.
func hasExplicitSessionHeader(r *http.Request) bool {
	_, ok := r.Header[http.CanonicalHeaderKey(SessionCredentialHeader)]
	return ok
}

// SessionCredentials returns the candidate session credentials a request
// carries.
//
// When the deliberate forwarded header (SessionCredentialHeader) is present
// (even empty), it is authoritative and returned as the sole candidate so a
// revoked, invalid, or empty header can never silently fall back to an ambient
// browser cookie. Otherwise, every non-empty cookie matching the
// port-qualified session cookie name is returned (matching
// Credential.Authenticate), so another page on this host planting a
// same-named cookie on a narrower path cannot shadow our live session cookie.
//
// This package decides where the strings are; internal/identity decides
// what they mean. Nothing here parses or validates them.
func SessionCredentials(r *http.Request) []string {
	if hasExplicitSessionHeader(r) {
		return []string{r.Header.Get(SessionCredentialHeader)}
	}
	name := sessionCookieName(r.Host)
	var candidates []string
	for _, cookie := range r.Cookies() {
		if cookie.Name == name && cookie.Value != "" {
			candidates = append(candidates, cookie.Value)
		}
	}
	return candidates
}

// WriteSessionCookie plants a session credential as the page's HttpOnly
// session cookie. Same attributes as the page cookie and for the same
// reasons (see pageCookie) — page script must never be able to read a
// credential, and the cookie must not ride a request another site
// initiated.
func WriteSessionCookie(w http.ResponseWriter, r *http.Request, credential string) {
	if credential == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName(r.Host),
		Value:    credential,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
}

// sessionCookieName derives the session cookie's name from the authority
// the client dialled, exactly as pageCookieName does.
func sessionCookieName(host string) string {
	return cookieNameForHost(sessionCookiePrefix, host)
}

// RefreshRecoveryHeader is additive negotiation for a retryable renewal. A
// current client probes health before its first renewal of an older pairing;
// older hosts omit this header and retain the legacy exchange.
const RefreshRecoveryHeader = "X-AO-Refresh-Recovery"

func (s *Server) writeRefreshRecoveryCapability(h http.Header) {
	if s.supportsRefreshRecovery() {
		h.Set(RefreshRecoveryHeader, "1")
	}
}

func (s *Server) supportsRefreshRecovery() bool {
	capable, ok := s.cfg.AuthEndpoints.(interface{ SupportsRefreshRecovery() bool })
	return ok && capable.SupportsRefreshRecovery()
}
