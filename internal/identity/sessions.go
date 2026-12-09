package identity

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/store"

	"github.com/google/uuid"

	"agent-overflow/internal/secret"
)

// LiveConns is the transport's live-connection registry, as this package
// needs it. Declared here rather than imported so internal/transport stays
// free of this package (and therefore of internal/store); the transport
// side satisfies it structurally.
//
// CloseSession force-closes every connection carrying sessionID and
// returns how many it closed. It must not return until those connections
// have stopped their event streams, because "revoked" that has not reached
// a live socket is not revoked (docs/specs/remote-access.md §4).
type LiveConns interface {
	CloseSession(sessionID string) int
}

// Sessions owns admission, credential issuance, renewal, and revocation.
// Paired clients present signed timed claims; the local channel presents the
// current service's boot secret. Both require live session and device rows.
type Sessions struct {
	localMu         sync.Mutex
	localCredential string
	localSessionID  string
	// ownMu serializes the pairing and own-device membership writes. It is
	// taken before the pairing gate's lock (PairingGate.Admit); the whole
	// lock order is stated on pairbootstrap.Book.
	ownMu     sync.Mutex
	store     *store.Store
	backendID string
	now       func() time.Time

	mu sync.RWMutex
	// live is the per-RPC fast path: the in-memory session table the spec
	// calls for. Bounded by the number of real sessions a person's devices
	// hold, plus expired entries until the next sweep.
	live map[string]store.Session
	// generation increments on every revocation. A slow-path read that
	// started before a revocation must not install its now-stale row, and
	// comparing the generation it captured is how it finds out. Without it
	// a Live() miss racing a Revoke() could re-cache a dead session.
	generation uint64
	// keys caches signing-key secrets by id. Bounded by the rows in
	// `signing_keys`, which only this package inserts; a presentation
	// naming an unknown key is refused and caches nothing.
	keys map[string]*secret.Bytes

	// conns is optional. Nil means no transport is attached — a headless
	// boot, a test — and revocation then only has to reach the database and
	// the fast path.
	conns LiveConns

	// proofs is the device-proof replay guard (proofreplay.go). Process
	// local and deliberately not persisted; the file argues both the bound
	// and what a restart costs.
	proofs *proofReplay

	// confirmPermitMu serializes pairing confirmation + enrollment permit
	// publication against permit reads and revocation drops so a newly
	// activated session cannot observe a false negative before publication
	// and a concurrent revocation cannot be overwritten by a late grant.
	// Lock order: confirmPermitMu -> pairingGate -> permitMu.
	confirmPermitMu sync.RWMutex

	// relyingParties resolves every relying party a passkey ceremony may run
	// under right now, from live in-memory network/tailnet state (passkey.go).
	// Stored atomically so /healthz and ceremony begins never contend with
	// SQLite writes or ceremony book operations.
	relyingParties atomic.Pointer[func() []RelyingParty]

	// passkeyMu guards ONLY the in-memory ceremonies and stepUps maps. Never
	// held across database I/O so step-up spends and ceremonies stay fast.
	passkeyMu sync.Mutex
	// ceremonies is the outstanding-challenge book: bounded, expiring, and
	// single-use. The library accepts SessionData replay, so this map is
	// the only thing that makes a challenge answerable once.
	ceremonies map[string]passkeyCeremony
	// stepUps holds proven step-ups waiting to be spent, each bound to the
	// session that proved it. Process-local and short-lived on purpose: a
	// step-up that survived a restart would be standing elevation.
	stepUps map[string]stepUpGrant

	// permitMu guards enrollmentPermits and serializes permit-backed passkey
	// registration commits against concurrent finishes and revocation drops.
	// Separated from passkeyMu so SQLite writes during registration never
	// stall /healthz, ceremonies, or step-up token spends.
	permitMu sync.Mutex
	// enrollmentPermits holds purpose-scoped, single-use passkey registration
	// permits granted to freshly host-confirmed full-access sessions. Never
	// satisfies general //ao:stepup gates.
	enrollmentPermits map[string]passkeyEnrollmentPermit

	// deviceStepUpWriteMu serializes hardware step-up key persistence, removal,
	// and consistent status reads (device row + open enrollment ceremonies) so
	// a delayed Finish can never re-enable a key after RemoveDeviceStepUpKey.
	// Lock order: deviceStepUpWriteMu -> deviceStepUpMu; deviceStepUpWriteMu ->
	// confirmPermitMu -> permitMu.
	deviceStepUpWriteMu sync.Mutex

	// deviceStepUpMu guards in-flight Android hardware step-up enrollment and
	// proof ceremonies independently of passkeyMu and permitMu. Never held
	// across SQLite writes.
	deviceStepUpMu         sync.Mutex
	deviceStepUpCeremonies map[string]deviceStepUpCeremony

	// releasedTo is the OnLinksReleased function.
	releasedTo atomic.Pointer[func(threadIDs []string)]

	// gate is the SetPairingGate gate; nil admits every link.
	gate atomic.Pointer[PairingGate]

	// refusalAuditMu bounds RecordRefusal writes separately for
	// unauthenticated (sessionID == "") and session-attributed (sessionID != "")
	// refusals so unauthenticated floods never starve attributed refusals or
	// contend with SQLite application writes.
	refusalAuditMu         sync.Mutex
	refusalAuditUnauth     refusalAuditBucket
	refusalAuditAttributed refusalAuditBucket

	// onBeforeLiveCacheInstall is an optional test-only barrier invoked in
	// Live() after reading a live row from SQLite and before acquiring s.mu
	// to populate s.live. Always nil in production.
	onBeforeLiveCacheInstall atomic.Pointer[func()]
}

