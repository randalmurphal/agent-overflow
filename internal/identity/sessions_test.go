package identity

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
)

func TestMintThenVerifyAdmitsTheSession(t *testing.T) {
	sessions, _, _, owner, device := newFixture(t)
	minted, credential := mustMint(t, sessions, owner, device, time.Hour)

	got, reason := sessions.Verify(credential)
	if reason.Refused() {
		t.Fatalf("Verify refused a credential it just minted: %s", reason)
	}
	if got.ID != minted.ID || got.UserID != owner.ID || got.DeviceID != device.ID {
		t.Fatalf("Verify returned the wrong session: %+v", got)
	}
	if got.BindingClass != string(BindingDeviceBound) {
		t.Fatalf("binding class = %q", got.BindingClass)
	}
	if len(got.Scopes) != 2 {
		t.Fatalf("scopes = %v", got.Scopes)
	}
}

func TestASessionRefusesAnUndeclaredGrant(t *testing.T) {
	sessions, _, _, owner, device := newFixture(t)
	if _, _, err := mintOn(sessions, device, MintRequest{
		UserID:       owner.ID,
		BindingClass: BindingDeviceBound,
		Scopes:       []Scope{"threads:reed"},
		TTL:          time.Hour,
	}); err == nil {
		t.Fatal("a session accepted a scope that is not declared")
	}
	if _, _, err := mintOn(sessions, device, MintRequest{
		UserID:       owner.ID,
		BindingClass: "sort-of-bound", TTL: time.Hour,
	}); err == nil {
		t.Fatal("a session accepted an undeclared binding class")
	}
	if _, _, err := mintOn(sessions, device, MintRequest{
		UserID:       owner.ID,
		BindingClass: BindingDeviceBound, TTL: 0,
	}); err == nil {
		t.Fatal("a session accepted no expiry")
	}
}

