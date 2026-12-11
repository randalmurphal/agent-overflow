package deviceclient

import (
	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/authlimit"
	"agent-overflow/internal/logging"
	"agent-overflow/internal/workgroup"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"time"
)

// Client is this installation's attachment to one paired backend: the
// device key, the rotating session, and the pinned transport all three of
// them are presented over.
//
// One per backend, and safe for concurrent use — a `--connect` stub asks
// it for a ticket on every carried upgrade while a status loop asks it for
// headers, and the rotation rules below are only rules if both callers
// observe one exchange.
type Client struct {
	// dir is the profile directory: where the key lives, and where the
	// session file this client rewrites on every rotation lives.
	dir string
	key *ecdsa.PrivateKey
	// base is the URL this client dials, which is not always the endpoint
	// the payload printed (dialBase).
	base   string
	http   *http.Client
	routes *routeTransport
	dial   DialContextFunc
	// probe is AwaitActivation's interval (WithProbeInterval). Zero means
	// probeInterval.
	probe time.Duration
	// now is the clock, so a test can age a credential without sleeping.
	// Never nil: New fills it.
	now func() time.Time
	// lifetime is the owner's (WithLifetime), nil without one. It bounds a
	// rotation's waits (rotationWait).
	lifetime context.Context
	// rotations runs each renewal's exchange; WaitRenewal joins it.
	rotations workgroup.Group

	mu sync.Mutex
	// session is the stored pair, held in memory because it is read on
	// every request and written only on rotation.
	session Session
	// lastHealth is the most recent verified /healthz answer observed for
	// this paired computer (routes.go, refresh_recovery.go).
	lastHealth HealthInfo
	hasHealth  bool
	// Retired clients cannot write a replacement profile or authorize a
	// request. This fences late renewals after removal or re-pairing.
	retired bool
	// renewing is the in-flight rotation, or nil. Two callers asking at
	// once must observe ONE exchange: a second concurrent renewal would
	// present a secret the first already spent, which the backend reads
	// as reuse evidence and answers by ending the session.
	renewing *renewal
}

// renewal is one rotation, shared by every caller that arrived while it
// was in flight. The error is read only after done closes, which is the
// happens-before that lets a waiter read it without the lock. cancel ends
// the rotation's context; retirement calls it, since a retired owner never
// writes the answer.
type renewal struct {
	done   chan struct{}
	err    error
	cancel context.CancelFunc
}

// renewMargin is how close to expiry a credential is rotated before it is
// used rather than after it is refused.
//
// One minute: long enough that a ticket minted with the old credential
// cannot lapse between the mint and the upgrade it is for, and small
// against the shortest access window the backend issues. The browser half
// uses the same number for the same reasons
// (frontend/src/lib/transport/deviceSession.ts).
const renewMargin = time.Minute

// ErrSessionEnded means the backend will not honour this session again:
// revoked, expired past renewal, or a refresh secret that was presented
// twice. The stored session is gone by the time a caller sees this, and
// the only way back is a fresh pairing link.
//
// One error for every such refusal, deliberately. The reason codes differ
// and the audit log keeps them, but the person's next action does not
// change between them, and a client that branched would offer four
// spellings of "pair this device again".
var ErrSessionEnded = errors.New(
	"deviceclient: this backend no longer honours this device's session; pair this device again")

// ErrAwaitingConfirmation means the session is real and admits nothing
// yet: the owner has not matched the verification number. The credential
// is kept — this is the one refusal where presenting the same credential
// again is expected to succeed shortly.
var ErrAwaitingConfirmation = errors.New(
	"deviceclient: this pairing is waiting for the owner to confirm the verification number")

// ErrUnreachable marks a transport-level failure to reach the paired backend
// (dial error, timeout, no verified route), distinct from an HTTP answer such
// as 503 or 429 from a live backend.
var ErrUnreachable = errors.New("deviceclient: backend unreachable")

type unreachableError struct{ err error }

func (e unreachableError) Error() string        { return e.err.Error() }
func (e unreachableError) Unwrap() error        { return e.err }
func (e unreachableError) Is(target error) bool { return target == ErrUnreachable }