type refusalAuditBucket struct {
	windowStart int64
	globalCount int
	peers       map[string]int
}

// PairingGate decides whether a pairing link may move forward, for a link
// whose standing another owner decides (a computer pairing window's
// invitation, internal/pairbootstrap). Admit runs write unless the gate
// refuses linkID, holding the gate from its check until write returns, so a
// retirement of the link either waits for write or comes first and is
// refused by it. bootstrap is the link's mark (store.PairingLink.Bootstrap):
// a marked link is admitted only while a live window holds it. A refusal
// answers ErrPairingRefused and runs nothing. write must not take
// Sessions.ownMu, which the caller already holds.
type PairingGate interface {
	Admit(linkID string, bootstrap bool, write func() error) error
}

// SetPairingGate sets the gate every redemption's spend and every owner
// confirmation run inside. Set once at boot, before anything serves.
func (s *Sessions) SetPairingGate(gate PairingGate) {
	s.gate.Store(&gate)
}

// admitPairing runs write inside the pairing gate for linkID. Without a gate
// a marked link is refused, since no window can hold it. The caller holds
// ownMu.
func (s *Sessions) admitPairing(linkID string, bootstrap bool, write func() error) error {
	gate := s.gate.Load()
	if gate == nil {
		if bootstrap {
			return ErrPairingRefused
		}
		return write()
	}
	return (*gate).Admit(linkID, bootstrap, write)
}

// liveSweepThreshold is when the fast path drops expired entries. Below it
// the map is small enough that scanning would cost more than the rows do.
const liveSweepThreshold = 64

// NewSessions builds the core over a store. backendID comes from
// store.Identity and is captured once: it is mixed into every MAC, so a
// database restored under a new backend identity refuses the sessions it
// imported, and re-pairing — which is the recovery the spec already
// states — is what fixes it.
func NewSessions(st *store.Store, backendID string) (*Sessions, error) {
	if st == nil {
		return nil, errors.New("identity: a store is required")
	}
	if backendID == "" {
		return nil, errors.New("identity: a backend id is required")
	}
	return &Sessions{
		store:                  st,
		backendID:              backendID,
		now:                    time.Now,
		live:                   make(map[string]store.Session),
		keys:                   make(map[string]*secret.Bytes),
		proofs:                 newProofReplay(),
		ceremonies:             make(map[string]passkeyCeremony),
		stepUps:                make(map[string]stepUpGrant),
		enrollmentPermits:      make(map[string]passkeyEnrollmentPermit),
		deviceStepUpCeremonies: make(map[string]deviceStepUpCeremony),
	}, nil
}

