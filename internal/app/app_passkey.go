package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"

	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/slicesx"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// The passkey seam (docs/specs/remote-access.md §4 "Step-up", "Passkeys").
//
// internal/identity runs the ceremonies and internal/transport carries the
// bytes; what neither of them can know is what this backend ANSWERS TO,
// because that is a setting the owner edits and a listener the boot bound.
// This file resolves it, and satisfies the transport's step-up hook over
// the same core.

// passkeyRelyingParties resolves every live relying party a passkey ceremony
// may run under right now, strictly from live in-memory state (never stats
// settings or tailnet directories on disk):
//
//   - Canonical domain: srv.CanonicalHost(), with https://<domain> and
//     https://<domain>:<port> (or http:// for *.localhost).
//   - Tailnet HTTPS: when the tailnet node is running with its TLS listener
//     attached (a.tailnet.secure.live()), https://<trimmed-DNSName> on 443.
//     Renaming the machine/tailnet or forgetting the node orphans ts.net
//     credentials, which remain listed as unusable while pairing stays the
//     fallback.
//
// When both resolve to the same hostname (e.g. a user configured their
// *.ts.net name as CanonicalDomain), entries are deduplicated by RP ID and
// their origins unioned.
func passkeyRelyingParties(a *App) []identity.RelyingParty {
	if a == nil {
		return nil
	}
	var canonicalHost, addr string
	if srv := a.transportServer.Load(); srv != nil {
		canonicalHost = srv.CanonicalHost()
		addr = srv.Addr()
	}
	return buildPasskeyRelyingParties(canonicalHost, addr, a.liveTailnetHTTPSHost())
}

func buildPasskeyRelyingParties(canonicalHost, addr, tailnetHTTPSHost string) []identity.RelyingParty {
	var out []identity.RelyingParty
	add := func(rp identity.RelyingParty) {
		rp.ID = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rp.ID), "."))
		if !rp.Configured() {
			return
		}
		for i := range out {
			if out[i].ID != rp.ID {
				continue
			}
			for _, origin := range rp.Origins {
				if !slices.Contains(out[i].Origins, origin) {
					out[i].Origins = append(out[i].Origins, origin)
				}
			}
			return
		}
		out = append(out, rp)
	}

	if domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(canonicalHost), ".")); domain != "" {
		port := ""
		if _, p, err := net.SplitHostPort(addr); err == nil {
			port = p
		}
		add(identity.RelyingParty{
			ID:          domain,
			DisplayName: appidentity.Name,
			Origins:     passkeyOrigins(domain, port),
		})
	}

	if dns := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(tailnetHTTPSHost), ".")); dns != "" {
		add(identity.RelyingParty{
			ID:          dns,
			DisplayName: appidentity.Name,
			Origins:     []string{"https://" + dns},
		})
	}
	return out
}

// liveTailnetHTTPSHost returns the normalized tailnet MagicDNS hostname when
// the tailnet TLS listener is live and the node is running, or "" otherwise.
// Pure in-memory read.
func (a *App) liveTailnetHTTPSHost() string {
	a.tailnet.mu.Lock()
	node := a.tailnet.node
	secureLive := a.tailnet.secure.live()
	a.tailnet.mu.Unlock()
	if !secureLive || node == nil {
		return ""
	}
	status := node.Status()
	if !status.Running() {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(status.DNSName), "."))
}

// PasskeyHost describes one HTTPS address currently capable of running
// WebAuthn passkey ceremonies for this backend.
type PasskeyHost struct {
	RPID    string `json:"rpId"`
	URL     string `json:"url"`
	Source  string `json:"source"`
	Current bool   `json:"current"`
}

// callerPasskeyTarget returns the connection's WebAuthn origin captured at
// WebSocket upgrade (scheme://host[:port]), falling back to RequestHost when
// only a bare host was supplied (for example direct unit tests).
func callerPasskeyTarget(ctx context.Context) string {
	if origin := transport.RequestOriginFromContext(ctx); origin != "" {
		return origin
	}
	return transport.RequestHostFromContext(ctx)
}

