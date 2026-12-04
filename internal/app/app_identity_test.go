package app

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/transport"
)

// identityApp is a store-backed App with the session core booted, which is
// what Start does. Built on newTestAppWithStore so it inherits the same
// spawn and HOME isolation every other fixture in this package gets.
func identityApp(t *testing.T) *App {
	t.Helper()
	app := newTestAppWithStore(t)
	if err := app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	if app.identityState() == nil {
		t.Fatal("initIdentity did not boot the session core")
	}
	return app
}

// loopbackPeerAddr and offHostPeerAddr are the two peers every case here
// resolves against. The off-host one is TEST-NET-1 (RFC 5737), which is
// documentation-only and can never be a real peer of anything — the same
// address internal/transport's admission fixture uses.
const (
	loopbackPeerAddr = "127.0.0.1:53001"
	offHostPeerAddr  = "192.0.2.7:52001"
)

// requestWith builds a request from a peer on THIS machine, carrying the
// given session credential in the header carrier plus an optional device
// key.
//
// The peer address is set rather than left empty because SessionForRequest
// now judges it: loopback.PeerAddress fails closed, so a request with no
// RemoteAddr reads as off-host, which is not what a host-local caller is.
func requestWith(t *testing.T, credential, deviceKey string) *http.Request {
	t.Helper()
	return requestFrom(t, loopbackPeerAddr, credential, deviceKey)
}

// requestFrom is requestWith with the peer named, for the cases that are
// about locality.
func requestFrom(t *testing.T, peer, credential, deviceKey string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:4321/ws", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.RemoteAddr = peer
	if credential != "" {
		req.Header.Set(transport.SessionCredentialHeader, credential)
	}
	if deviceKey != "" {
		req.Header.Set(transport.DeviceKeyHeader, deviceKey)
	}
	return req
}