// OnLinksReleased sets the function every session end hands the threads
// whose spawn links it released: a paired computer's owned spawns, which
// the end of their device's last session here made standalone in its own
// write (store.endSessionsTx). It is called after that write, outside every
// lock of the session core, and only with a non-empty list. Set once at
// boot, before anything serves; nil clears it.
func (s *Sessions) OnLinksReleased(fn func(threadIDs []string)) {
	if fn == nil {
		s.releasedTo.Store(nil)
		return
	}
	s.releasedTo.Store(&fn)
}

// linksReleased hands threadIDs to the OnLinksReleased function. Every call
// of a store write that ends sessions passes what it released here
// (internal/treecheck's NoCallerDropsTheThreadsASessionEndReleased).
func (s *Sessions) linksReleased(threadIDs []string) {
	if len(threadIDs) == 0 {
		return
	}
	if fn := s.releasedTo.Load(); fn != nil {
		(*fn)(threadIDs)
	}
}

// AttachConns wires the live-connection registry. Called once during boot,
// after the transport server exists. A revocation before this point still
// closes nothing, which is correct: there is nothing open.
func (s *Sessions) AttachConns(conns LiveConns) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns = conns
}

// EnsureSigningKey returns the active signing key, minting one on first
// boot. Idempotent and safe against a concurrent minter: the loser's
// insert is ignored and both re-read the same active key, since "active"
// is a deterministic ordering rather than a flag someone sets.
func (s *Sessions) EnsureSigningKey() (store.SigningKey, error) {
	key, err := s.store.ActiveSigningKey()
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.SigningKey{}, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return store.SigningKey{}, fmt.Errorf("identity: mint signing key: %w", err)
	}
	digest := sha256.Sum256(raw)
	minted := store.SigningKey{
		ID:        encodeKeyID(digest[:claimsKeyIDLen]),
		Secret:    secret.Adopt(raw),
		CreatedAt: s.now().UnixMilli(),
	}
	if err := s.store.InsertSigningKey(minted); err != nil {
		return store.SigningKey{}, err
	}
	return s.store.ActiveSigningKey()
}

// MintRequest describes a session to issue.
type MintRequest struct {
	UserID       string
	BindingClass BindingClass
	Scopes       []Scope
	// TTL bounds the session. Required: a credential with no expiry is one
	// nothing but an explicit revocation can ever end, and this is the
	// short-lived half of the access-token/refresh pair (§4).
	TTL time.Duration
	// AwaitConfirmation builds the session UNACTIVATED: the row and the
	// credential both exist, and neither admits anything until Confirm
	// stamps `sessions.activated_at`.
	//
	// Set only by pairing redemption, which writes the row together with
	// the link naming it (store.CompletePairingRedemption). The credential is handed to the new device immediately so it can
	// simply keep trying while the owner checks the verification number,
	// rather than holding a second secret to poll with — the confirmation
	// gate lives on the row, where one predicate covers every presentation
	// path.
	AwaitConfirmation bool
}

// newSession builds the session row req describes on deviceID, for the
// transaction that writes it together with its device (newDeviceSession).
// The session id is minted here rather than by the store because the same
// id is signed into the claims; two independent mints could not agree.
func (s *Sessions) newSession(req MintRequest, deviceID string) (store.Session, error) {
	if !req.BindingClass.Valid() {
		return store.Session{}, fmt.Errorf("identity: %q is not a declared binding class", string(req.BindingClass))
	}
	if req.BindingClass == BindingLoopbackOnly {
		return store.Session{}, fmt.Errorf("identity: local credentials require EnsureLocalChannelSession")
	}
	if req.TTL <= 0 {
		return store.Session{}, fmt.Errorf("identity: session ttl %s is not positive", req.TTL)
	}
	scopes, err := ValidateScopes(req.Scopes)
	if err != nil {
		return store.Session{}, err
	}
	key, err := s.EnsureSigningKey()
	if err != nil {
		return store.Session{}, err
	}
	now := s.now().UnixMilli()
	activatedAt := now
	if req.AwaitConfirmation {
		activatedAt = 0
	}
	s.rememberKey(key)
	return store.Session{
		ID:           uuid.NewString(),
		UserID:       req.UserID,
		DeviceID:     deviceID,
		BindingClass: string(req.BindingClass),
		Scopes:       scopes,
		SigningKeyID: key.ID,
		CreatedAt:    now,
		ExpiresAt:    now + req.TTL.Milliseconds(),
		ActivatedAt:  activatedAt,
	}, nil
}