func (a *App) passkeyHostsFor(callerTarget string) []PasskeyHost {
	var canonicalHost, addr string
	var servesCanonical bool
	if srv := a.transportServer.Load(); srv != nil {
		canonicalHost = srv.CanonicalHost()
		addr = srv.Addr()
		if canonicalHost != "" {
			servesCanonical = srv.ServesDomain(canonicalHost)
		}
	}
	currentRP := ""
	if state := a.identityState(); state != nil && callerTarget != "" {
		currentRP = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(state.sessions.PasskeyRelyingPartyFor(callerTarget).ID), "."))
	}
	return buildPasskeyHosts(currentRP, canonicalHost, addr, servesCanonical, a.liveTailnetHTTPSHost())
}

func buildPasskeyHosts(currentRP, canonicalHost, addr string, servesCanonical bool, tailnetHTTPSHost string) []PasskeyHost {
	caller := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(currentRP), "."))
	var out []PasskeyHost
	seen := map[string]bool{}

	if dns := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(tailnetHTTPSHost), ".")); dns != "" {
		seen[dns] = true
		out = append(out, PasskeyHost{
			RPID:    dns,
			URL:     "https://" + dns + "/",
			Source:  "tailnet",
			Current: caller != "" && caller == dns,
		})
	}
	if domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(canonicalHost), ".")); domain != "" && !seen[domain] {
		seen[domain] = true
		pageURL := "https://" + domain + "/"
		if isLocalhostName(domain) {
			if _, p, err := net.SplitHostPort(addr); err == nil && p != "" {
				pageURL = "http://" + net.JoinHostPort(domain, p) + "/"
			} else {
				pageURL = "http://" + domain + "/"
			}
		} else if servesCanonical {
			if _, p, err := net.SplitHostPort(addr); err == nil && p != "" && p != "443" {
				pageURL = "https://" + net.JoinHostPort(domain, p) + "/"
			}
		}
		out = append(out, PasskeyHost{
			RPID:    domain,
			URL:     pageURL,
			Source:  "canonical",
			Current: caller != "" && caller == domain,
		})
	}
	return out
}

// passkeyOrigins is every origin a page running a ceremony may be loaded
// from, for one domain.
//
// Origins are compared scheme-and-authority exact, and a PORT is part of
// an authority, so naming only one would refuse the ceremony this backend
// had just started whenever the browser reached it by the other route.
// Two exist:
//
//   - the direct bind, `https://<domain>:<port>`, which is how a browser
//     reaches a backend serving its own domain certificate;
//   - the default port, `https://<domain>`, which is what a browser sends
//     when a reverse proxy on this machine terminates TLS on 443 and
//     forwards to the loopback bind.
//
// A proxy on some OTHER port is not derivable from anything this process
// knows, and is the deployment that has to be reached on the direct
// authority instead.
//
// The `.localhost` family is the one that runs over cleartext, because a
// browser treats those names as a secure context and WebAuthn is
// unavailable outside one. Every other name is https, since a ceremony
// would not have started.
func passkeyOrigins(domain, port string) []string {
	scheme := "https"
	if isLocalhostName(domain) {
		scheme = "http"
	}
	origins := []string{scheme + "://" + domain}
	defaultPort := (scheme == "https" && port == "443") || (scheme == "http" && port == "80")
	if port != "" && !defaultPort {
		origins = append(origins, scheme+"://"+net.JoinHostPort(domain, port))
	}
	return origins
}

// isLocalhostName reports whether a browser treats this name as loopback
// and as a secure context without a certificate.
//
// Deliberately NOT loopback.HostHeader, which is a different rule with a
// different job: it decides which Host headers this listener answers, and
// it accepts address literals — which are exactly what an RP ID may never
// be. The two are not interchangeable, and the loopback package's own doc
// says so about every pair in it.
func isLocalhostName(domain string) bool {
	return domain == "localhost" || strings.HasSuffix(domain, ".localhost")
}

// StepUpProof spends the step-up token an RPC presented and reports
// whether it proved this session. Satisfies transport.Config.StepUpProof.
//
// The token is consumed by the asking, whatever the answer — that is what
// single use means, and it is why the transport asks once per call and
// carries the result rather than letting each gate re-ask.
func StepUpProof(a *App, sessionID, token string) bool {
	state := a.identityState()
	if state == nil {
		return false
	}
	return state.sessions.SpendStepUpToken(sessionID, token)
}