// pairedDeviceGrant mints, redeems and confirms one device-bound session,
// answering the grant its device holds. The device key is the thumbprint
// the caller passes, because every later presentation has to repeat it.
func pairedDeviceGrant(t *testing.T, app *App, thumbprint string) transport.TokenGrant {
	t.Helper()
	state := app.identityState()
	link, err := state.sessions.MintPairingLink(identity.PairingRequest{
		UserID:       state.owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       []identity.Scope{identity.ScopeThreadsRead},
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	grant, reason := AuthEndpoints(app).RedeemPairing(transport.PairingRedemption{
		Token: link.Token, DeviceProof: thumbprint,
	})
	if reason != "" {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	if _, err := state.sessions.ConfirmPairing(grant.PairingID); err != nil {
		t.Fatalf("ConfirmPairing: %v", err)
	}
	return grant
}

// TestALoopbackOnlySessionNamesNothingOffHost is the binding class enforced
// at PRESENTATION (docs/specs/remote-access.md §2, §4 "Local clients").
//
// The local page channel's credential is minted `loopback-only`, and until
// this rule existed nothing compared that class against the peer holding
// it — so a page that loaded over the LAN share URL could name the
// backend's own session on the upgrade. The credential stays perfectly
// valid; what it stops doing is reaching a listener its class does not
// cover.
func TestALoopbackOnlySessionNamesNothingOffHost(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	credential := PageSessionCredential(app)
	if credential == "" {
		t.Fatal("the local page channel produced no credential")
	}

	got := SessionForRequest(app, requestFrom(t, loopbackPeerAddr, credential, ""))
	if got.Outcome != transport.SessionAuthAdmitted || got.SessionID == "" {
		t.Fatalf("the local credential resolved to %+v from this machine", got)
	}

	// Off-host the same credential names nothing. The request is not
	// refused outright: it carries no session as far as this backend is
	// concerned, and the sessionless rules decide from there — which for
	// the /ws upgrade is the unfingerprintable 404.
	offHost := SessionForRequest(app, requestFrom(t, offHostPeerAddr, credential, ""))
	if offHost.Outcome != transport.SessionAuthAnonymous || offHost.SessionID != "" {
		t.Fatalf("a loopback-only session resolved to %+v for an off-host peer, want anonymous", offHost)
	}

	// A peer address this backend cannot read is treated as off-host, the
	// same fail-closed direction loopback.PeerAddress takes everywhere else.
	if unreadable := SessionForRequest(app, requestFrom(t, "", credential, "")); unreadable.Outcome != transport.SessionAuthAnonymous || unreadable.SessionID != "" {
		t.Fatalf("a session resolved to %+v for a peer with no readable address", unreadable)
	}
}

// TestAPairedDeviceSessionIsAdmittedOffHost is the other half: pairing is
// what buys a credential that reaches a listener other machines can dial,
// so the binding-class rule must narrow the local channel and nothing else.
func TestAPairedDeviceSessionIsAdmittedOffHost(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	grant := pairedDeviceGrant(t, app, "thumb-phone")

	for _, peer := range []string{loopbackPeerAddr, offHostPeerAddr} {
		got := SessionForRequest(app, requestFrom(t, peer, grant.Credential, "thumb-phone"))
		if got.Outcome != transport.SessionAuthAdmitted || got.SessionID != grant.SessionID {
			t.Fatalf("the paired device resolved to %+v from %s", got, peer)
		}
	}
}

// TestARequestCarryingNoSessionStillProceeds is the compatibility case and
// the one that must never regress: every launch-credential client (the
// harness CLI, the e2e rig, a `--connect` stub) presents no session
// credential at all, and naming none is the correct answer for it.
func TestARequestCarryingNoSessionStillProceeds(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	got := SessionForRequest(app, requestWith(t, "", ""))
	if got.Outcome != transport.SessionAuthAnonymous || got.SessionID != "" {
		t.Fatalf("a launch-credential request resolved to %+v, want anonymous", got)
	}
}

func TestTheLocalPageChannelNamesItsSession(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	credential := PageSessionCredential(app)
	if credential == "" {
		t.Fatal("the local page channel produced no credential")
	}
	got := SessionForRequest(app, requestWith(t, credential, ""))
	if got.Outcome != transport.SessionAuthAdmitted || got.SessionID == "" {
		t.Fatalf("the local credential resolved to %+v", got)
	}
	if !SessionLive(app, got.SessionID) {
		t.Fatal("the local session is not live")
	}
	// Stable across calls: the page refetches its manifest on every
	// reconnect, and a credential that moved each time would leave the
	// device list accumulating a session per reconnect.
	if again := PageSessionCredential(app); again != credential {
		t.Fatal("a second bootstrap fetch re-issued the local credential")
	}
}

func TestARevokedSessionIsRefusedBeforeTheUpgrade(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	credential := PageSessionCredential(app)
	got := SessionForRequest(app, requestWith(t, credential, ""))
	if got.Outcome != transport.SessionAuthAdmitted {
		t.Fatalf("the local credential was refused while live: %+v", got)
	}
	if _, err := app.identityState().sessions.RevokeSession(got.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if after := SessionForRequest(app, requestWith(t, credential, "")); after.Outcome != transport.SessionAuthRefused {
		t.Fatalf("a revoked credential resolved to %+v, want refused", after)
	}
	if SessionLive(app, got.SessionID) {
		t.Fatal("a revoked session still reports live")
	}
}

// TestADeviceBoundSessionPresentsItsKeyOnEveryRequest — the device-key
// requirement lives in the request hook rather than on each route, so a
// route added later cannot be a way around it.
func TestADeviceBoundSessionPresentsItsKeyOnEveryRequest(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	sessions := app.identityState().sessions
	owner := app.identityState().owner

	link, err := sessions.MintPairingLink(identity.PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       []identity.Scope{identity.ScopeThreadsRead},
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	grant, reason := AuthEndpoints(app).RedeemPairing(transport.PairingRedemption{
		Token: link.Token, DeviceProof: "thumb-phone", Label: "A Phone", Platform: "ios",
	})
	if reason != "" {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	if !grant.AwaitingConfirmation || grant.VerificationNumber == "" {
		t.Fatalf("a redemption answered no confirmation state: %+v", grant)
	}
	if _, err := sessions.ConfirmPairing(grant.PairingID); err != nil {
		t.Fatalf("ConfirmPairing: %v", err)
	}

	if got := SessionForRequest(app, requestWith(t, grant.Credential, "")); got.Outcome != transport.SessionAuthRefused {
		t.Fatalf("a device-bound session with no key resolved to %+v, want refused", got)
	}
	if got := SessionForRequest(app, requestWith(t, grant.Credential, "thumb-someone-else")); got.Outcome != transport.SessionAuthRefused {
		t.Fatalf("a device-bound session with the wrong key resolved to %+v, want refused", got)
	}
	got := SessionForRequest(app, requestWith(t, grant.Credential, "thumb-phone"))
	if got.Outcome != transport.SessionAuthAdmitted || got.SessionID != grant.SessionID {
		t.Fatalf("the paired device resolved to %+v", got)
	}
}

// TestRenewalRotatesThroughTheTransportAdapter walks the wire shape end to
// end: the DTOs the route hands over, and the codes it hands back.
func TestRenewalRotatesThroughTheTransportAdapter(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	sessions := app.identityState().sessions
	owner := app.identityState().owner

	link, err := sessions.MintPairingLink(identity.PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       []identity.Scope{identity.ScopeThreadsRead},
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	first, reason := AuthEndpoints(app).RedeemPairing(transport.PairingRedemption{
		Token: link.Token, DeviceProof: "thumb-phone",
	})
	if reason != "" {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	if _, err := sessions.ConfirmPairing(first.PairingID); err != nil {
		t.Fatalf("ConfirmPairing: %v", err)
	}

	second, reason := AuthEndpoints(app).RenewSession(transport.SessionRenewal{
		RefreshSecret: first.RefreshSecret, DeviceProof: "thumb-phone",
	})
	if reason != "" {
		t.Fatalf("RenewSession: %s", reason)
	}
	if second.SessionID != first.SessionID {
		t.Fatalf("renewal moved the session id %q -> %q", first.SessionID, second.SessionID)
	}
	if second.RefreshSecret == first.RefreshSecret {
		t.Fatal("renewal re-issued the same refresh secret")
	}
	// The spent predecessor: reuse revokes the family, and the code has to
	// survive the adapter unchanged.
	if _, reason := AuthEndpoints(app).RenewSession(transport.SessionRenewal{
		RefreshSecret: first.RefreshSecret, DeviceProof: "thumb-phone",
	}); reason != identity.ReasonRevokedSession.Code() {
		t.Fatalf("reuse answered %q, want %q", reason, identity.ReasonRevokedSession.Code())
	}
}

// TestAnAppWithNoIdentityCoreRefusesACredentialItCannotJudge — a fixture
// that never called Start, or a boot whose core failed. Proceeding would
// name a session this process cannot revoke.
func TestAnAppWithNoIdentityCoreRefusesACredentialItCannotJudge(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	if got := SessionForRequest(app, requestWith(t, "ao1.something", "")); got.Outcome != transport.SessionAuthUnavailable {
		t.Fatalf("a credential with no identity core resolved to %+v, want unavailable", got)
	}
	if got := SessionForRequest(app, requestWith(t, "", "")); got.Outcome != transport.SessionAuthAnonymous || got.SessionID != "" {
		t.Fatalf("a launch-credential request resolved to %+v, want anonymous", got)
	}
	if PageSessionCredential(app) != "" {
		t.Fatal("an App with no identity core produced a page credential")
	}
	if SessionLive(app, "sess-1") {
		t.Fatal("an App with no identity core reported a session live")
	}
	if _, reason := AuthEndpoints(app).RedeemPairing(transport.PairingRedemption{Token: "x"}); reason == "" {
		t.Fatal("a redemption succeeded with no session core")
	}
}

// TestInitIdentityRefusesAnEmptyBackendID — every MAC covers the backend
// id, so an empty one would make credentials from any machine's restored
// database verify here.
func TestInitIdentityRefusesAnEmptyBackendID(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	if err := app.initIdentity(""); err == nil {
		t.Fatal("missing backend identity did not fail startup")
	}
	if app.identityState() != nil {
		t.Fatal("the session core booted with no backend id")
	}
}

// TestTheSessionCookieCarriesTheLocalCredential pins the delivery half:
// the local page acquires its session over the same exchange that hands it
// the page credential.
func TestTheSessionCookieCarriesTheLocalCredential(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	credential := PageSessionCredential(app)

	recorder := httptest.NewRecorder()
	request := requestWith(t, "", "")
	transport.WriteSessionCookie(recorder, request, credential)
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Value != credential {
			continue
		}
		// Reading it back through the transport's own reader is what pins
		// the two halves together.
		replay := requestWith(t, "", "")
		replay.AddCookie(cookie)
		got := transport.SessionCredentials(replay)
		if len(got) != 1 || got[0] != credential {
			t.Fatalf("the planted cookie read back as %q", got)
		}
		// Shadowing the session cookie with a same-named garbage cookie ahead
		// of the real one must still resolve the live session.
		shadowed := requestWith(t, "", "")
		shadowed.Header.Set("Cookie", cookie.Name+"=garbage; "+cookie.Name+"="+credential)
		if got := SessionForRequest(app, shadowed); got.Outcome != transport.SessionAuthAdmitted || got.SessionID == "" {
			t.Fatalf("SessionForRequest with shadowed session cookie = %+v, want live session", got)
		}

		// A refused X-AO-Session header is authoritative and must NEVER fall
		// back to a valid ambient cookie on the same request.
		badHeader := requestWith(t, "revoked-or-invalid-header", "")
		badHeader.AddCookie(cookie)
		if got := SessionForRequest(app, badHeader); got.Outcome != transport.SessionAuthRefused || got.SessionID != "" {
			t.Fatalf("SessionForRequest with bad X-AO-Session + valid cookie = %+v, want refused", got)
		}

		// Cookie-only request where the first cookie is a live session whose
		// device proof does not match, and the second cookie is admissible:
		// must authenticate as the second cookie.
		deviceGrant := pairedDeviceGrant(t, app, "device-thumbprint-A")
		wrongProofFirst := requestWith(t, "", "")
		wrongProofFirst.Header.Set("Cookie", cookie.Name+"="+deviceGrant.Credential+"; "+cookie.Name+"="+credential)
		if got := SessionForRequest(app, wrongProofFirst); got.Outcome != transport.SessionAuthAdmitted || got.SessionID == "" || got.SessionID == deviceGrant.SessionID {
			t.Fatalf("SessionForRequest(wrong-proof cookie first, valid loopback cookie second) = %+v, want loopback session", got)
		}

		// Cookie-only off-host request where the first cookie is a live
		// loopback-only session (incompatible peer binding) and the second
		// cookie is an off-host-admissible device-bound session with matching
		// device proof: must authenticate as the second cookie.
		offHostCookie := requestFrom(t, offHostPeerAddr, "", "device-thumbprint-A")
		offHostCookie.Header.Set("Cookie", cookie.Name+"="+credential+"; "+cookie.Name+"="+deviceGrant.Credential)
		if got := SessionForRequest(app, offHostCookie); got.Outcome != transport.SessionAuthAdmitted || got.SessionID != deviceGrant.SessionID {
			t.Fatalf("SessionForRequest(loopback cookie first, admissible device cookie second) = %+v, want %q", got, deviceGrant.SessionID)
		}
		return
	}
	t.Fatal("no cookie carried the local credential")
}

// TestAGrantPublishesTheSessionsScopes — the redemption and the renewal
// both hand a device its grant set, because the issuance is the only moment
// it can learn what it holds without a round trip nothing else needs.
//
// Both halves matter. Redemption is where a screen first decides what to
// offer; renewal is where a long-lived device re-reads the answer, and a
// rotation that dropped the field would leave a page that had reloaded
// unable to tell "granted nothing" from "backend does not say".
func TestAGrantPublishesTheSessionsScopes(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	sessions := app.identityState().sessions
	owner := app.identityState().owner

	link, err := sessions.MintPairingLink(identity.PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       []identity.Scope{identity.ScopeThreadsRead, identity.ScopeFilesRead},
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	redeemed, reason := AuthEndpoints(app).RedeemPairing(transport.PairingRedemption{
		Token: link.Token, DeviceProof: "thumb-phone",
	})
	if reason != "" {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	want := []string{"threads:read", "files:read"}
	if !slices.Equal(redeemed.Scopes, want) {
		t.Fatalf("redemption published %v, want %v", redeemed.Scopes, want)
	}
	if _, err := sessions.ConfirmPairing(redeemed.PairingID); err != nil {
		t.Fatalf("ConfirmPairing: %v", err)
	}

	renewed, reason := AuthEndpoints(app).RenewSession(transport.SessionRenewal{
		RefreshSecret: redeemed.RefreshSecret, DeviceProof: "thumb-phone",
	})
	if reason != "" {
		t.Fatalf("RenewSession: %s", reason)
	}
	if !slices.Equal(renewed.Scopes, want) {
		t.Fatalf("renewal published %v, want %v", renewed.Scopes, want)
	}

	// The grant the wire carries is a COPY. A caller that sorts or trims
	// its slice must not be editing the session row the gate reads.
	renewed.Scopes[0] = "access:admin"
	live, refusal := SessionScopes(app, renewed.SessionID)
	if refusal != "" {
		t.Fatalf("SessionScopes: %s", refusal)
	}
	if !slices.Equal(live, want) {
		t.Fatalf("editing the published grant reached the session row: %v", live)
	}
}

// TestTheLocalPageChannelPublishesEveryGrantableScope — the owner's own
// screen holds everything a session can hold, and it says so explicitly.
// The frontend expresses that as an all-scopes answer rather than as an
// absent check (docs/specs/remote-access.md §5), which only works if the
// row it is derived from really carries the full set.
func TestTheLocalPageChannelPublishesEveryGrantableScope(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	state := app.identityState()
	session, _, err := state.sessions.EnsureLocalChannelSession(state.owner.ID)
	if err != nil {
		t.Fatalf("EnsureLocalChannelSession: %v", err)
	}
	granted, refusal := SessionScopes(app, session.ID)
	if refusal != "" {
		t.Fatalf("SessionScopes: %s", refusal)
	}
	for _, scope := range identity.Scopes {
		if !slices.Contains(granted, string(scope)) {
			t.Fatalf("the local page channel is missing %s; the owner's own screen must hold every grantable scope", scope)
		}
	}
	if slices.Contains(granted, "host") {
		t.Fatal("a session row claimed `host`, which is a method property and never a grant")
	}
}

func TestLocalBootCredentialCannotMintTicketsAfterRestart(t *testing.T) {
	t.Parallel()
	backend := newPairedBackend(t)
	first := PageSessionCredential(backend.app)
	requestTicket := func(credential string) int {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, "http://"+backend.srv.Addr()+transport.AuthTicketPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(transport.SessionCredentialHeader, credential)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		return response.StatusCode
	}
	if got := requestTicket(first); got != http.StatusOK {
		t.Fatalf("current boot ticket status=%d", got)
	}
	if err := backend.app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	if got := requestTicket(first); got != http.StatusNotFound {
		t.Fatalf("old boot minted ticket: %d", got)
	}
	if got := requestTicket(PageSessionCredential(backend.app)); got != http.StatusOK {
		t.Fatalf("new boot ticket status=%d", got)
	}
}

// SessionLive reports whether a session id still admits work.
func SessionLive(a *App, sessionID string) bool {
	state := a.identityState()
	if state == nil {
		return false
	}
	_, reason := state.sessions.Live(sessionID)
	return !reason.Refused()
}

func TestSessionForRequestAuditsSingleRefusalOnlyOnFinalAuthRefusal(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	credential := PageSessionCredential(app)

	countRefusals := func() int {
		t.Helper()
		rows, err := app.store.ListRecentAuthAudit(100)
		if err != nil {
			t.Fatalf("ListRecentAuthAudit: %v", err)
		}
		n := 0
		for _, row := range rows {
			if row.Event == string(identity.AuditVerificationRefused) {
				n++
			}
		}
		return n
	}

	// 1. Anonymous request produces no audit row.
	if got := SessionForRequest(app, requestWith(t, "", "")); got.Outcome != transport.SessionAuthAnonymous {
		t.Fatalf("anonymous = %+v, want anonymous", got)
	}
	if got := countRefusals(); got != 0 {
		t.Fatalf("refusal audit count after anonymous = %d, want 0", got)
	}

	// 2. Off-host loopback-only cookie resolves anonymous with no refusal audit.
	if got := SessionForRequest(app, requestFrom(t, offHostPeerAddr, credential, "")); got.Outcome != transport.SessionAuthAnonymous {
		t.Fatalf("off-host loopback = %+v, want anonymous", got)
	}
	if got := countRefusals(); got != 0 {
		t.Fatalf("refusal audit count after off-host loopback = %d, want 0", got)
	}

	// 2b. A genuine pending-confirmation credential is refused on the wire
	//     but must NOT record a security refusal audit row.
	state := app.identityState()
	pendingLink, err := state.sessions.MintPairingLink(identity.PairingRequest{
		UserID:       state.owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       []identity.Scope{identity.ScopeThreadsRead},
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	pendingGrant, pendingReason := AuthEndpoints(app).RedeemPairing(transport.PairingRedemption{
		Token: pendingLink.Token, DeviceProof: "thumb-pending-audit",
	})
	if pendingReason != "" {
		t.Fatalf("RedeemPairing: %s", pendingReason)
	}
	if got := SessionForRequest(app, requestWith(t, pendingGrant.Credential, "thumb-pending-audit")); got.Outcome != transport.SessionAuthRefused {
		t.Fatalf("pending confirmation = %+v, want refused", got)
	}
	if got := countRefusals(); got != 0 {
		t.Fatalf("refusal audit count after pending_confirmation poll = %d, want 0", got)
	}

	// 3. Shadowed cookie fallback (invalid first cookie, valid second cookie)
	//    succeeds without recording a refusal audit.
	rec := httptest.NewRecorder()
	transport.WriteSessionCookie(rec, requestWith(t, "", ""), credential)
	cookieName := rec.Result().Cookies()[0].Name
	shadowed := requestWith(t, "", "")
	shadowed.Header.Set("Cookie", cookieName+"=garbage; "+cookieName+"="+credential)
	if got := SessionForRequest(app, shadowed); got.Outcome != transport.SessionAuthAdmitted {
		t.Fatalf("shadowed cookie = %+v, want admitted", got)
	}
	if got := countRefusals(); got != 0 {
		t.Fatalf("refusal audit count after cookie fallback = %d, want 0", got)
	}

	// 4. Final header refusal records exactly ONE audit row and never logs the raw credential.
	const secretCred = "ao1.do-not-log-this-raw-secret-value"
	if got := SessionForRequest(app, requestWith(t, secretCred, "")); got.Outcome != transport.SessionAuthRefused {
		t.Fatalf("invalid header = %+v, want refused", got)
	}
	if got := countRefusals(); got != 1 {
		t.Fatalf("refusal audit count after header refusal = %d, want 1", got)
	}
	rows, err := app.store.ListRecentAuthAudit(10)
	if err != nil {
		t.Fatalf("ListRecentAuthAudit: %v", err)
	}
	for _, row := range rows {
		if row.Event == string(identity.AuditVerificationRefused) && strings.Contains(row.Detail, secretCred) {
			t.Fatalf("audit detail leaked raw credential: %q", row.Detail)
		}
	}

	// 5. Multiple bad cookies on one request produce at most ONE refusal audit.
	multiBad := requestWith(t, "", "")
	multiBad.Header.Set("Cookie", cookieName+"=bad1; "+cookieName+"=bad2")
	if got := SessionForRequest(app, multiBad); got.Outcome != transport.SessionAuthRefused {
		t.Fatalf("multi bad cookies = %+v, want refused", got)
	}
	if got := countRefusals(); got != 2 {
		t.Fatalf("refusal audit count after multi-cookie refusal = %d, want 2 (1 per refused request)", got)
	}
}