func (s *Sessions) auditMinted(session store.Session) {
	s.audit(store.AuthAuditEntry{
		Event: string(AuditSessionMinted), Outcome: store.AuthAuditOutcomeAllowed,
		UserID: session.UserID, DeviceID: session.DeviceID, SessionID: session.ID,
		Detail: session.BindingClass,
	})
}

// Verify checks a presented credential and returns the session it admits.
//
// The order is the contract:
//
//  1. Something was presented.
//  2. It parses.
//  3. It names a signing key this backend holds.
//  4. Its MAC verifies under that key.
//  5. ONLY THEN its time window is judged.
//  6. The session row is live.
//
// Steps 4 and 5 cannot be swapped by accident: withinWindow is a method on
// verifiedClaims, and the only way to hold one is to have passed step 4.
//
// This is the per-PRESENTATION path — an HTTP request, a WebSocket
// upgrade, a ticket redemption. The per-RPC path is Live, which re-reads
// liveness without re-verifying a MAC.
func (s *Sessions) Verify(credential string) (store.Session, Reason) {
	if strings.HasPrefix(credential, localCredentialPrefix) {
		return s.verifyLocal(credential)
	}
	if credential == "" {
		return store.Session{}, ReasonMissingProof
	}
	claims, payload, mac, reason := parseClaims(credential)
	if reason.Refused() {
		return store.Session{}, reason
	}
	keySecret, err := s.signingSecret(claims.KeyID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Session{}, ReasonKeyMismatch
		}
		log.Printf("identity: read signing key %s: %v", claims.KeyID, err)
		return store.Session{}, ReasonTemporarilyUnavailable
	}
	want := claimsMAC(payload[:], keySecret.Reveal(), s.backendID)
	if !hmac.Equal(mac[:], want[:]) {
		return store.Session{}, ReasonInvalidSignature
	}
	verified := verifiedClaims{claims: claims}
	if reason := verified.withinWindow(s.now().UnixMilli()); reason.Refused() {
		return store.Session{}, reason
	}
	session, refusal := s.Live(verified.claims.SessionID)
	if !refusal.Refused() && session.BindingClass == string(BindingLoopbackOnly) {
		return store.Session{}, ReasonInvalidSignature
	}
	return session, refusal
}

// Live answers the per-RPC question: does this session id still admit a
// call, right now?
//
// The fast path is one read-locked map lookup and an integer comparison —
// no allocation, no signature work, no database round trip. A miss falls
// through to the row, which is what makes a restart or an eviction correct
// rather than merely fast.
//
// Nothing here reads state captured when a connection was upgraded. That
// is the point: a revocation must reach a connection that is already open,
// and it can only do so if every call re-asks.
//
// # The conjunction, and why it costs nothing per call
//
// A session is live only while its own row AND its device's row are both
// unrevoked (docs/specs/remote-access.md §2, "Revocation is absolute").
// Both halves are answered from ONE row: `sessionSelect` joins the device
// and `store.Session.Live` folds its revocation stamp in, so the fast path
// gained a second integer comparison and no second lookup, no second round
// trip, and no device cache to keep coherent.
//
// The entry a hit reads carries the device stamp as it stood when the
// entry was installed, and three things keep that from going stale:
//
//   - a device revocation sweeps every un-revoked session the device holds
//     and forgets each one, so no entry for it survives (RevokeDevice);
//   - a device revocation moves the generation UNCONDITIONALLY, so a slow
//     path already in flight — one that read the rows before the
//     revocation committed and would install a stamp of zero — declines to
//     install;
//   - a session row that appears after the sweep has no entry at all, so
//     its first consult is a slow path, and the row it reads carries the
//     revocation.
//
// That last case is the one the incident turned on. A device-liveness bit
// resolved separately, or a set of revoked device ids consulted per call,
// would both have to answer it with extra state; joining the stamp onto
// the row answers it with the read that was already happening.
func (s *Sessions) Live(sessionID string) (store.Session, Reason) {
	if sessionID == "" {
		return store.Session{}, ReasonUnknownSession
	}
	now := s.now().UnixMilli()

	s.mu.RLock()
	cached, hit := s.live[sessionID]
	generation := s.generation
	s.mu.RUnlock()
	if hit {
		if cached.Live(now) {
			return cached, ReasonNone
		}
		// Expired in place. Drop it and fall through to the row, which may
		// have been extended. Deliberately NOT forget(): nothing about the
		// row changed, so a slow path in flight elsewhere holds a copy at
		// least as current as this one, and moving the generation would
		// only make it throw that copy away.
		s.dropExpired(sessionID, cached.ExpiresAt)
	}

	session, reason := s.confirmedSession(sessionID, now)
	if reason.Refused() {
		return store.Session{}, reason
	}
	if session.Expired(now) {
		return store.Session{}, ReasonExpiredSession
	}

	if hook := s.onBeforeLiveCacheInstall.Load(); hook != nil {
		(*hook)()
	}

	s.mu.Lock()
	// Only cache what was still current for the whole read. A revocation
	// that landed while this read was in flight moved the generation, and
	// installing the row we fetched before it would resurrect a dead
	// session in the fast path.
	if s.generation == generation {
		if len(s.live) >= liveSweepThreshold {
			s.sweepExpiredLocked(now)
		}
		s.live[sessionID] = session
	}
	s.mu.Unlock()
	return session, ReasonNone
}