func TestVerifyRefusalsAreTypedAndSpecific(t *testing.T) {
	sessions, _, c, owner, device := newFixture(t)
	_, credential := mustMint(t, sessions, owner, device, time.Hour)

	if _, reason := sessions.Verify(""); reason != ReasonMissingProof {
		t.Fatalf("empty credential = %s, want missing_proof", reason)
	}
	if _, reason := sessions.Verify("not a credential"); reason != ReasonMalformedProof {
		t.Fatalf("garbage credential = %s, want malformed_proof", reason)
	}

	// A key this backend does not hold: well-formed, signed by someone,
	// simply not ours.
	foreign, err := signClaims(Claims{
		KeyID: "ffffffffffffffff", SessionID: "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
		IssuedAt: c.now().UnixMilli(), ExpiresAt: c.now().UnixMilli() + 1000,
	}, []byte("someone else's secret"), testBackendID)
	if err != nil {
		t.Fatalf("signClaims: %v", err)
	}
	if _, reason := sessions.Verify(foreign); reason != ReasonKeyMismatch {
		t.Fatalf("unknown signing key = %s, want key_mismatch", reason)
	}

	if _, reason := sessions.Verify(flipMACBit(credential)); reason != ReasonInvalidSignature {
		t.Fatalf("altered mac = %s, want invalid_signature", reason)
	}

	// A verified credential whose session row was revoked.
	revoked, revokedCredential := mustMint(t, sessions, owner, device, time.Hour)
	if _, err := sessions.RevokeSession(revoked.ID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if _, reason := sessions.Verify(revokedCredential); reason != ReasonRevokedSession {
		t.Fatalf("revoked session = %s, want revoked_session", reason)
	}

	// A verified credential whose session row was never written. Signed
	// with this backend's real key, so only the row half can refuse it.
	key, err := sessions.EnsureSigningKey()
	if err != nil {
		t.Fatalf("EnsureSigningKey: %v", err)
	}
	orphan, err := signClaims(Claims{
		KeyID: key.ID, SessionID: "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
		IssuedAt: c.now().UnixMilli(), ExpiresAt: c.now().UnixMilli() + 1000,
	}, key.Secret.Reveal(), testBackendID)
	if err != nil {
		t.Fatalf("signClaims: %v", err)
	}
	if _, reason := sessions.Verify(orphan); reason != ReasonUnknownSession {
		t.Fatalf("session with no row = %s, want unknown_session", reason)
	}

	// Expiry, from the claims' own window.
	_, shortLived := mustMint(t, sessions, owner, device, time.Minute)
	c.advance(2 * time.Minute)
	if _, reason := sessions.Verify(shortLived); reason != ReasonExpiredSession {
		t.Fatalf("expired credential = %s, want expired_session", reason)
	}
}

// TestSignatureIsCheckedBeforeTheTimeWindow is the ordering the spec
// requires: a proof that does not verify must never come back as a clock
// problem, because "check your date and time" is the wrong instruction for
// a credential that was not signed by this backend.
//
// The fixture is a credential that is BOTH future-dated and unsigned-by-us,
// so the two checks disagree about what to say and only the order decides.
func TestSignatureIsCheckedBeforeTheTimeWindow(t *testing.T) {
	sessions, _, c, owner, device := newFixture(t)
	key, err := sessions.EnsureSigningKey()
	if err != nil {
		t.Fatalf("EnsureSigningKey: %v", err)
	}
	session, _ := mustMint(t, sessions, owner, device, time.Hour)

	future := c.now().UnixMilli() + maxFutureSkewMillis + time.Hour.Milliseconds()
	futureClaims := Claims{
		KeyID: key.ID, SessionID: session.ID,
		IssuedAt: future, ExpiresAt: future + time.Hour.Milliseconds(),
	}

	// Signed properly, it is a clock problem and says so.
	signed, err := signClaims(futureClaims, key.Secret.Reveal(), testBackendID)
	if err != nil {
		t.Fatalf("signClaims: %v", err)
	}
	if _, reason := sessions.Verify(signed); reason != ReasonOutsideTimeWindow {
		t.Fatalf("future-dated credential = %s, want outside_time_window", reason)
	}

	// The same claims with a mac that does not verify must report the
	// signature, not the clock.
	if _, reason := sessions.Verify(flipMACBit(signed)); reason != ReasonInvalidSignature {
		t.Fatalf("future-dated credential with a bad mac = %s, want invalid_signature", reason)
	}

	// And the same claims signed by a key we do not hold reports the key,
	// not the clock either.
	foreign, err := signClaims(
		Claims{KeyID: "ffffffffffffffff", SessionID: session.ID, IssuedAt: future, ExpiresAt: future + 1000},
		key.Secret.Reveal(), testBackendID)
	if err != nil {
		t.Fatalf("signClaims: %v", err)
	}
	if _, reason := sessions.Verify(foreign); reason != ReasonKeyMismatch {
		t.Fatalf("future-dated credential under an unknown key = %s, want key_mismatch", reason)
	}
}

// flipMACBit alters one bit of a credential's mac while leaving the
// payload — and therefore the claims — exactly as they were.
func flipMACBit(credential string) string {
	parts := strings.Split(credential, ".")
	mac := []byte(parts[2])
	switch mac[0] {
	case 'A':
		mac[0] = 'B'
	default:
		mac[0] = 'A'
	}
	return parts[0] + "." + parts[1] + "." + string(mac)
}

// TestLiveIsTheAuthorityForEveryCall — nothing may authorize from state
// captured when a connection was established, so the per-call answer has
// to change the instant the row does. The fixture attaches no connection
// registry, as on a headless boot: revocation must reach the row and the
// fast path without one.
func TestLiveIsTheAuthorityForEveryCall(t *testing.T) {
	sessions, _, c, owner, device := newFixture(t)
	session, credential := mustMint(t, sessions, owner, device, time.Hour)

	// Warm the fast path the way a presentation would.
	if _, reason := sessions.Verify(credential); reason.Refused() {
		t.Fatalf("Verify: %s", reason)
	}
	if _, reason := sessions.Live(session.ID); reason.Refused() {
		t.Fatalf("Live on a warm session: %s", reason)
	}
	if got := sessions.cachedCount(); got != 1 {
		t.Fatalf("fast path holds %d entries, want 1", got)
	}

	if _, err := sessions.RevokeSession(session.ID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if got := sessions.cachedCount(); got != 0 {
		t.Fatalf("fast path still holds %d entries after a revoke", got)
	}
	if _, reason := sessions.Live(session.ID); reason != ReasonRevokedSession {
		t.Fatalf("Live after revoke = %s, want revoked_session", reason)
	}
	if _, reason := sessions.Verify(credential); reason != ReasonRevokedSession {
		t.Fatalf("Verify after revoke = %s, want revoked_session", reason)
	}

	// A row whose expiry passed answers from the row, even though the
	// claims are not consulted on this path.
	fresh, _ := mustMint(t, sessions, owner, device, time.Minute)
	if _, reason := sessions.Live(fresh.ID); reason.Refused() {
		t.Fatalf("Live on a fresh session: %s", reason)
	}
	c.advance(2 * time.Minute)
	if _, reason := sessions.Live(fresh.ID); reason != ReasonExpiredSession {
		t.Fatalf("Live past expiry = %s, want expired_session", reason)
	}
	if _, reason := sessions.Live(""); reason != ReasonUnknownSession {
		t.Fatalf("Live on an empty id = %s, want unknown_session", reason)
	}
	if _, reason := sessions.Live("6ba7b810-9dad-11d1-80b4-00c04fd430c8"); reason != ReasonUnknownSession {
		t.Fatalf("Live on an unknown id = %s, want unknown_session", reason)
	}
}

// TestRevokeUnderConcurrentLiveNeverResurrects — a Live() miss that reads
// the row just before a revocation lands must not install what it read.
// The generation counter is the mechanism; this barrier proves it deterministically
// for both session-level and device-level revocation.
func TestRevokeUnderConcurrentLiveNeverResurrects(t *testing.T) {
	cases := []struct {
		name   string
		revoke func(t *testing.T, sessions *Sessions, session store.Session)
	}{
		{
			name: "RevokeSession",
			revoke: func(t *testing.T, sessions *Sessions, session store.Session) {
				t.Helper()
				if _, err := sessions.RevokeSession(session.ID); err != nil {
					t.Fatalf("RevokeSession: %v", err)
				}
			},
		},
		{
			name: "RevokeDevice",
			revoke: func(t *testing.T, sessions *Sessions, session store.Session) {
				t.Helper()
				if _, err := sessions.RevokeDevice(session.DeviceID); err != nil {
					t.Fatalf("RevokeDevice: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessions, _, _, owner, device := newFixture(t)
			session, _ := mustMint(t, sessions, owner, device, time.Hour)

			// Start with a cold cache so Live() falls through to SQLite, reads the
			// live row, and pauses right before installing into s.live.
			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			var once sync.Once
			hook := func() {
				once.Do(func() {
					close(entered)
					<-release
				})
			}
			sessions.onBeforeLiveCacheInstall.Store(&hook)
			defer sessions.onBeforeLiveCacheInstall.Store(nil)
			defer unblock()

			done := make(chan Reason, 1)
			go func() {
				_, reason := sessions.Live(session.ID)
				done <- reason
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for Live() to reach cache-install barrier")
			}
			tc.revoke(t, sessions, session)
			unblock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for Live() to finish after barrier release")
			}

			if got := sessions.cachedCount(); got != 0 {
				t.Fatalf("fast path holds %d entries after %s", got, tc.name)
			}
			if _, reason := sessions.Live(session.ID); reason != ReasonRevokedSession {
				t.Fatalf("Live after %s = %s, want revoked_session", tc.name, reason)
			}
		})
	}
}

// TestRevokeDeviceEndsEverySessionItHeld — revoking the device is the
// user-facing action ("this laptop is gone"), and it has to reach every
// credential that device holds, not just the one in front of someone.
func TestRevokeDeviceEndsEverySessionItHeld(t *testing.T) {
	sessions, st, _, owner, device := newFixture(t)
	first, firstCredential := mustMint(t, sessions, owner, device, time.Hour)
	second, secondCredential := mustMint(t, sessions, owner, device, time.Hour)

	other, err := st.CreateDevice(owner.ID, "Phone", string(DevicePhone), "ios")
	if err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}
	untouched, untouchedCredential := mustMint(t, sessions, owner, other, time.Hour)

	closer := &recordingConns{}
	sessions.AttachConns(closer)

	revoked, err := sessions.RevokeDevice(device.ID)
	if err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	if !revoked.DeviceMoved || revoked.SessionsEnded != 2 || revoked.ConnectionsClosed != 2 {
		t.Fatalf("RevokeDevice returned %+v, want the device, both sessions, 2 connections", revoked)
	}
	for _, credential := range []string{firstCredential, secondCredential} {
		if _, reason := sessions.Verify(credential); reason != ReasonRevokedSession {
			t.Fatalf("a revoked device's credential = %s, want revoked_session", reason)
		}
	}
	if _, reason := sessions.Verify(untouchedCredential); reason.Refused() {
		t.Fatalf("another device's session was caught in the revocation: %s", reason)
	}
	closer.mustHaveClosed(t, first.ID, second.ID)
	if closer.closed(untouched.ID) {
		t.Fatal("another device's connections were closed")
	}

	// "Already revoked, nothing was live" is a different answer, and the
	// surface has to be able to tell it apart.
	again, err := sessions.RevokeDevice(device.ID)
	if err != nil {
		t.Fatalf("second RevokeDevice: %v", err)
	}
	if again.DeviceMoved || again.SessionsEnded != 0 || again.ConnectionsClosed != 0 {
		t.Fatalf("second RevokeDevice = %+v, want nothing", again)
	}
}

// TestRevocationReachesLiveConnectionsSynchronously — a revocation that
// has not reached an open socket is not a revocation. RevokeSession must
// have closed the connections by the time it returns, not scheduled the
// close for later.
func TestRevocationReachesLiveConnectionsSynchronously(t *testing.T) {
	sessions, _, _, owner, device := newFixture(t)
	session, _ := mustMint(t, sessions, owner, device, time.Hour)

	closer := &recordingConns{}
	sessions.AttachConns(closer)

	if _, err := sessions.RevokeSession(session.ID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	closer.mustHaveClosed(t, session.ID)

	// A second revocation still closes: a connection that survived the
	// first one is exactly the case worth closing again.
	closer.reset()
	moved, err := sessions.RevokeSession(session.ID)
	if err != nil {
		t.Fatalf("second RevokeSession: %v", err)
	}
	if moved {
		t.Fatal("a second revocation reported the row as having moved")
	}
	closer.mustHaveClosed(t, session.ID)
}

func TestRefusalsAreRecordedWithPeerAttribution(t *testing.T) {
	sessions, st, _, _, _ := newFixture(t)
	sessions.RecordRefusal(ReasonInvalidSignature, "192.168.1.9:51000", "sess-x")
	// A non-refusal writes nothing: the log is for events, not for every
	// successful call.
	sessions.RecordRefusal(ReasonNone, "192.168.1.9:51000", "sess-x")

	entries, err := st.ListRecentAuthAudit(10)
	if err != nil {
		t.Fatalf("ListRecentAuthAudit: %v", err)
	}
	refusals := 0
	for _, entry := range entries {
		if entry.Event != string(AuditVerificationRefused) {
			continue
		}
		refusals++
		if entry.Reason != ReasonInvalidSignature.Code() {
			t.Fatalf("reason = %q", entry.Reason)
		}
		if entry.Peer != "192.168.1.9:51000" || entry.SessionID != "sess-x" {
			t.Fatalf("attribution missing: %+v", entry)
		}
		if entry.Outcome != store.AuthAuditOutcomeRefused {
			t.Fatalf("outcome = %q", entry.Outcome)
		}
	}
	if refusals != 1 {
		t.Fatalf("%d refusals recorded, want exactly 1", refusals)
	}
}

func TestMintAndRevokeAreAudited(t *testing.T) {
	sessions, st, _, owner, _ := newFixture(t)
	_, tokens := pairedDevice(t, sessions, owner, "thumb-audited")
	if _, err := sessions.RevokeSession(tokens.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	entries, err := st.ListRecentAuthAudit(50)
	if err != nil {
		t.Fatalf("ListRecentAuthAudit: %v", err)
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		seen[entry.Event] = true
	}
	for _, want := range []AuditEvent{AuditSessionMinted, AuditSessionRevoked} {
		if !seen[string(want)] {
			t.Fatalf("no %q entry in the credential log", want)
		}
	}
}

func TestEnsureSigningKeyIsIdempotent(t *testing.T) {
	sessions, _, _, _, _ := newFixture(t)
	first, err := sessions.EnsureSigningKey()
	if err != nil {
		t.Fatalf("EnsureSigningKey: %v", err)
	}
	second, err := sessions.EnsureSigningKey()
	if err != nil {
		t.Fatalf("second EnsureSigningKey: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("signing key moved: %q -> %q", first.ID, second.ID)
	}
	if first.Secret.Len() != 32 {
		t.Fatalf("signing key secret is %d bytes, want 32", first.Secret.Len())
	}
}

// TestFastPathSweepsExpiredEntries — the in-memory table is bounded by
// real sessions, so expired entries must not accumulate behind them.
func TestFastPathSweepsExpiredEntries(t *testing.T) {
	sessions, _, c, owner, device := newFixture(t)
	for range liveSweepThreshold + 4 {
		session, _ := mustMint(t, sessions, owner, device, time.Minute)
		if _, reason := sessions.Live(session.ID); reason.Refused() {
			t.Fatalf("Live: %s", reason)
		}
	}
	before := sessions.cachedCount()
	if before == 0 {
		t.Fatal("nothing was cached")
	}
	c.advance(2 * time.Minute)
	// One more live session past the sweep threshold triggers the sweep,
	// which drops every expired entry it finds.
	fresh, _ := mustMint(t, sessions, owner, device, time.Hour)
	if _, reason := sessions.Live(fresh.ID); reason.Refused() {
		t.Fatalf("Live on a fresh session: %s", reason)
	}
	if got := sessions.cachedCount(); got != 1 {
		t.Fatalf("fast path holds %d entries after the sweep, want only the live one", got)
	}
}

func TestNewSessionsRefusesAnIncompleteWiring(t *testing.T) {
	if _, err := NewSessions(nil, testBackendID); err == nil {
		t.Fatal("NewSessions accepted a nil store")
	}
	st := storetest.Clone(t)
	if _, err := NewSessions(st, ""); err == nil {
		t.Fatal("NewSessions accepted an empty backend id")
	}
}

// recordingConns is a LiveConns that remembers what it was asked to close.
type recordingConns struct {
	mu   sync.Mutex
	sids []string
}

func (r *recordingConns) CloseSession(sessionID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sids = append(r.sids, sessionID)
	return 1
}

func (r *recordingConns) closed(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.sids {
		if id == sessionID {
			return true
		}
	}
	return false
}

func (r *recordingConns) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sids = nil
}

func (r *recordingConns) mustHaveClosed(t *testing.T, want ...string) {
	t.Helper()
	for _, id := range want {
		if !r.closed(id) {
			t.Fatalf("connections for session %s were never closed", id)
		}
	}
}

// cachedCount reports the fast path's size, for tests that assert on
// invalidation and bounding.
func (s *Sessions) cachedCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.live)
}

func TestStoreErrorsReturnTemporarilyUnavailableNotKeyMismatch(t *testing.T) {
	sessions, st, _, owner, device := newFixture(t)
	session, credential := mustMint(t, sessions, owner, device, time.Hour)

	// Force signing-key cache miss so Verify must read from SQLite.
	sessions.mu.Lock()
	clear(sessions.keys)
	sessions.mu.Unlock()

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	if _, reason := sessions.Verify(credential); reason != ReasonTemporarilyUnavailable {
		t.Fatalf("Verify on closed store = %s, want %s", reason, ReasonTemporarilyUnavailable)
	}
	if reason := sessions.CheckDeviceProof(session, DeviceProof{Value: "thumb-any"}); reason != ReasonTemporarilyUnavailable {
		t.Fatalf("CheckDeviceProof on closed store = %s, want %s", reason, ReasonTemporarilyUnavailable)
	}
}

func TestRevokeDeviceAndRetireOwnIsAtomic(t *testing.T) {
	sessions, st, raw, owner, _ := stragglerFixture(t)
	conns := &recordingConns{}
	sessions.AttachConns(conns)

	// Pair an own-device member and confirm as local host so it also receives
	// a passkey enrollment permit.
	dev := newSigningDevice(t)
	link, err := sessions.MintPairingLink(PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  DevicePhone,
		BindingClass: BindingDeviceBound,
		Scopes:       Scopes,
		Purpose:      PairingPurposeOwnDevice,
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	redemption, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: link.Token,
		Proof: dev.proof(t, "POST", "/auth/pair", link.Token, sessions.now()),
		Label: "Phone",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	confirmed, err := sessions.ConfirmPairingAsOwner(redemption.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner: %v", err)
	}
	sessRow, err := st.GetSession(confirmed.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	// Prime the in-memory live cache before testing rollback and commit.
	if _, reason := sessions.Live(sessRow.ID); reason.Refused() {
		t.Fatalf("Live before revoke: %s", reason)
	}
	if !sessions.HasPasskeyEnrollmentPermit(sessRow.ID) {
		t.Fatal("expected enrollment permit before revocation")
	}

	// 1. Inject a deterministic SQLite error AFTER mergeOwnDevicesTx retires
	//    own_devices (when revokeDeviceTx updates devices). The whole SQLite TX
	//    must roll back and no runtime teardown (cache, permit, sockets) may run.
	if _, err := raw.Exec(`CREATE TRIGGER fail_device_revoke BEFORE UPDATE ON devices BEGIN SELECT RAISE(ABORT, 'injected device revoke failure'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := sessions.RevokeDeviceAndRetireOwn(sessRow.DeviceID); err == nil {
		t.Fatal("RevokeDeviceAndRetireOwn succeeded despite injected device-update abort")
	}
	if _, err := raw.Exec(`DROP TRIGGER fail_device_revoke;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	memberAfterAbort, err := st.OwnDevice(dev.thumbprint())
	if err != nil {
		t.Fatalf("OwnDevice after rollback: %v", err)
	}
	if memberAfterAbort.Removed {
		t.Fatal("own-device retirement persisted despite device-revocation rollback")
	}
	if _, reason := sessions.Live(sessRow.ID); reason.Refused() {
		t.Fatalf("session cache invalidated despite rollback: %s", reason)
	}
	if !sessions.HasPasskeyEnrollmentPermit(sessRow.ID) {
		t.Fatal("enrollment permit dropped despite rollback")
	}
	if conns.closed(sessRow.ID) {
		t.Fatal("connection closed despite rollback")
	}

	// 2. Corrupt the own_devices row JSON so own-device lookup/decode fails:
	//    RevokeDeviceAndRetireOwn must fail loudly instead of swallowing it.
	var savedMember string
	if err := raw.QueryRow(`SELECT member FROM own_devices WHERE key_thumbprint = ?`, dev.thumbprint()).Scan(&savedMember); err != nil {
		t.Fatalf("read raw member: %v", err)
	}
	if _, err := raw.Exec(`UPDATE own_devices SET member = '[]' WHERE key_thumbprint = ?`, dev.thumbprint()); err != nil {
		t.Fatalf("corrupt own_devices: %v", err)
	}
	if _, err := sessions.RevokeDeviceAndRetireOwn(sessRow.DeviceID); err == nil {
		t.Fatal("RevokeDeviceAndRetireOwn swallowed own-device decode failure")
	}
	if _, err := raw.Exec(`UPDATE own_devices SET member = ? WHERE key_thumbprint = ?`, savedMember, dev.thumbprint()); err != nil {
		t.Fatalf("restore own_devices: %v", err)
	}

	// 3. Clean atomic revocation retires own-device membership, revokes device
	//    and session, invalidates cache, drops permit, and closes connections.
	revoked, err := sessions.RevokeDeviceAndRetireOwn(sessRow.DeviceID)
	if err != nil {
		t.Fatalf("RevokeDeviceAndRetireOwn: %v", err)
	}
	if !revoked.DeviceMoved || !revoked.OwnRetired || revoked.SessionsEnded != 1 || revoked.ConnectionsClosed != 1 {
		t.Fatalf("RevokeDeviceAndRetireOwn = %+v, want DeviceMoved=true OwnRetired=true SessionsEnded=1 ConnectionsClosed=1", revoked)
	}
	conns.mustHaveClosed(t, sessRow.ID)
	if sessions.HasPasskeyEnrollmentPermit(sessRow.ID) {
		t.Fatal("RevokeDeviceAndRetireOwn left enrollment permit in memory")
	}
	if _, reason := sessions.Live(sessRow.ID); reason != ReasonRevokedSession {
		t.Fatalf("Live after RevokeDeviceAndRetireOwn = %s, want %s", reason, ReasonRevokedSession)
	}
	member, err := st.OwnDevice(dev.thumbprint())
	if err != nil {
		t.Fatalf("OwnDevice: %v", err)
	}
	if !member.Removed {
		t.Fatalf("own-device member was not retired: %+v", member)
	}
}

func TestRecordRefusalSuppressesPendingAndBoundsFloods(t *testing.T) {
	sessions, st, c, _, _ := newFixture(t)
	countRefusals := func() int {
		t.Helper()
		rows, err := st.ListRecentAuthAudit(200)
		if err != nil {
			t.Fatalf("ListRecentAuthAudit: %v", err)
		}
		n := 0
		for _, r := range rows {
			if r.Event == string(AuditVerificationRefused) {
				n++
			}
		}
		return n
	}

	// Expected confirmation polling and transient unavailability are never audited.
	sessions.RecordRefusal(ReasonPendingConfirmation, "192.0.2.1:1000", "sess-pending")
	sessions.RecordRefusal(ReasonTemporarilyUnavailable, "192.0.2.1:1001", "sess-unavail")
	if got := countRefusals(); got != 0 {
		t.Fatalf("audit count after suppressed reasons = %d, want 0", got)
	}

	// Single-peer flood is capped at refusalAuditPerPeerBurst.
	for i := range 25 {
		sessions.RecordRefusal(ReasonUnknownCredential, fmt.Sprintf("192.0.2.2:%d", 2000+i), "")
	}
	if got := countRefusals(); got != refusalAuditPerPeerBurst {
		t.Fatalf("audit count after single-peer flood = %d, want %d", got, refusalAuditPerPeerBurst)
	}

	// Distributed unauthenticated flood across distinct peers is capped at
	// refusalAuditGlobalBurst. Assert BOTH retained row count AND that the
	// audit autoincrement ID stops advancing once the window is full (proving
	// RecordRefusal itself suppressed SQLite writes rather than relying on the
	// store's ring cap).
	for i := range refusalAuditGlobalBurst - refusalAuditPerPeerBurst {
		sessions.RecordRefusal(ReasonUnknownCredential, fmt.Sprintf("198.51.100.%d:3000", i+1), "")
	}
	if got := countRefusals(); got != refusalAuditGlobalBurst {
		t.Fatalf("audit count at global burst = %d, want %d", got, refusalAuditGlobalBurst)
	}
	beforeExcess, err := st.ListRecentAuthAudit(1)
	if err != nil || len(beforeExcess) != 1 {
		t.Fatalf("ListRecentAuthAudit(1) at global burst: %+v, %v", beforeExcess, err)
	}
	for i := range 35 {
		sessions.RecordRefusal(ReasonUnknownCredential, fmt.Sprintf("198.51.100.%d:3000", 100+i), "")
	}
	afterExcess, err := st.ListRecentAuthAudit(1)
	if err != nil || len(afterExcess) != 1 {
		t.Fatalf("ListRecentAuthAudit(1) after excess flood: %+v, %v", afterExcess, err)
	}
	if afterExcess[0].ID != beforeExcess[0].ID {
		t.Fatalf("global refusal rate limiter failed to stop SQLite writes: max audit id advanced %d -> %d", beforeExcess[0].ID, afterExcess[0].ID)
	}

	// Even during a saturated unauthenticated window, a session-attributed
	// refusal (such as a wrong device proof on a real session) uses its own
	// budget and is still recorded.
	sessions.RecordRefusal(ReasonKeyMismatch, "192.0.2.2:9000", "sess-real")
	if got := countRefusals(); got != refusalAuditGlobalBurst+1 {
		t.Fatalf("session-attributed refusal starved by unauth flood: count = %d, want %d", got, refusalAuditGlobalBurst+1)
	}

	// Advancing past the window allows new unauthenticated refusals again
	// (the store's independent unauth ring cap keeps at most 20 unauth rows
	// while preserving the attributed refusal).
	c.advance(refusalAuditWindow + time.Second)
	sessions.RecordRefusal(ReasonInvalidSignature, "203.0.113.5:4000", "")
	rows, err := st.ListRecentAuthAudit(50)
	if err != nil {
		t.Fatalf("ListRecentAuthAudit: %v", err)
	}
	foundAfterReset := false
	foundAttributed := false
	for _, r := range rows {
		if r.Peer == "203.0.113.5:4000" && r.Reason == ReasonInvalidSignature.Code() {
			foundAfterReset = true
		}
		if r.SessionID == "sess-real" && r.Reason == ReasonKeyMismatch.Code() {
			foundAttributed = true
		}
	}
	if !foundAfterReset {
		t.Fatal("refusal after window reset was not recorded")
	}
	if !foundAttributed {
		t.Fatal("attributed refusal was displaced by unauthenticated refusal")
	}
}

func TestPairingPayloadValidatesPurpose(t *testing.T) {
	bad := PairingPayload{
		Version: PairingPayloadVersion,
		Purpose: PairingPurpose("bogus"),
		Token:   "tok-1",
	}
	if _, err := bad.Encode(); err == nil {
		t.Fatal("Encode accepted unknown pairing purpose")
	}
	// Hand-encoded JSON carrying an unknown purpose must be rejected by DecodePairingPayload.
	raw := `{"v":1,"purpose":"bogus","token":"tok-1"}`
	encoded := "eyJ2IjoxLCJwdXJwb3NlIjoiYm9ndXMiLCJ0b2tlbiI6InRvay0xIn0"
	_ = raw
	if _, err := DecodePairingPayload(encoded); err == nil {
		t.Fatal("DecodePairingPayload accepted unknown pairing purpose")
	}
	for _, purpose := range []PairingPurpose{PairingPurposeStandard, PairingPurposeOwnDevice, PairingPurposeOwnIntroduction} {
		good := PairingPayload{Version: PairingPayloadVersion, Purpose: purpose, Token: "tok-ok"}
		enc, err := good.Encode()
		if err != nil {
			t.Fatalf("Encode(%q): %v", purpose, err)
		}
		dec, err := DecodePairingPayload(enc)
		if err != nil || dec.Purpose != purpose {
			t.Fatalf("DecodePairingPayload(%q) = %+v, %v", purpose, dec, err)
		}
	}
}

func TestRedeemPairingPostSpendDeviceLookupFailureNeverSaysRetrySameLink(t *testing.T) {
	sessions, _, raw, owner, _ := stragglerFixture(t)
	link, err := sessions.MintPairingLink(PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  DevicePhone,
		BindingClass: BindingDeviceBound,
		Scopes:       []Scope{ScopeThreadsRead},
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	// Corrupt the devices table schema's read by dropping devices? No — create
	// a view/rename isn't safe with FKs; instead drop an index? Simplest:
	// insert a device row with NULL created_at isn't possible (NOT NULL), so
	// test via a trigger on pairing_links UPDATE? Wait: a trigger on
	// pairing_links AFTER UPDATE that drops nothing won't fail SELECT. Instead
	// we can insert a device with wrong type in an integer column (SQLite
	// dynamic typing lets created_at hold text, causing Scan into int64 to fail
	// cleanly on DeviceByKeyThumbprint!).
	if _, err := raw.Exec(
		`INSERT INTO devices (id, user_id, label, class, platform, key_thumbprint, proof_kind, created_at) VALUES ('bad-dev', ?, 'Broken', 'phone', 'ios', 'thumb-corrupt-scan', 'bearer', 'not-an-int')`,
		owner.ID,
	); err != nil {
		t.Fatalf("insert corrupt device row: %v", err)
	}

	_, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: link.Token,
		Proof: bearerProof("thumb-corrupt-scan"),
		Label: "Phone",
	})
	if reason == ReasonTemporarilyUnavailable {
		t.Fatalf("post-spend resolveDevice error returned %s (which tells the user to retry the spent link), want %s", reason, ReasonUnknownCredential)
	}
	if reason != ReasonUnknownCredential {
		t.Fatalf("post-spend resolveDevice error returned %s, want %s", reason, ReasonUnknownCredential)
	}
}