// The bound half of the passkey surface (docs/specs/remote-access.md §4).
//
// Six methods, split by what they are FOR rather than by ceremony shape,
// because that split is what their annotations encode:
//
//   - registering and removing a credential are ACCESS administration,
//     beside the pairing and revocation calls, and carry the same
//     `access:admin` scope so the surface moves as a unit. One of them
//     also carries //ao:stepup: the BEGIN, which is what a registration
//     costs a proof for. The finish rides that same proof through the
//     ceremony handle, and its doc comment argues why a second would be
//     worse than nothing;
//   - proving step-up is the FLOOR, because a session that cannot ask to
//     prove itself can never satisfy the gate that just refused it.
//
// Sign-in has no method here at all. Its caller holds nothing, so it is
// an HTTP route (internal/transport authroutes.go).

// PasskeyChallengeResult is a ceremony the backend just started.
//
// Options is the WebAuthn options blob, verbatim from the library, and it
// crosses this layer unread — a typed mirror would be a second definition
// of the specification's shape that agrees with the library's only until
// it grows a field. `json.RawMessage` generates as `any`, and the browser
// half decodes its base64url members before calling
// `navigator.credentials` (frontend/src/lib/transport/passkey.ts).
type PasskeyChallengeResult struct {
	CeremonyID string          `json:"ceremonyId"`
	Options    json.RawMessage `json:"options"`
}

// PasskeySummary is one registered credential as the settings list shows
// it. Deliberately not the store row: the public key, the credential id
// and the attestation blob are not a person's business and would put
// bytes on the wire that no screen renders.
type PasskeySummary struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	CreatedAtMs  int64  `json:"createdAtMs"`
	LastUsedAtMs int64  `json:"lastUsedAtMs,omitempty"`
	// RelyingPartyID is the domain this credential was registered under.
	// An authenticator binds a credential to that exact string, so a
	// changed canonical domain leaves the credential real and unusable.
	RelyingPartyID string `json:"relyingPartyId"`
	// Usable is false when the credential's RP ID is not currently served by
	// this backend (canonical domain or active tailnet HTTPS host): the row
	// stays listed so a person can still inspect or remove it.
	Usable bool `json:"usable"`
	// UsableHere reports whether this credential's RP ID matches the host
	// this caller's connection arrived on (so step-up works from this page).
	UsableHere bool `json:"usableHere"`
	// CloneWarning is set when this authenticator's signature counter
	// failed to advance. An ANOMALY to show, never a verdict: the counter
	// is optional, authenticators that keep none report zero forever, and
	// a sign-in proceeds either way.
	CloneWarning bool `json:"cloneWarning,omitempty"`
	// BackedUp reports that the credential is synced to the person's
	// account rather than living on one device, which is what makes it
	// available on a phone they have not paired.
	BackedUp bool `json:"backedUp,omitempty"`
	// Transports is what the authenticator said it can be reached by
	// ("internal", "hybrid", "usb"). Presentation only.
	Transports []string `json:"transports,omitempty"`
}

// PasskeyStepUpGrant is a proven step-up: one token, spendable once, on
// the session that asked for it.
type PasskeyStepUpGrant struct {
	Token string `json:"token"`
	// ExpiresAtMs is when it stops being spendable. Absolute, like every
	// other deadline on this wire, because a client handed a duration has
	// to decide when its own clock started counting.
	ExpiresAtMs int64 `json:"expiresAtMs"`
}

// ListPasskeyHosts returns every HTTPS address currently active for passkey
// ceremonies on this backend (Tailscale HTTPS and/or canonical domain), and
// marks whichever matches the caller's own connection host.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) ListPasskeyHosts(ctx context.Context) ([]PasskeyHost, error) {
	if _, err := a.accessState(); err != nil {
		return nil, err
	}
	hosts := a.passkeyHostsFor(callerPasskeyTarget(ctx))
	if hosts == nil {
		return []PasskeyHost{}, nil
	}
	return hosts, nil
}