// confirmedSession checks durable admission state, independently of the access
// window. Refresh has already checked its own longer-lived secret; Live must
// additionally check access expiry before admitting a request or caching a row.
func (s *Sessions) confirmedSession(sessionID string, now int64) (store.Session, Reason) {
	session, err := s.store.GetSession(sessionID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Session{}, ReasonUnknownSession
	}
	if err != nil {
		log.Printf("identity: read session %s: %v", sessionID, err)
		return store.Session{}, ReasonTemporarilyUnavailable
	}
	if session.RevokedAt != 0 {
		return store.Session{}, ReasonRevokedSession
	}
	// Before expiry and before the confirmation gate: a revoked device is
	// the most specific true thing about this credential, and it is the one
	// with a different remedy (restore the device, then redeem a fresh
	// link) than either of them.
	if session.DeviceRevokedAt != 0 {
		return store.Session{}, ReasonRevokedDevice
	}
	// Checked after expiry on purpose: a pairing whose window lapsed
	// before anyone confirmed it needs a fresh link, which is what
	// "expired" says. Only a session still inside its window has a
	// confirmation worth waiting for.
	if session.AwaitingConfirmation() {
		if session.Expired(now) {
			return store.Session{}, ReasonExpiredSession
		}
		return store.Session{}, ReasonPendingConfirmation
	}

	return session, ReasonNone
}

// Now is the session core's clock, in Unix milliseconds.
//
// Exported so a surface that presents session and pairing rows reads the
// SAME clock the core writes them with: two clocks would let a list say
// "expired" about a row the core would still admit, and would leave a test
// that moves time moving only half the answer.
func (s *Sessions) Now() int64 { return s.now().UnixMilli() }

// RevokeSession ends one session everywhere, in the order that makes
// revocation real:
//
//  1. the database row, so every later read — including one already in
//     flight — sees it dead;
//  2. the in-memory fast path, at the same instant;
//  3. the live connections carrying it, synchronously.
//
// Reversing 1 and 2 would let a concurrent Live() re-populate the fast
// path from a row that had not been written yet. Doing 3 first would close
// a socket that could immediately reconnect on a credential still valid.
//
// Reports whether the session moved. A second revocation reports false and
// still closes connections, because a connection surviving a first
// revocation is exactly the case worth closing again.
func (s *Sessions) RevokeSession(sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	moved, released, err := s.store.RevokeSession(sessionID, s.now().UnixMilli())
	if err != nil {
		return false, err
	}
	s.sessionRevoked(sessionID, moved, released)
	return moved, nil
}

// sessionRevoked is the runtime half of a revocation the store committed:
// the fast path, the sockets, the released spawn links and the audit row.
func (s *Sessions) sessionRevoked(sessionID string, moved bool, released []string) {
	s.forget(sessionID)
	s.dropPasskeyEnrollmentPermit(sessionID)
	closed := s.closeConns(sessionID)
	s.linksReleased(released)
	if moved {
		s.audit(store.AuthAuditEntry{
			Event: string(AuditSessionRevoked), Outcome: store.AuthAuditOutcomeAllowed,
			SessionID: sessionID, Detail: fmt.Sprintf("closed %d connections", closed),
		})
	}
}

