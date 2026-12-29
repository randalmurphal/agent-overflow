package store

import (
	"database/sql"
	"errors"
	"testing"
)

func seedPushSession(t *testing.T, s *Store, owner User, device Device, key SigningKey, scopes []string, expiresAt int64, refresh RefreshGrant) Session {
	t.Helper()
	sess := newTestSession("sess-"+device.ID, owner, device, key, expiresAt)
	sess.Scopes = scopes
	if err := s.CreateDeviceSession(DeviceSession{Device: device, Session: sess, Refresh: refresh}); err != nil {
		t.Fatalf("CreateDeviceSession(%s): %v", device.ID, err)
	}
	return sess
}

func TestUpsertPushTokenKeepsOneRowPerDevice(t *testing.T) {
	s, owner, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})

	if err := s.UpsertPushToken(device.ID, "android", "token-one", 100); err != nil {
		t.Fatalf("UpsertPushToken: %v", err)
	}
	if err := s.UpsertPushToken(device.ID, "android", "token-two", 200); err != nil {
		t.Fatalf("re-register: %v", err)
	}

	live, err := s.LivePushTokens(500)
	if err != nil {
		t.Fatalf("LivePushTokens: %v", err)
	}
	if len(live) != 1 {
		t.Fatalf("live tokens = %d, want 1: a device holds one registration, and a second row is one duplicate notification per stale token", len(live))
	}
	if live[0].Token != "token-two" || live[0].UpdatedAt != 200 {
		t.Fatalf("live[0] = %+v, want the newest registration", live[0])
	}
	if live[0].DeviceClass != device.Class {
		t.Fatalf("DeviceClass = %q, want %q: the fan-out reads that device's own preferences and needs its class", live[0].DeviceClass, device.Class)
	}
}

func TestUpsertPushTokenRefusesAnIncompleteRegistration(t *testing.T) {
	s, _, device := seedOwnerDevice(t)
	if err := s.UpsertPushToken("", "android", "token", 1); err == nil {
		t.Error("a registration naming no device was accepted")
	}
	if err := s.UpsertPushToken(device.ID, "android", "", 1); err == nil {
		t.Error("an empty registration token was accepted")
	}
}

// The join is the safety property, not a convenience: revoking a device is
// what makes its phone stop being woken, and reading the tokens without it
// would keep a revoked phone on the list.
func TestARevokedDeviceIsNeverSentTo(t *testing.T) {
	s, owner, first := seedOwnerDevice(t)
	second, err := s.CreateDevice(owner.ID, "Phone", "phone", "android")
	if err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}
	key := seedSigningKey(t, s)
	for _, device := range []Device{first, second} {
		seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})
		if err := s.UpsertPushToken(device.ID, "android", "token-"+device.ID, 100); err != nil {
			t.Fatalf("UpsertPushToken: %v", err)
		}
	}

	if _, err := s.RevokeDevice(second.ID, 500); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}

	live, err := s.LivePushTokens(500)
	if err != nil {
		t.Fatalf("LivePushTokens: %v", err)
	}
	if len(live) != 1 || live[0].DeviceID != first.ID {
		t.Fatalf("live tokens = %+v, want only the unrevoked device", live)
	}

	// Restoring the device row alone does NOT resume push because RevokeDevice
	// ended all of its sessions and removed its push_tokens row; a device must
	// re-establish a live session and re-register.
	if _, err := s.RestoreDevice(second.ID); err != nil {
		t.Fatalf("RestoreDevice: %v", err)
	}
	live, err = s.LivePushTokens(500)
	if err != nil {
		t.Fatalf("LivePushTokens after restore: %v", err)
	}
	if len(live) != 1 || live[0].DeviceID != first.ID {
		t.Fatalf("live tokens after restore without new session = %+v, want only first device", live)
	}
}

// Deleting a device takes its registration with it, so a forgotten device
// leaves nothing behind that could be sent to.
func TestDeletingADeviceCascadesToItsPushToken(t *testing.T) {
	s, _, device := seedOwnerDevice(t)
	if err := s.UpsertPushToken(device.ID, "android", "token", 100); err != nil {
		t.Fatalf("UpsertPushToken: %v", err)
	}
	// Deletion only reaches a revoked device, so this is the tail of the
	// revoke-then-forget path rather than a second door.
	if _, err := s.RevokeDevice(device.ID, 500); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	deleted, _, err := s.DeleteDevice(device.ID)
	if err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}
	if !deleted {
		t.Fatal("DeleteDevice removed nothing")
	}

	var rows int
	if err := s.db.QueryRow(`SELECT count(*) FROM push_tokens WHERE device_id = ?`, device.ID).Scan(&rows); err != nil {
		t.Fatalf("count push tokens: %v", err)
	}
	if rows != 0 {
		t.Fatalf("push_tokens rows = %d, want 0: the cascade must take the registration with the device", rows)
	}
	live, err := s.LivePushTokens(500)
	if err != nil {
		t.Fatalf("LivePushTokens: %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("live tokens = %+v, want none after the device was forgotten", live)
	}
}