func wrapUnreachable(err error) error {
	if err == nil || errors.Is(err, ErrUnreachable) {
		return err
	}
	return unreachableError{err: err}
}

// IsUnreachable reports whether err represents a transport-level failure to
// reach the paired backend rather than an HTTP status response from it.
func IsUnreachable(err error) bool {
	return errors.Is(err, ErrUnreachable)
}

// Refusal is a credential route's typed refusal: the HTTP status and the
// code from `internal/identity`'s closed set. Carried rather than
// flattened so a caller that wants the code for a log has it, while
// callers that only need to act use the sentinels above.
type Refusal struct {
	Status int
	Reason string
}

// Refused marks this as a verdict rather than a failure to reach one, for
// the outcome of a slow-step line (logging.ErrorOutcome).
func (r *Refusal) Refused() bool { return true }

func (r *Refusal) Error() string {
	if r.Reason == "" {
		return fmt.Sprintf("deviceclient: the backend refused this credential (HTTP %d)", r.Status)
	}
	return fmt.Sprintf("deviceclient: the backend refused this credential (%s)", r.Reason)
}

// grant is the wire shape both credential-issuing routes answer with
// (transport.TokenGrant), plus the refusal body's one field. One struct,
// because a refusal and a grant arrive on the same route and reading them
// apart would mean deciding which to decode before knowing which it is.
type grant struct {
	refreshRecovery      bool
	SessionID            string   `json:"sessionId"`
	Credential           string   `json:"credential"`
	ExpiresAtMs          int64    `json:"expiresAtMs"`
	RefreshSecret        string   `json:"refreshSecret"`
	RefreshExpiresAtMs   int64    `json:"refreshExpiresAtMs"`
	AwaitingConfirmation bool     `json:"awaitingConfirmation"`
	VerificationNumber   string   `json:"verificationNumber"`
	PairingID            string   `json:"pairingId"`
	Scopes               []string `json:"scopes"`
	Reason               string   `json:"reason"`
}

// Pairing is what a completed redemption tells the person running it.
type Pairing struct {
	// BackendName and Endpoint are what the link named, echoed back so a
	// terminal can say which machine it is pairing with before the number.
	BackendName string
	Endpoint    string
	// VerificationNumber is the six digits the owner compares against
	// their own screen. It comes from the redemption RESPONSE — the
	// backend derives it from the key this device just proved it holds
	// (`internal/identity.Sessions.VerificationNumber`), which is what
	// makes a mismatch mean "some other device redeemed this link"
	// rather than "somebody mistyped".
	VerificationNumber string
	// SessionID and Scopes are what was issued. The session admits
	// nothing until the owner confirms.
	SessionID string
	Scopes    []string
}

// Pair spends a pairing link, saves the session it issued, and returns the
// client that owns it. It is Redeem followed by Save with the redemption
// detached from ctx: once sent, the redemption spends the single-use link on
// the far side, so it and the save finish whatever the caller does, and a
// caller that stopped waiting cannot burn the link with nothing stored. The
// HTTP client's timeout bounds it.
//
// The returned credential is real and admits nothing yet. Every
// presentation refuses until the owner matches Pairing.VerificationNumber,
// which is what AwaitActivation waits for.
func Pair(ctx context.Context, dir string, link Link, label, platform string, opts ...Option) (*Client, Pairing, error) {
	redeemed, err := Redeem(context.WithoutCancel(ctx), dir, link, label, platform, opts...)
	if err != nil {
		return nil, Pairing{}, err
	}
	var client *Client
	var pairing Pairing
	err = WithSession(dir, link.BackendID, func(held *HeldSession) (err error) {
		client, pairing, err = redeemed.Save(held, "")
		return err
	})
	return client, pairing, err
}

// Redemption is a pairing link this installation has spent, with the
// session the far side issued for it not saved yet (Redeem). Save stores
// it, once. A redemption that is dropped leaves that session on the far side
// with nobody holding it, until it expires or that computer ends it.
type Redemption struct {
	client  *Client
	session Session
	pairing Pairing
	// spent is set by the first Save, whatever it answers.
	mu    sync.Mutex
	spent bool
}