// DeviceRevocation is what one RevokeDevice did, for a surface that has to
// report it honestly: "revoked, 2 sessions ended, 1 connection closed" and
// "already revoked, nothing was live" are different answers and a person
// acting on a lost device needs to be told which one they got.
type DeviceRevocation struct {
	// DeviceMoved is false when the device row was already revoked, or
	// names no row at all.
	DeviceMoved bool
	// SessionsEnded is how many un-revoked sessions this call swept.
	SessionsEnded int
	// ConnectionsClosed is how many live sockets it force-closed.
	ConnectionsClosed int
	// OwnRetired reports whether an active own-device membership was retired
	// atomically with this device revocation.
	OwnRetired bool
}

// RevokeDevice ends a device and every session it holds. The store writes
// both in one transaction and hands back the sessions that moved, so this
// cannot leave a revoked device holding a live credential.
//
// The three steps are RevokeSession's three, for the same reasons: rows,
// then fast path, then sockets. Two rules are specific to devices:
//
//   - **Re-revoking re-sweeps.** The store no longer returns early on an
//     already-revoked device, so a session that appeared after an earlier
//     sweep is ended by the next revoke rather than being unreachable
//     through this surface forever (incident 2026-08-31).
//   - **The generation moves even when nothing was swept.** It is the
//     device row that changed, and a Live() slow path already in flight may
//     be holding a joined row whose device stamp is now stale. Moving the
//     generation is what makes that read decline to install it. Bumping
//     only per swept session — which is what a loop over `forget` does —
//     would leave exactly the zero-session case, the straggler case,
//     unguarded.
func (s *Sessions) RevokeDevice(deviceID string) (DeviceRevocation, error) {
	if deviceID == "" {
		return DeviceRevocation{}, nil
	}
	revoked, err := s.store.RevokeDevice(deviceID, s.now().UnixMilli())
	if err != nil {
		return DeviceRevocation{}, err
	}
	return s.finishDeviceRevocation(deviceID, revoked), nil
}

// RevokeDeviceAndRetireOwn atomically retires any active own-device membership
// for deviceID and revokes the device and its sessions in ONE store
// transaction, then invalidates caches, drops permits, closes live sockets,
// releases spawn links, and records the audit row.
func (s *Sessions) RevokeDeviceAndRetireOwn(deviceID string) (DeviceRevocation, error) {
	if deviceID == "" {
		return DeviceRevocation{}, nil
	}
	s.ownMu.Lock()
	revoked, err := s.store.RevokeDeviceWithOwn(deviceID, s.now().UnixMilli(), s.backendID)
	if err == nil {
		s.forgetAll(revoked.SessionIDs)
	}
	s.ownMu.Unlock()
	if err != nil {
		return DeviceRevocation{}, err
	}
	return s.finishDeviceRevocationAfterForget(deviceID, revoked), nil
}

func (s *Sessions) finishDeviceRevocation(deviceID string, revoked store.DeviceRevocation) DeviceRevocation {
	s.forgetAll(revoked.SessionIDs)
	return s.finishDeviceRevocationAfterForget(deviceID, revoked)
}

func (s *Sessions) finishDeviceRevocationAfterForget(deviceID string, revoked store.DeviceRevocation) DeviceRevocation {
	s.dropPasskeyEnrollmentPermits(revoked.SessionIDs)
	closed := 0
	for _, id := range revoked.SessionIDs {
		closed += s.closeConns(id)
	}
	s.linksReleased(revoked.ReleasedThreads)
	result := DeviceRevocation{
		DeviceMoved:       revoked.DeviceMoved,
		SessionsEnded:     len(revoked.SessionIDs),
		ConnectionsClosed: closed,
		OwnRetired:        revoked.OwnRetired,
	}
	if revoked.DeviceMoved || result.SessionsEnded > 0 || revoked.OwnRetired {
		s.audit(store.AuthAuditEntry{
			Event: string(AuditDeviceRevoked), Outcome: store.AuthAuditOutcomeAllowed,
			DeviceID: deviceID,
			Detail: fmt.Sprintf("device moved: %t, revoked %d sessions, closed %d connections",
				revoked.DeviceMoved, result.SessionsEnded, closed),
		})
	}
	return result
}