// PasskeyEnrollmentOffered reports whether this caller's session holds an
// unspent, unexpired post-pairing passkey enrollment permit AND this caller's
// connection origin supports passkey ceremonies right now. Non-spending read.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) PasskeyEnrollmentOffered(ctx context.Context) (bool, error) {
	state, err := a.accessState()
	if err != nil {
		return false, err
	}
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return false, nil
	}
	target := callerPasskeyTarget(ctx)
	if target == "" {
		return false, nil
	}
	return state.sessions.HasPasskeyEnrollmentPermit(sessionID) && state.sessions.PasskeysAvailableFor(target), nil
}

// BeginPairedPasskeyRegistration starts enrolling a passkey using a
// short-lived, single-use enrollment permit granted when the local host
// confirmed this full-access session's pairing. Never satisfies //ao:stepup
// for any other method.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) BeginPairedPasskeyRegistration(ctx context.Context, label string) (PasskeyChallengeResult, error) {
	state, err := a.accessState()
	if err != nil {
		return PasskeyChallengeResult{}, err
	}
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return PasskeyChallengeResult{}, transport.AuthRefused(identity.ReasonPasskeyRefused.Code())
	}
	target := callerPasskeyTarget(ctx)
	challenge, reason := state.sessions.BeginPairedPasskeyRegistration(state.owner.ID, sessionID, label, target)
	if reason.Refused() {
		return PasskeyChallengeResult{}, transport.AuthRefused(reason.Code())
	}
	return passkeyChallenge(challenge), nil
}

// requirePasskeyAdminProof enforces fresh proof for passkey-authorizing RPCs.
// Transport sets HostPresent only for local-host channels (never for paired
// device sessions, even over loopback); this helper mirrors //ao:stepup for
// direct in-process and unit callers.
func (a *App) requirePasskeyAdminProof(ctx context.Context, action string) error {
	if a.callerIsLocalOwner(ctx) || transport.CallerProofFromContext(ctx).StepUp {
		return nil
	}
	return transport.StepUpRequired(action)
}

// MintPasskeySetupPairing mints a full-access browser pairing invitation
// pointing at the chosen active passkey HTTPS host (Tailscale HTTPS or
// canonical domain). When confirmed on the local host, the newly paired
// browser receives a single-use enrollment permit to save a passkey right
// away.
//
//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) MintPasskeySetupPairing(ctx context.Context, rpID string) (PairingInvite, error) {
	if err := a.requirePasskeyAdminProof(ctx, "passkey setup"); err != nil {
		return PairingInvite{}, err
	}
	want := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rpID), "."))
	hosts := a.passkeyHostsFor(callerPasskeyTarget(ctx))
	var chosen *PasskeyHost
	for i := range hosts {
		if hosts[i].RPID == want {
			chosen = &hosts[i]
			break
		}
	}
	if chosen == nil {
		return PairingInvite{}, transport.AuthRefused(identity.ReasonPasskeyUnavailable.Code())
	}
	return a.mintDevicePairingOn(string(identity.DeviceBrowser), "full", identity.PairingPurposeStandard, false, func() (string, string, string, error) {
		endpoint := strings.TrimSuffix(chosen.URL, "/")
		return chosen.URL, endpoint, "", nil
	})
}

// BeginPasskeyRegistration starts enrolling a new credential for the
// owner account on the caller's connection host.
//
// `access:admin` puts it beside pairing and revocation, which is what it
// is: adding a way for a device to get in. //ao:stepup for the reason
// minting a pairing link carries it — this issues something that admits a
// future caller, and a standing grant that could register a credential
// could register its way around its own revocation.
//
//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) BeginPasskeyRegistration(ctx context.Context, label string) (PasskeyChallengeResult, error) {
	if err := a.requirePasskeyAdminProof(ctx, "passkey registration"); err != nil {
		return PasskeyChallengeResult{}, err
	}
	state, err := a.accessState()
	if err != nil {
		return PasskeyChallengeResult{}, err
	}
	target := callerPasskeyTarget(ctx)
	sessionID := transport.SessionFromContext(ctx)
	challenge, reason := state.sessions.BeginPasskeyRegistration(state.owner.ID, sessionID, label, target)
	if reason.Refused() {
		return PasskeyChallengeResult{}, transport.AuthRefused(reason.Code())
	}
	return passkeyChallenge(challenge), nil
}