// errRedemptionSpent answers a Save after the first.
var errRedemptionSpent = errors.New("deviceclient: this redemption was already saved once; pair again for a new session")

// Redeem spends a pairing link and enrolls this installation as a device,
// returning the issued session unsaved.
//
// The order is the mechanism, and it is `internal/identity`'s rather than
// this package's: the key is generated and persisted FIRST, the redemption
// presents a signed proof over its own request, and the thumbprint the
// backend records is therefore derived from a key this process has
// demonstrated it holds. There is no separate "register the key" step that
// could be skipped, and a link read off a screen buys nothing without it.
//
// ctx ends the redemption at any point, its exchange included; a caller
// that must not burn the link with nothing stored detaches it (Pair). The
// owner's lifetime (WithLifetime) ends it only before the exchange is sent.
func Redeem(ctx context.Context, dir string, link Link, label, platform string, opts ...Option) (*Redemption, error) {
	key, err := EnrollDeviceKey(dir)
	if err != nil {
		return nil, err
	}
	base, err := dialBase(link.Endpoint, link.CertFingerprint)
	if err != nil {
		return nil, err
	}
	client := newClient(dir, key, base, link.CertFingerprint, Session{}, opts)

	body, err := json.Marshal(struct {
		Token string `json:"token"`
		// KeyThumbprint is deliberately absent. It is the carrier for a
		// device that cannot sign, and the backend ignores it entirely
		// whenever a header proof is present — sending one anyway would
		// be a second, weaker claim about the key this proof already
		// names.
		Label    string `json:"label,omitempty"`
		Platform string `json:"platform,omitempty"`
	}{Token: link.Token, Label: label, Platform: platform})
	if err != nil {
		return nil, fmt.Errorf("deviceclient: encode the redemption: %w", err)
	}
	if client.lifetime != nil && client.lifetime.Err() != nil {
		return nil, fmt.Errorf("deviceclient: the redemption was not sent: %w", context.Cause(client.lifetime))
	}
	redeemer, err := redemptionHTTP(client.http, resolveOptions(opts).redemption)
	if err != nil {
		return nil, err
	}
	issued, err := client.exchange(ctx, redeemer, authPairPath, body, nil, resolveOptions(opts).retry)
	if err != nil {
		return nil, err
	}
	return &Redemption{
		client: client,
		session: Session{
			OwnDevice:          link.Purpose == "own-device" || link.Purpose == "own-introduction",
			RefreshRecovery:    &issued.refreshRecovery,
			BackendID:          link.BackendID,
			BackendName:        link.BackendName,
			Endpoint:           link.Endpoint,
			CertFingerprint:    link.CertFingerprint,
			SessionID:          issued.SessionID,
			Credential:         issued.Credential,
			ExpiresAtMs:        issued.ExpiresAtMs,
			RefreshSecret:      issued.RefreshSecret,
			RefreshExpiresAtMs: issued.RefreshExpiresAtMs,
			Scopes:             issued.Scopes,
			Label:              label,
		},
		pairing: Pairing{
			BackendName:        link.BackendName,
			Endpoint:           link.Endpoint,
			VerificationNumber: issued.VerificationNumber,
			SessionID:          issued.SessionID,
			Scopes:             issued.Scopes,
		},
	}, nil
}