// RestoreDevice re-admits a revoked device's key to pairing. Its sessions
// stay revoked — restoring answers "I want that device back" (the refusal
// RedeemPairing gives a revoked key names this call as the remedy), and
// the way back to a credential is still a fresh owner-minted link plus
// the verification number. Reports whether a row moved; restoring a
// device that is not revoked is a no-op, not an error.
func (s *Sessions) RestoreDevice(deviceID string) (bool, error) {
	if deviceID == "" {
		return false, nil
	}
	moved, err := s.store.RestoreDevice(deviceID)
	if err != nil {
		return false, err
	}
	if moved {
		s.audit(store.AuthAuditEntry{
			Event: string(AuditDeviceRestored), Outcome: store.AuthAuditOutcomeAllowed,
			DeviceID: deviceID,
		})
	}
	return moved, nil
}

// ErrDeviceNotRevoked refuses forgetting a device that still holds
// standing. Revoke is what withdraws access; forgetting only removes the
// row a revocation already emptied, so the two are ordered rather than
// alternatives.
var ErrDeviceNotRevoked = errors.New("identity: the device is not revoked")

// ForgetDevice deletes a REVOKED device row and everything the schema
// cascades from it (store.DeleteDevice names the set). Reports whether a
// row was there to delete; forgetting a device that is already gone is a
// no-op, not an error, so a double click on the surface answers the same
// thing twice.
//
// It refuses an un-revoked device. Revoking is what ENDS access, and it
// is the step that closes live sockets and drops the device's persisted
// UI state; deleting the row first would remove the only handle the
// person has on a device that still holds credentials. Revoke, then
// forget.
//
// The device's key becomes free to enroll again, which is intended and
// is the whole difference from RestoreDevice: restoring says "that is
// still my device", forgetting says "that device is no longer anything
// to me". Either way the way back to a credential is an owner-minted
// link and the verification number, so a re-enrollment is still one the
// owner confirms.
//
// The audit rows naming the device STAY. They are the record of what
// this backend admitted and withdrew, and the row being gone is exactly
// when that record matters.
func (s *Sessions) ForgetDevice(deviceID string) (bool, error) {
	if deviceID == "" {
		return false, nil
	}
	device, err := s.store.GetDevice(deviceID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("identity: forget device: %w", err)
	}
	if device.RevokedAt == 0 {
		return false, ErrDeviceNotRevoked
	}
	forgotten, released, err := s.store.DeleteDevice(deviceID)
	if err != nil {
		return false, err
	}
	s.linksReleased(released)
	if forgotten {
		s.audit(store.AuthAuditEntry{
			Event: string(AuditDeviceForgotten), Outcome: store.AuthAuditOutcomeAllowed,
			DeviceID: deviceID,
			Detail:   fmt.Sprintf("label: %s, class: %s", device.Label, device.Class),
		})
	}
	return forgotten, nil
}

const (
	refusalAuditWindow       = time.Minute
	refusalAuditPerPeerBurst = 5
	refusalAuditGlobalBurst  = 20
)

// allowRefusalAudit reports whether a refusal audit entry for peer is within
// the per-peer and global rate caps for its bucket (unauthenticated vs
// session-attributed) in the current window.
func (s *Sessions) allowRefusalAudit(peer, sessionID string) bool {
	peerKey := peer
	if host, _, err := net.SplitHostPort(peer); err == nil && host != "" {
		peerKey = host
	}
	now := s.now().UnixMilli()
	s.refusalAuditMu.Lock()
	defer s.refusalAuditMu.Unlock()
	bucket := &s.refusalAuditUnauth
	if sessionID != "" {
		bucket = &s.refusalAuditAttributed
	}
	if bucket.windowStart == 0 || now-bucket.windowStart >= refusalAuditWindow.Milliseconds() {
		bucket.windowStart = now
		bucket.globalCount = 0
		bucket.peers = nil
	}
	if bucket.globalCount >= refusalAuditGlobalBurst {
		return false
	}
	if bucket.peers == nil {
		bucket.peers = make(map[string]int)
	}
	if bucket.peers[peerKey] >= refusalAuditPerPeerBurst {
		return false
	}
	bucket.peers[peerKey]++
	bucket.globalCount++
	return true
}