// FinishPasskeyRegistration records the credential the authenticator just
// produced.
//
// The account is the one the BEGIN named and never one the response could
// claim, which is the session core's rule; this method only carries bytes.
//
// Deliberately NO //ao:stepup, and the argument is the ceremony's own
// shape: this call is unreachable without a ceremony id, and the only
// thing that mints one is a BeginPasskeyRegistration that already passed
// step-up (or a BeginPairedPasskeyRegistration bound to this session's
// host-confirmed enrollment permit). That handle is in-memory, single-use,
// expires in identity.PasskeyCeremonyTTL, and cannot be answered without a
// signature over its challenge.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) FinishPasskeyRegistration(ctx context.Context, ceremonyID string, response json.RawMessage) (PasskeySummary, error) {
	state, err := a.accessState()
	if err != nil {
		return PasskeySummary{}, err
	}
	callerSession := transport.SessionFromContext(ctx)
	row, reason := state.sessions.FinishPasskeyRegistration(ceremonyID, callerSession, response)
	if reason.Refused() {
		return PasskeySummary{}, transport.AuthRefused(reason.Code())
	}
	callerRP := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(state.sessions.PasskeyRelyingPartyFor(callerPasskeyTarget(ctx)).ID), "."))
	return passkeySummary(row, activeRPIDSet(state.sessions.PasskeyRelyingParties()), callerRP), nil
}

// ListPasskeys returns the owner's registered credentials, oldest first.
//
//ao:scope access:admin
//ao:route home
func (a *App) ListPasskeys(ctx context.Context) ([]PasskeySummary, error) {
	state, err := a.accessState()
	if err != nil {
		return nil, err
	}
	rows, err := state.sessions.ListPasskeys(state.owner.ID)
	if err != nil {
		return nil, fmt.Errorf("access: list passkeys: %w", err)
	}
	active := activeRPIDSet(state.sessions.PasskeyRelyingParties())
	callerRP := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(state.sessions.PasskeyRelyingPartyFor(callerPasskeyTarget(ctx)).ID), "."))
	out := make([]PasskeySummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, passkeySummary(row, active, callerRP))
	}
	return out, nil
}

// DeletePasskey removes one credential. Reports whether a row was there,
// so a second click from a stale list answers what it asked rather than a
// lookup failure.
//
// Carries no //ao:stepup, on the same argument every subtraction on the
// access surface makes: it issues nothing, and a device the owner granted
// `access:admin` must be able to remove a passkey from a phone it can
// still reach. It also ends no SESSION — a session a passkey signed in is
// an ordinary session on an ordinary device row, revoked the way every
// other one is — and the surface says so rather than implying otherwise.
//
//ao:scope access:admin
//ao:route home
func (a *App) DeletePasskey(passkeyID string) (bool, error) {
	state, err := a.accessState()
	if err != nil {
		return false, err
	}
	removed, err := state.sessions.DeletePasskey(state.owner.ID, passkeyID)
	if err != nil {
		return false, fmt.Errorf("access: remove passkey: %w", err)
	}
	return removed, nil
}

// BeginPasskeyStepUp starts the ceremony that proves a person is at the
// keyboard right now, for the session making the call.
//
// `session` is the FLOOR, and it has to be: this is how a session
// SATISFIES the gate that just refused it, so requiring any grant would
// make step-up reachable only to sessions that had already been granted
// something — and the calls behind step-up are precisely the ones no
// grant can open. It discloses nothing either: the challenge is random,
// the session is the connection's own, and finishing it requires a
// signature from a credential registered on this account.
//
//ao:scope session
//ao:route home
//ao:bridge
func (a *App) BeginPasskeyStepUp(ctx context.Context) (PasskeyChallengeResult, error) {
	state, err := a.accessState()
	if err != nil {
		return PasskeyChallengeResult{}, err
	}
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		// An in-process caller, a background saga, or a test. There is no
		// session to elevate, and every gate admits such a caller before it
		// ever asks — so a ceremony here would mint a token nothing needs.
		return PasskeyChallengeResult{}, fmt.Errorf("access: step-up is for a call made from a session")
	}
	challenge, reason := state.sessions.BeginPasskeyStepUp(sessionID, callerPasskeyTarget(ctx))
	if reason.Refused() {
		return PasskeyChallengeResult{}, transport.AuthRefused(reason.Code())
	}
	return passkeyChallenge(challenge), nil
}