// Save writes the redeemed session to the computer's held session file,
// named nickname, and returns the client that owns it. The caller decides
// under the same hold whether the computer may be enrolled
// (HeldSession.Stored), so another process cannot write between that
// decision and this write.
//
// The saved session replaces the stored one whole. A re-pairing starts
// without the stored routes and last endpoint: its endpoint and pin come
// from the link, routes stored under the old pairing were verified against
// the old pin, and the new client learns the computer's routes again on its
// first authenticated connection. The caller says which nickname, if any,
// the replacement keeps.
//
// Save is single use: every call after the first, concurrent ones included,
// writes nothing and answers errRedemptionSpent. It refuses a held session
// of another profile directory: the session's credential is bound to this
// directory's device key.
func (r *Redemption) Save(held *HeldSession, nickname string) (*Client, Pairing, error) {
	if !held.inProfile(r.client.dir) {
		return nil, Pairing{}, fmt.Errorf("deviceclient: a session redeemed for the device in %s cannot be saved in another profile", r.client.dir)
	}
	r.mu.Lock()
	spent := r.spent
	r.spent = true
	r.mu.Unlock()
	if spent {
		return nil, Pairing{}, errRedemptionSpent
	}
	session := r.session
	session.Nickname = nickname
	if err := held.Write(session); err != nil {
		return nil, Pairing{}, err
	}
	// Nobody holds the client until Save returns it, so its mutex is free
	// under the session file's lock; it is for the readers that will.
	r.client.mu.Lock()
	r.client.session = session
	r.client.installRoutes()
	r.client.mu.Unlock()
	return r.client, r.pairing, nil
}

// Open builds a client over a session this installation already holds.
//
// It reads the device key and never mints one: a profile whose session
// survived while its key did not is a device that can no longer sign for
// the thumbprint its session names, and a fresh key would be refused one
// round trip later under a reason describing a different problem. The
// caller gets ErrNoDeviceKey and can forget the session.
func Open(dir string, session Session, opts ...Option) (*Client, error) {
	key, err := DeviceKey(dir)
	if err != nil {
		return nil, err
	}
	base, err := dialBase(session.Endpoint, session.CertFingerprint)
	if err != nil {
		return nil, err
	}
	client := newClient(dir, key, base, session.CertFingerprint, session, opts)
	client.installRoutes()
	return client, nil
}

func newClient(dir string, key *ecdsa.PrivateKey, base, fingerprint string, session Session, opts []Option) *Client {
	resolved := resolveOptions(opts)
	return &Client{
		dir:      dir,
		key:      key,
		base:     base,
		http:     credentialHTTPClient(fingerprint, opts...),
		dial:     resolved.dial,
		probe:    resolved.probe,
		now:      time.Now,
		lifetime: resolved.lifetime,
		session:  session,
	}
}

// Session returns a snapshot of the stored session. A copy: the caller
// reads fields off it while a rotation may be replacing this client's own.
func (c *Client) Session() Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired {
		return Session{BackendID: c.session.BackendID, Endpoint: c.session.Endpoint}
	}
	held := c.session
	if held.Scopes != nil {
		held.Scopes = append([]string{}, held.Scopes...)
	}
	held.Routes = slices.Clone(held.Routes)
	if held.RefreshRecovery != nil {
		supported := *held.RefreshRecovery
		held.RefreshRecovery = &supported
	}
	return held
}

// SessionScopes returns a copy of the paired session's granted scopes so
// carriers forwarding a paired upstream can populate manifest sessionScopes.
// Preserves nil (unknown/absent grant metadata) separately from an explicitly
// empty slice so callers can fall back to upstream manifest metadata when nil.
func (c *Client) SessionScopes() []string {
	return c.Session().Scopes
}

// Endpoint is the stable base callers address, promoted to HTTPS when pinned.
// The shared RoundTripper may select a verified alternative before sending.
func (c *Client) Endpoint() string { return c.base }

// RoundTripper is the pinned transport, for a caller that has to make its
// own request to this backend — the `--connect` stub's reverse proxy, and
// the manifest probe beside it. Handing out the transport rather than a
// second configuration is what keeps "every request to this backend is
// verified the same way" a property of the client instead of a convention.
func (c *Client) RoundTripper() http.RoundTripper { return c.http.Transport }