// RecordRefusal writes one refused presentation to the credential log.
// Kept separate from Verify so the caller — which knows the peer address
// and the surface that was reached — supplies the attribution this package
// cannot see. Expected confirmation polling (ReasonPendingConfirmation) and
// transient storage unavailability are never audited as security refusals,
// and bursts are bounded per peer and globally (separately for
// unauthenticated vs session-attributed refusals) so unauthenticated floods
// cannot starve attributed refusals or contend with SQLite writes.
func (s *Sessions) RecordRefusal(reason Reason, peer, sessionID string) {
	if !reason.Refused() || reason == ReasonPendingConfirmation || reason == ReasonTemporarilyUnavailable {
		return
	}
	if !s.allowRefusalAudit(peer, sessionID) {
		return
	}
	s.audit(store.AuthAuditEntry{
		Event: string(AuditVerificationRefused), Outcome: store.AuthAuditOutcomeRefused,
		Reason: reason.Code(), Peer: peer, SessionID: sessionID,
	})
}

// forget drops one session from the fast path and moves the generation, so
// a slow-path read already in flight declines to install what it fetched.
// dropExpired removes a fast-path entry that expired in place, leaving
// the generation alone. Guarded on the expiry it saw, so an entry a
// concurrent renewal already replaced with a later one survives.
func (s *Sessions) dropExpired(sessionID string, expiresAt int64) {
	s.mu.Lock()
	if cached, ok := s.live[sessionID]; ok && cached.ExpiresAt == expiresAt {
		delete(s.live, sessionID)
	}
	s.mu.Unlock()
}

func (s *Sessions) forget(sessionID string) {
	s.mu.Lock()
	delete(s.live, sessionID)
	s.generation++
	s.mu.Unlock()
}

// forgetAll drops a set of sessions in ONE lock hold and moves the
// generation ONCE — including for an empty set, which is the case that
// matters. A device revocation with nothing to sweep still invalidates
// every slow-path read in flight, because what changed is the device row
// those reads joined.
func (s *Sessions) forgetAll(sessionIDs []string) {
	s.mu.Lock()
	for _, id := range sessionIDs {
		delete(s.live, id)
	}
	s.generation++
	s.mu.Unlock()
}

// closeConns force-closes the live connections for a session. Reads the
// registry under the lock and calls it outside, so a teardown that blocks
// on a connection cannot stall an unrelated verification.
func (s *Sessions) closeConns(sessionID string) int {
	s.mu.RLock()
	conns := s.conns
	s.mu.RUnlock()
	if conns == nil {
		return 0
	}
	return conns.CloseSession(sessionID)
}

// sweepExpiredLocked drops entries whose window has passed. Called only
// when the map has grown past liveSweepThreshold, so the ordinary case
// pays nothing for it.
func (s *Sessions) sweepExpiredLocked(now int64) {
	for id, session := range s.live {
		if !session.Live(now) {
			delete(s.live, id)
		}
	}
}

// signingSecret resolves a key id to its bytes, caching the read. A
// presentation naming a key this backend does not hold returns
// store.ErrNotFound and caches nothing, so an unknown id cannot grow the map.
func (s *Sessions) signingSecret(keyID string) (*secret.Bytes, error) {
	s.mu.RLock()
	cached, hit := s.keys[keyID]
	s.mu.RUnlock()
	if hit {
		return cached, nil
	}
	key, err := s.store.SigningKeyByID(keyID)
	if err != nil {
		return nil, err
	}
	s.rememberKey(key)
	return key.Secret, nil
}

func (s *Sessions) rememberKey(key store.SigningKey) {
	s.mu.Lock()
	s.keys[key.ID] = key.Secret
	s.mu.Unlock()
}

// audit appends a credential event, logging rather than returning a
// failure. A log write that fails must not turn a successful revocation
// into a reported error: the revocation already happened, and telling the
// caller it did not would invite a retry that finds nothing to do.
func (s *Sessions) audit(entry store.AuthAuditEntry) {
	if _, err := s.store.AppendAuthAudit(entry); err != nil {
		log.Printf("identity: append auth audit (%s): %v", entry.Event, err)
	}
}