// FinishPasskeyStepUp verifies the assertion and answers the single-use
// token the caller attaches to its next call.
//
// The caller's connection session MUST match the session that began the
// ceremony (checked before consuming the ceremony so another session cannot
// burn or hijack an in-flight step-up), and the resulting token is bound to
// that same session when spent (transport.Config.StepUpProof).
//
//ao:scope session
//ao:route home
//ao:bridge
func (a *App) FinishPasskeyStepUp(ctx context.Context, ceremonyID string, response json.RawMessage) (PasskeyStepUpGrant, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return PasskeyStepUpGrant{}, fmt.Errorf("access: step-up is for a call made from a session")
	}
	state, err := a.accessState()
	if err != nil {
		return PasskeyStepUpGrant{}, err
	}
	// No peer address: an RPC has no request here, and the audit entry the
	// session core writes carries the user, device and session instead —
	// which is the attribution that identifies a call on an open socket.
	grant, reason := state.sessions.FinishPasskeyStepUp(ceremonyID, sessionID, response, "")
	if reason.Refused() {
		return PasskeyStepUpGrant{}, transport.AuthRefused(reason.Code())
	}
	return PasskeyStepUpGrant{Token: grant.Token, ExpiresAtMs: grant.ExpiresAtMillis}, nil
}

// VerifyBrowserUnlock consumes fresh proof for the current session without
// replacing its credentials or grants. The browser owns its local screen lock.
//
//ao:scope session
//ao:route home
func (a *App) VerifyBrowserUnlock(ctx context.Context, ceremonyID string, response json.RawMessage) error {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return fmt.Errorf("access: browser unlock requires a session")
	}
	state, err := a.accessState()
	if err != nil {
		return err
	}
	// Host presence can satisfy administrative step-up, but must never
	// substitute for the passkey that unlocks a paired browser's content.
	grant, reason := state.sessions.FinishPasskeyStepUp(ceremonyID, sessionID, response, "")
	if reason.Refused() {
		return transport.AuthRefused(reason.Code())
	}
	if !state.sessions.SpendStepUpToken(sessionID, grant.Token) {
		return transport.AuthRefused(identity.ReasonKeyMismatch.Code())
	}
	return nil
}

// passkeyChallenge is the one projection of a started ceremony onto the
// wire, so the two begins cannot disagree about its shape.
func passkeyChallenge(challenge identity.PasskeyChallenge) PasskeyChallengeResult {
	return PasskeyChallengeResult{
		CeremonyID: challenge.CeremonyID,
		Options:    challenge.Options,
	}
}

func activeRPIDSet(parties []identity.RelyingParty) map[string]bool {
	out := make(map[string]bool, len(parties))
	for _, rp := range parties {
		if id := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rp.ID), ".")); id != "" {
			out[id] = true
		}
	}
	return out
}

// passkeySummary projects one stored credential for the settings list.
// active is the set of live RP IDs this backend currently answers to;
// callerHost is the normalized host the caller's connection arrived on.
func passkeySummary(row store.Passkey, active map[string]bool, callerHost string) PasskeySummary {
	rpID := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(row.RPID), "."))
	caller := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(callerHost), "."))
	usable := rpID != "" && active[rpID]
	return PasskeySummary{
		ID:             row.ID,
		Label:          row.Label,
		CreatedAtMs:    row.CreatedAt,
		LastUsedAtMs:   row.LastUsedAt,
		RelyingPartyID: row.RPID,
		Usable:         usable,
		UsableHere:     usable && caller != "" && rpID == caller,
		CloneWarning:   row.CloneWarning,
		BackedUp:       row.BackupState,
		Transports:     slicesx.OrEmpty(row.Transports),
	}
}