// Authorize attaches this device's session credential and a proof minted
// for THIS request.
//
// The proof binds the method and the path, so it must be minted against
// the request that will carry it and never reused: a cached one is refused
// as `proof_replayed`, and one carried to another route as
// `proof_not_bound`.
func (c *Client) Authorize(req *http.Request) error {
	c.mu.Lock()
	if c.retired {
		c.mu.Unlock()
		return ErrNoSession
	}
	credential := c.session.Credential
	c.mu.Unlock()
	if credential == "" {
		return ErrNoSession
	}
	proof, err := mintProof(c.key, req.Method, req.URL.Path, c.now())
	if err != nil {
		return err
	}
	req.Header.Set(SessionCredentialHeader, credential)
	req.Header.Set(DeviceKeyHeader, proof)
	return nil
}

// Ticket mints the single-use ticket the WebSocket upgrade names this
// session with, and is the one call that both rotates and retries.
//
// The shape is the browser's (`deviceSession.mintDialTicket`) because the
// backend's rules are the same on both sides:
//
//   - A credential inside renewMargin of expiry is rotated BEFORE the
//     mint, so the ticket cannot outlive the credential that bought it.
//   - A refused mint is ambiguous — `/auth/ticket` answers the
//     unfingerprintable 404 for "not admitted yet" and "not admitted any
//     more" alike — so ONE rotation tells them apart: a live session
//     rotates and the retried mint succeeds, a dead one refuses the
//     rotation, which forgets the stored session and answers
//     ErrSessionEnded.
//   - The retry mints a FRESH proof. The first attempt's is spent.
func (c *Client) Ticket(ctx context.Context) (string, error) {
	if err := c.renewIfStale(ctx); err != nil {
		return "", err
	}
	ticket, err := c.mintTicket(ctx)
	if err == nil {
		return ticket, nil
	}
	// The connection went away before the backend answered. Rebinding a
	// listener closes every connection it was serving, and joining a
	// personal group rebinds one (the LAN listener it enables), as does a
	// sharing or domain settings change; a pooled connection can also be
	// closed just as it is reused. net/http does not replay a POST, so the
	// drop surfaces here as the mint's own failure even though the backend
	// decided nothing. Repeat it once on a new connection: no ticket was
	// issued, a ticket carries no durable effect, and the retry mints the
	// fresh proof a second attempt requires.
	if connectionDropped(ctx, err) {
		retried, retryErr := c.mintTicket(ctx)
		if retryErr == nil {
			return retried, nil
		}
		err = retryErr
	}
	var refusal *Refusal
	if !errors.As(err, &refusal) {
		return "", err
	}
	if err := c.renew(ctx); err != nil {
		return "", err
	}
	return c.mintTicket(ctx)
}