func TestLivePushTokensEnforcesSessionUsabilityAndThreadsReadScope(t *testing.T) {
	s, owner, noScopeDev := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	renewableDev, err := s.CreateDevice(owner.ID, "Phone B", "phone", "android")
	if err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}
	revokedSessDev, err := s.CreateDevice(owner.ID, "Phone C", "phone", "android")
	if err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}

	// Device 1: live session without threads:read must not be eligible.
	seedPushSession(t, s, owner, noScopeDev, key, []string{"files:read"}, 10_000, RefreshGrant{})
	// Device 2: access token expires at 1500, unconsumed refresh secret valid to 5000.
	seedPushSession(t, s, owner, renewableDev, key, []string{"threads:read"}, 1_500, RefreshGrant{
		Hash: []byte("rs-hash"), CreatedAt: 1_000, ExpiresAt: 5_000,
	})
	// Device 3: session revoked while device itself stays unrevoked.
	revokedSess := seedPushSession(t, s, owner, revokedSessDev, key, []string{"threads:read"}, 10_000, RefreshGrant{})

	for _, dev := range []Device{noScopeDev, renewableDev, revokedSessDev} {
		if err := s.UpsertPushToken(dev.ID, "android", "tok-"+dev.ID, 100); err != nil {
			t.Fatalf("UpsertPushToken: %v", err)
		}
	}
	if _, _, err := s.RevokeSession(revokedSess.ID, 1_200); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}

	// At now=2000: only renewableDev is eligible (access expired at 1500, refresh valid until 5000).
	live, err := s.LivePushTokens(2_000)
	if err != nil {
		t.Fatalf("LivePushTokens(2000): %v", err)
	}
	if len(live) != 1 || live[0].DeviceID != renewableDev.ID {
		t.Fatalf("LivePushTokens(2000) = %+v, want only renewableDev", live)
	}
	// At now=6000: refresh expired too, so none remain eligible.
	live, err = s.LivePushTokens(6_000)
	if err != nil {
		t.Fatalf("LivePushTokens(6000): %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("LivePushTokens(6000) = %+v, want empty once refresh expires", live)
	}
	// Ending revokedSessDev's last session also removed its push_tokens row via endSessionsTx.
	var remaining int
	if err := s.db.QueryRow(`SELECT count(*) FROM push_tokens WHERE device_id = ?`, revokedSessDev.ID).Scan(&remaining); err != nil {
		t.Fatalf("count push_tokens: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("revokedSessDev push_tokens count = %d, want 0", remaining)
	}
}

func TestUnconfirmedRePairingSessionDoesNotAuthorizePushOrPreserveToken(t *testing.T) {
	s, user, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	now := int64(1000)

	// Device has an active confirmed session with threads:read and a registered token.
	activeSess := seedPushSession(t, s, user, device, key, []string{"threads:read"}, now+5000, RefreshGrant{})
	if err := s.UpsertPushTokenForSession(activeSess.ID, device.ID, "android", "tok-1", now); err != nil {
		t.Fatalf("UpsertPushTokenForSession active: %v", err)
	}

	// A pending re-pairing creates an unconfirmed session (ActivatedAt == 0)
	// with a refresh grant on the same device.
	pendingSess := newTestSession("sess-pending", user, device, key, now+5000)
	pendingSess.Scopes = []string{"threads:read"}
	pendingSess.ActivatedAt = 0
	if err := createSession(s.db, pendingSess); err != nil {
		t.Fatalf("createSession pending: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO refresh_secrets (id, session_id, secret_hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		"rs-pending", pendingSess.ID, []byte("pending-rs-hash"), now, now+50000,
	); err != nil {
		t.Fatalf("insert pending refresh_secret: %v", err)
	}
	if err := s.UpsertPushTokenForSession(pendingSess.ID, device.ID, "android", "tok-pending", now+10); !errors.Is(err, ErrPushSessionUnauthorized) {
		t.Fatalf("UpsertPushTokenForSession(pending) = %v, want ErrPushSessionUnauthorized", err)
	}

	// Revoking the active session leaves only the unconfirmed pending session.
	// Neither LivePushTokens nor endSessionsTx may treat pendingSess as live.
	if _, _, err := s.RevokeSession(activeSess.ID, now+20); err != nil {
		t.Fatalf("RevokeSession active: %v", err)
	}
	live, err := s.LivePushTokens(now + 20)
	if err != nil {
		t.Fatalf("LivePushTokens: %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("LivePushTokens = %+v, want empty when only unconfirmed session exists", live)
	}
	var remaining int
	if err := s.db.QueryRow(`SELECT count(*) FROM push_tokens WHERE device_id = ?`, device.ID).Scan(&remaining); err != nil {
		t.Fatalf("count push_tokens: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("push_tokens remaining = %d, want 0 after revoking last confirmed session", remaining)
	}
	// Late registration on the revoked session must be rejected atomically.
	if err := s.UpsertPushTokenForSession(activeSess.ID, device.ID, "android", "tok-late", now+25); !errors.Is(err, ErrPushSessionUnauthorized) {
		t.Fatalf("UpsertPushTokenForSession(revoked) = %v, want ErrPushSessionUnauthorized", err)
	}
}

func TestDeletePushTokenIfMatchPreservesRotatedToken(t *testing.T) {
	s, _, device := seedOwnerDevice(t)
	if err := s.UpsertPushToken(device.ID, "android", "token-new", 200); err != nil {
		t.Fatalf("UpsertPushToken: %v", err)
	}
	removed, err := s.DeletePushTokenIfMatch(device.ID, "token-old")
	if err != nil {
		t.Fatalf("DeletePushTokenIfMatch(old): %v", err)
	}
	if removed {
		t.Fatal("DeletePushTokenIfMatch deleted a newer rotated token")
	}
	removed, err = s.DeletePushTokenIfMatch(device.ID, "token-new")
	if err != nil {
		t.Fatalf("DeletePushTokenIfMatch(new): %v", err)
	}
	if !removed {
		t.Fatal("DeletePushTokenIfMatch failed to delete matching token")
	}
}

func TestDeletePushTokenReportsWhetherOneWasThere(t *testing.T) {
	s, _, device := seedOwnerDevice(t)
	removed, err := s.DeletePushToken(device.ID)
	if err != nil {
		t.Fatalf("DeletePushToken: %v", err)
	}
	if removed {
		t.Error("DeletePushToken reported a removal for a device that never registered")
	}
	if err := s.UpsertPushToken(device.ID, "android", "token", 100); err != nil {
		t.Fatalf("UpsertPushToken: %v", err)
	}
	removed, err = s.DeletePushToken(device.ID)
	if err != nil {
		t.Fatalf("DeletePushToken: %v", err)
	}
	if !removed {
		t.Error("DeletePushToken did not report removing a registration that was there")
	}
}

func TestThePushSenderIsOneRowThatRoundTrips(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.GetPushSender(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetPushSender on a fresh store = %v, want sql.ErrNoRows: sending nothing is the resting state", err)
	}

	first := PushSenderCredential{
		ProjectID: "p-1", ClientEmail: "a@p-1.iam", CredentialJSON: `{"type":"service_account"}`,
		UpdatedAt: 100,
	}
	if err := s.SetPushSender(first); err != nil {
		t.Fatalf("SetPushSender: %v", err)
	}
	got, err := s.GetPushSender()
	if err != nil {
		t.Fatalf("GetPushSender: %v", err)
	}
	if got != first {
		t.Fatalf("GetPushSender = %+v, want %+v", got, first)
	}

	second := PushSenderCredential{
		ProjectID: "p-2", ClientEmail: "b@p-2.iam", CredentialJSON: `{"type":"service_account","x":1}`,
		UpdatedAt: 200,
	}
	if err := s.SetPushSender(second); err != nil {
		t.Fatalf("replace SetPushSender: %v", err)
	}
	got, err = s.GetPushSender()
	if err != nil {
		t.Fatalf("GetPushSender after replace: %v", err)
	}
	if got != second {
		t.Fatalf("GetPushSender = %+v, want the replacement %+v: one backend sends as one project", got, second)
	}

	cleared, err := s.ClearPushSender()
	if err != nil {
		t.Fatalf("ClearPushSender: %v", err)
	}
	if !cleared {
		t.Error("ClearPushSender did not report clearing a credential that was there")
	}
	if _, err := s.GetPushSender(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetPushSender after clear = %v, want sql.ErrNoRows", err)
	}
	cleared, err = s.ClearPushSender()
	if err != nil {
		t.Fatalf("second ClearPushSender: %v", err)
	}
	if cleared {
		t.Error("ClearPushSender reported clearing nothing as a removal")
	}
}

func TestSetPushSenderRefusesAnIncompleteCredential(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetPushSender(PushSenderCredential{CredentialJSON: "{}"}); err == nil {
		t.Error("a sender credential naming no project was accepted")
	}
	if err := s.SetPushSender(PushSenderCredential{ProjectID: "p"}); err == nil {
		t.Error("a sender credential with no key document was accepted")
	}
}