// connectionDropped reports whether a request ended because its connection
// went away before the backend answered, rather than because the backend
// answered something. Both spellings mean the same thing from here:
// nothing came back, so nothing was decided, and neither is evidence about
// the session. A dial that never connected is a different fact and is not
// one of these, so an outage is still reported as an outage.
func connectionDropped(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// DialURL is the WebSocket endpoint a freshly minted ticket names its
// session on. Separate from Ticket because the caller decides when to
// spend it: the ticket is single-use and lives seconds, so it is minted
// immediately before the dial and never held.
func (c *Client) DialURL(ticket string) (string, error) {
	return webSocketURL(c.base, ticket)
}

// WebSocketURL is the same endpoint with no ticket on it, for a caller
// that mints its own per upgrade — which is what a long-lived reverse
// proxy has to do, since a ticket baked into its target would be spent by
// the first handshake and refused by every one after it.
func (c *Client) WebSocketURL() (string, error) {
	return webSocketURL(c.base, "")
}

// probeInterval and probeDeadline are how the terminal waits for the owner
// to confirm. They match the browser pairing screen's constants exactly
// (frontend/src/lib/components/pairing/PairingScreen.svelte), because they
// are answers about the BACKEND — the confirmation window is ten minutes
// (identity.PairingConfirmWindow) and the credential routes share one
// per-peer budget — and two clients waiting on one window should not
// disagree about how long it is. probeInterval is a variable so a test can
// observe repeated polls without waiting it out.
var probeInterval = 3 * time.Second

const probeDeadline = 10 * time.Minute

// AwaitActivation blocks until the owner confirms the verification number,
// the pairing is refused, or the confirmation window closes.
//
// Pending renewal is a read-only confirmation check: it neither spends the
// refresh secret nor issues a grant. The first successful renewal activates
// this client. Unlike ticket refusal, renewal distinguishes cancellation from
// waiting, so a rejected pairing ends promptly.
func (c *Client) AwaitActivation(ctx context.Context) error {
	deadline := c.now().Add(probeDeadline)
	interval := probeInterval
	if c.probe > 0 {
		interval = c.probe
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		err := c.renew(ctx)
		if err == nil {
			return nil
		}
		var refusal *Refusal
		if errors.Is(err, ErrSessionEnded) || errors.Is(err, ErrNoSession) || errors.As(err, &refusal) || !c.now().Before(deadline) {
			return err
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// SetNickname records what this installation calls the backend, or clears
// it when the nickname is empty.
//
// Written through the client rather than by a caller editing the file,
// because a rotation is replacing that same file whenever the credential
// comes due: a write that raced one would either lose the nickname or
// roll the credential back to a refresh secret the backend has already
// spent. Taking the same lock rotate does makes the two orderly.
func (c *Client) SetNickname(ctx context.Context, nickname string) error {
	ctx, cancel := context.WithTimeout(ctx, profileWriteTimeout)
	defer cancel()
	return c.sessionTransaction(ctx, func(path string, latest *Session) error {
		latest.Nickname = nickname
		return writeSession(path, *latest)
	})
}

// Retired reports whether this owner can never authorize or write again:
// the backend refused its session for good, or a replacement now owns the
// profile. A cache holding one has a miss, not a client.
func (c *Client) Retired() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.retired
}

// Retire closes this in-memory owner before a replacement writes the same
// profile or the profile is forgotten (HeldSession.Remove), so a rotation in
// flight cannot write it back. It leaves the file alone.
func (c *Client) Retire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retireLocked()
	c.session = Session{BackendID: c.session.BackendID, Endpoint: c.session.Endpoint}
	if c.routes != nil {
		c.routes.CloseIdleConnections()
	}
}

// retireLocked marks this owner retired and ends a renewal exchange it has
// in flight, whose answer it would never write. Caller holds c.mu.
func (c *Client) retireLocked() {
	c.retired = true
	if c.renewing != nil {
		c.renewing.cancel()
	}
}

// mintTicket performs one /auth/ticket exchange with a fresh proof.
func (c *Client) mintTicket(ctx context.Context) (_ string, err error) {
	defer func(started time.Time) { logSlowStep(stepTicket, started, err) }(time.Now())
	req, err := c.request(ctx, http.MethodPost, authTicketPath, nil)
	if err != nil {
		return "", err
	}
	if err := c.Authorize(req); err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", wrapUnreachable(fmt.Errorf("deviceclient: mint a socket ticket: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// This route answers the unfingerprintable 404 rather than a
		// typed reason, by design: a caller that names no live session
		// has nothing to bind a ticket to, and saying which of the
		// reasons applied would distinguish "this backend has sessions"
		// from "this path does not exist". The caller disambiguates by
		// rotating, not by reading a code that is not there.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		if resp.StatusCode == http.StatusTooManyRequests {
			return "", authlimit.By(resp.Header, "connections")
		}
		if err := temporaryHTTPFailure(resp.StatusCode, "try again"); err != nil {
			return "", err
		}
		return "", &Refusal{Status: resp.StatusCode}
	}
	var minted struct {
		Ticket string `json:"ticket"`
	}
	if err := decodeBody(resp.Body, &minted); err != nil {
		return "", err
	}
	if minted.Ticket == "" {
		return "", errors.New("deviceclient: the backend answered a socket ticket with no ticket in it")
	}
	c.mu.Lock()
	knownRecovery := c.session.RefreshRecovery != nil && *c.session.RefreshRecovery
	c.mu.Unlock()
	if !knownRecovery && resp.Header.Get(RefreshRecoveryHeader) == "1" {
		if err := c.sessionTransaction(ctx, func(path string, latest *Session) error {
			if latest.RefreshRecovery != nil && *latest.RefreshRecovery {
				return nil
			}
			supported := true
			latest.RefreshRecovery = &supported
			return writeSession(path, *latest)
		}); err != nil {
			return "", err
		}
	}
	return minted.Ticket, nil
}

// renewIfStale rotates only when the held credential is close enough to
// expiry that the next call could be refused for age alone.
//
// The expiry is judged and the rotation joined or started under one hold of
// c.mu. A rotation that finished between the two would otherwise be followed
// by a second one over the session it had just stored.
func (c *Client) renewIfStale(ctx context.Context) error {
	c.mu.Lock()
	expiresAt := c.session.ExpiresAtMs
	if expiresAt <= 0 || c.now().Add(renewMargin).UnixMilli() < expiresAt {
		c.mu.Unlock()
		return nil
	}
	flight, err := c.renewalLocked(ctx)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return flight.wait(ctx)
}

// Renew rotates the session once, coalesced with any rotation in flight.
// A refused manifest is ambiguous the same way a refused ticket is, and
// this is how a caller that fetched one tells an aged credential from a
// dead session: a live session rotates and the retried fetch serves, a
// dead one refuses the rotation and answers ErrSessionEnded.
//
// ctx bounds the caller's wait, not the rotation (see renew). A ctx that has
// already ended still starts or joins the rotation, and the call answers
// ctx's error. A ctx that ends during the wait answers the rotation's
// outcome if the rotation has finished by then, and ctx's error otherwise.
func (c *Client) Renew(ctx context.Context) error { return c.renew(ctx) }

// WaitRenewal blocks until the rotation in flight, if any, has finished and
// saved its outcome. Shutdown calls it so that a rotation the backend may
// already have committed is not cut off before its successor is saved. The
// HTTP client's timeout bounds the wait; once the owner's lifetime has ended,
// only a legacy exchange already sent is still waited for (rotationWait).
func (c *Client) WaitRenewal() {
	c.rotations.Wait()
}

// renew coalesces callers in this process. The profile transaction and saved
// successor also coordinate independent processes; see refresh_recovery.go.
//
// The exchange runs detached from the caller that started it. A leader
// whose own request was cancelled mid-rotation must not abort an exchange
// the backend may already have committed: every waiter would fail, and the
// next rotation would present a secret the backend has already spent. The
// HTTP client's timeout and the profile lock waits keep it finite, and a
// cancelled caller returns at once while the rotation finishes for the rest.
// Only retirement and the owner's lifetime end the rotation itself
// (retireLocked, rotationWait).
func (c *Client) renew(ctx context.Context) error {
	c.mu.Lock()
	flight, err := c.renewalLocked(ctx)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return flight.wait(ctx)
}

// renewalLocked joins the rotation in flight or starts one over the held
// session. Caller holds c.mu.
func (c *Client) renewalLocked(ctx context.Context) (*renewal, error) {
	if c.retired {
		return nil, ErrSessionEnded
	}
	if c.renewing != nil {
		return c.renewing, nil
	}
	held := c.session
	rotateCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	flight := &renewal{done: make(chan struct{}), cancel: cancel}
	c.renewing = flight
	c.rotations.Go(func() {
		flight.err = c.rotate(rotateCtx, held)
		cancel()
		c.mu.Lock()
		c.renewing = nil
		c.mu.Unlock()
		close(flight.done)
	})
	return flight, nil
}

// wait is the answer Renew documents.
func (r *renewal) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
	}
	select {
	case <-r.done:
		return r.err
	default:
		return ctx.Err()
	}
}

// maxResponseBytes bounds one credential response. These bodies carry a
// credential, two timestamps and a short list of scope names; the cap is
// what stops a wedged or misconfigured endpoint making this process
// allocate on its behalf.
const maxResponseBytes = 64 << 10

// exchange performs one credential-issuing POST and reads the grant or the
// typed refusal out of it.
//
// The session headers are attached only when `held` is non-nil, which is
// exactly the difference between the two routes: a redemption presents a
// link token and a proof and nothing else, while a rotation presents the
// secret in the body and its proof in the header. Neither ever puts a
// proof in the body — a proof a caller may write into the same document it
// is proving something about is not a proof.
//
// then, when set, is what a person does after an exchange the backend gave
// no verdict on (WithRetryRemedy); every such failure ends with it.
func (c *Client) exchange(ctx context.Context, hc *http.Client, path string, body []byte, held *Session, then string) (_ grant, err error) {
	step := stepRenew
	if path == authPairPath {
		step = stepPair
	}
	defer func(started time.Time) { logSlowStep(step, started, err) }(time.Now())
	req, err := c.request(ctx, http.MethodPost, path, body)
	if err != nil {
		return grant{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	proof, err := mintProof(c.key, req.Method, path, c.now())
	if err != nil {
		return grant{}, err
	}
	req.Header.Set(DeviceKeyHeader, proof)
	if held != nil && held.Credential != "" {
		req.Header.Set(SessionCredentialHeader, held.Credential)
	}

	resp, err := hc.Do(req)
	if err != nil {
		unreached := fmt.Errorf("deviceclient: reach %s%s: %w", c.base, path, err)
		if then != "" {
			unreached = fmt.Errorf("%w; %s", unreached, then)
		}
		return grant{}, wrapUnreachable(unreached)
	}
	defer func() { _ = resp.Body.Close() }()

	var answered grant
	if err := decodeBody(resp.Body, &answered); err != nil && resp.StatusCode == http.StatusOK {
		return grant{}, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		attempts := "sign-in renewals"
		if step == stepPair {
			attempts = "pairing attempts"
		}
		limited := authlimit.By(resp.Header, attempts)
		limited.Then = cmp.Or(then, limited.Then)
		return grant{}, limited
	}
	if err := temporaryHTTPFailure(resp.StatusCode, cmp.Or(then, "try again")); err != nil {
		return grant{}, err
	}
	if resp.StatusCode != http.StatusOK || answered.SessionID == "" || answered.Credential == "" {
		if answered.Reason == "" {
			return grant{}, fmt.Errorf("deviceclient: backend returned an invalid credential response (HTTP %d)", resp.StatusCode)
		}
		return grant{}, &Refusal{Status: resp.StatusCode, Reason: answered.Reason}
	}
	answered.refreshRecovery = resp.Header.Get(RefreshRecoveryHeader) == "1"
	return answered, nil
}

// Only an authentication verdict can end a stored pairing. A busy backend,
// proxy failure or rate limit is not evidence that the device was revoked.
// then is what a person does next.
func temporaryHTTPFailure(status int, then string) error {
	if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError {
		return fmt.Errorf("deviceclient: backend temporarily unavailable (HTTP %d); %s", status, then)
	}
	return nil
}

// request builds one bounded request against this backend.
func (c *Client) request(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, fmt.Errorf("deviceclient: build a request for %s: %w", path, err)
	}
	// No Origin header, deliberately. This is a client that is not a
	// browser, and the credential routes admit a request that names no
	// origin — one that named a fabricated one would be refused, correctly.
	return logging.TraceHTTPRequest(req, "device-rpc"), nil
}

// decodeBody reads one bounded JSON document.
func decodeBody(body io.Reader, into any) error {
	if err := json.NewDecoder(io.LimitReader(body, maxResponseBytes)).Decode(into); err != nil {
		return fmt.Errorf("deviceclient: read the backend's answer: %w", err)
	}
	return nil
}

// SetDeviceLabel records a successful self-name update through the credential owner.
func (c *Client) SetDeviceLabel(ctx context.Context, label string) error {
	normalized, err := appidentity.NormalizeDeviceName(label)
	if err != nil {
		return err
	}
	if normalized == "" {
		return errors.New("device label is required")
	}
	label = normalized
	ctx, cancel := context.WithTimeout(ctx, profileWriteTimeout)
	defer cancel()
	return c.sessionTransaction(ctx, func(path string, latest *Session) error { latest.Label = label; return writeSession(path, *latest) })
}
