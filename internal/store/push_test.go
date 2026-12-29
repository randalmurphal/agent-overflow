package store

import (
	"bytes"
	"errors"
	"testing"
)

func testEncKey(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b + byte(i)
	}
	return k
}

func seedPushSession(t *testing.T, s *Store, owner User, device Device, key SigningKey, scopes []string, expiresAt int64, refresh RefreshGrant) Session {
	t.Helper()
	sess := newTestSession("sess-"+device.ID, owner, device, key, expiresAt)
	sess.Scopes = scopes
	if err := s.CreateDeviceSession(DeviceSession{Device: device, Session: sess, Refresh: refresh}); err != nil {
		t.Fatalf("CreateDeviceSession(%s): %v", device.ID, err)
	}
	return sess
}

func TestUpsertPushGrantKeepsOneRowPerDevice(t *testing.T) {
	s, owner, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	sess := seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})

	k1 := testEncKey(1)
	k2 := testEncKey(2)
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "grant-one", "sec-one", k1, 100); err != nil {
		t.Fatalf("UpsertPushGrantForSession: %v", err)
	}
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "grant-two", "sec-two", k2, 200); err != nil {
		t.Fatalf("re-register: %v", err)
	}

	live, err := s.LivePushGrants(500)
	if err != nil {
		t.Fatalf("LivePushGrants: %v", err)
	}
	if len(live) != 1 {
		t.Fatalf("live grants = %d, want 1", len(live))
	}
	if live[0].GrantID != "grant-two" || live[0].SendSecret != "sec-two" || !bytes.Equal(live[0].EncKey, k2) || live[0].UpdatedAt != 200 {
		t.Fatalf("live[0] = %+v, want newest grant", live[0])
	}
	if live[0].DeviceClass != device.Class {
		t.Fatalf("DeviceClass = %q, want %q", live[0].DeviceClass, device.Class)
	}
}

func TestUpsertPushGrantRefusesIncompleteInput(t *testing.T) {
	s, owner, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	sess := seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})

	if err := s.UpsertPushGrantForSession(sess.ID, "", "android", "g", "s", testEncKey(1), 1); err == nil {
		t.Error("accepted empty deviceID")
	}
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "", "s", testEncKey(1), 1); err == nil {
		t.Error("accepted empty grantID")
	}
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "g", "", testEncKey(1), 1); err == nil {
		t.Error("accepted empty sendSecret")
	}
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "g", "s", []byte("short"), 1); err == nil {
		t.Error("accepted short encKey")
	}
}

func TestARevokedDeviceIsNeverSentTo(t *testing.T) {
	s, owner, first := seedOwnerDevice(t)
	second, err := s.CreateDevice(owner.ID, "Phone", "phone", "android")
	if err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}
	key := seedSigningKey(t, s)
	for _, device := range []Device{first, second} {
		sess := seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})
		if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "g-"+device.ID, "sec-"+device.ID, testEncKey(1), 100); err != nil {
			t.Fatalf("UpsertPushGrantForSession: %v", err)
		}
	}

	if _, err := s.RevokeDevice(second.ID, 500); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}

	live, err := s.LivePushGrants(500)
	if err != nil {
		t.Fatalf("LivePushGrants: %v", err)
	}
	if len(live) != 1 || live[0].DeviceID != first.ID {
		t.Fatalf("live grants = %+v, want only unrevoked device", live)
	}

	if _, err := s.RestoreDevice(second.ID); err != nil {
		t.Fatalf("RestoreDevice: %v", err)
	}
	live, err = s.LivePushGrants(500)
	if err != nil {
		t.Fatalf("LivePushGrants after restore: %v", err)
	}
	if len(live) != 1 || live[0].DeviceID != first.ID {
		t.Fatalf("live grants after restore = %+v, want only first device", live)
	}
}

func TestDeletingADeviceCascadesToItsPushGrant(t *testing.T) {
	s, owner, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	sess := seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "g-1", "sec-1", testEncKey(1), 100); err != nil {
		t.Fatalf("UpsertPushGrantForSession: %v", err)
	}
	if _, err := s.RevokeDevice(device.ID, 500); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	deleted, _, err := s.DeleteDevice(device.ID)
	if err != nil || !deleted {
		t.Fatalf("DeleteDevice = (%t, %v)", deleted, err)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT count(*) FROM push_grants WHERE device_id = ?`, device.ID).Scan(&rows); err != nil {
		t.Fatalf("count push_grants: %v", err)
	}
	if rows != 0 {
		t.Fatalf("push_grants rows = %d, want 0", rows)
	}
}

func TestLivePushGrantsEnforcesSessionUsabilityAndThreadsReadScope(t *testing.T) {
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

	noScopeSess := seedPushSession(t, s, owner, noScopeDev, key, []string{"files:read"}, 10_000, RefreshGrant{})
	renewableSess := seedPushSession(t, s, owner, renewableDev, key, []string{"threads:read"}, 1_500, RefreshGrant{
		Hash: []byte("rs-hash"), CreatedAt: 1_000, ExpiresAt: 5_000,
	})
	revokedSess := seedPushSession(t, s, owner, revokedSessDev, key, []string{"threads:read"}, 10_000, RefreshGrant{})

	if err := s.UpsertPushGrantForSession(noScopeSess.ID, noScopeDev.ID, "android", "g-no", "s", testEncKey(1), 100); !errors.Is(err, ErrPushSessionUnauthorized) {
		t.Fatalf("UpsertPushGrantForSession(no threads:read) = %v, want ErrPushSessionUnauthorized", err)
	}
	if err := s.UpsertPushGrantForSession(renewableSess.ID, renewableDev.ID, "android", "g-ren", "s", testEncKey(1), 100); err != nil {
		t.Fatalf("UpsertPushGrantForSession(renewable): %v", err)
	}
	if err := s.UpsertPushGrantForSession(revokedSess.ID, revokedSessDev.ID, "android", "g-rev", "s", testEncKey(1), 100); err != nil {
		t.Fatalf("UpsertPushGrantForSession(revoked): %v", err)
	}

	if _, _, err := s.RevokeSession(revokedSess.ID, 1_200); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}

	live, err := s.LivePushGrants(2_000)
	if err != nil {
		t.Fatalf("LivePushGrants(2000): %v", err)
	}
	if len(live) != 1 || live[0].DeviceID != renewableDev.ID {
		t.Fatalf("LivePushGrants(2000) = %+v, want only renewableDev", live)
	}
	live, err = s.LivePushGrants(6_000)
	if err != nil {
		t.Fatalf("LivePushGrants(6000): %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("LivePushGrants(6000) = %+v, want empty once refresh expires", live)
	}
	var remaining int
	if err := s.db.QueryRow(`SELECT count(*) FROM push_grants WHERE device_id = ?`, revokedSessDev.ID).Scan(&remaining); err != nil {
		t.Fatalf("count push_grants: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("revokedSessDev push_grants count = %d, want 0", remaining)
	}
}

func TestUnconfirmedRePairingSessionDoesNotAuthorizePushOrPreserveGrant(t *testing.T) {
	s, user, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	now := int64(1000)

	activeSess := seedPushSession(t, s, user, device, key, []string{"threads:read"}, now+5000, RefreshGrant{})
	if err := s.UpsertPushGrantForSession(activeSess.ID, device.ID, "android", "g-1", "sec-1", testEncKey(1), now); err != nil {
		t.Fatalf("UpsertPushGrantForSession active: %v", err)
	}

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
	if err := s.UpsertPushGrantForSession(pendingSess.ID, device.ID, "android", "g-pending", "sec-p", testEncKey(2), now+10); !errors.Is(err, ErrPushSessionUnauthorized) {
		t.Fatalf("UpsertPushGrantForSession(pending) = %v, want ErrPushSessionUnauthorized", err)
	}

	if _, _, err := s.RevokeSession(activeSess.ID, now+20); err != nil {
		t.Fatalf("RevokeSession active: %v", err)
	}
	live, err := s.LivePushGrants(now + 20)
	if err != nil {
		t.Fatalf("LivePushGrants: %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("LivePushGrants = %+v, want empty", live)
	}
	var remaining int
	if err := s.db.QueryRow(`SELECT count(*) FROM push_grants WHERE device_id = ?`, device.ID).Scan(&remaining); err != nil {
		t.Fatalf("count push_grants: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("push_grants remaining = %d, want 0", remaining)
	}
	if err := s.UpsertPushGrantForSession(activeSess.ID, device.ID, "android", "g-late", "sec-l", testEncKey(3), now+25); !errors.Is(err, ErrPushSessionUnauthorized) {
		t.Fatalf("UpsertPushGrantForSession(revoked) = %v, want ErrPushSessionUnauthorized", err)
	}
}

func TestDeletePushGrantIfMatchPreservesRotatedGrant(t *testing.T) {
	s, owner, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	sess := seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "grant-new", "sec-new", testEncKey(1), 200); err != nil {
		t.Fatalf("UpsertPushGrantForSession: %v", err)
	}
	removed, err := s.DeletePushGrantIfMatch(device.ID, "grant-old")
	if err != nil || removed {
		t.Fatalf("DeletePushGrantIfMatch(old) = (%t, %v), want (false, nil)", removed, err)
	}
	removed, err = s.DeletePushGrantIfMatch(device.ID, "grant-new")
	if err != nil || !removed {
		t.Fatalf("DeletePushGrantIfMatch(new) = (%t, %v), want (true, nil)", removed, err)
	}
}

func TestDeletePushGrantReturnsRemovedRow(t *testing.T) {
	s, owner, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	sess := seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})
	if _, removed, err := s.DeletePushGrant(device.ID); err != nil || removed {
		t.Fatalf("DeletePushGrant(empty) = (%t, %v)", removed, err)
	}
	if err := s.UpsertPushGrantForSession(sess.ID, device.ID, "android", "g-1", "sec-1", testEncKey(7), 100); err != nil {
		t.Fatalf("UpsertPushGrantForSession: %v", err)
	}
	removedGrant, removed, err := s.DeletePushGrant(device.ID)
	if err != nil || !removed || removedGrant.GrantID != "g-1" || removedGrant.SendSecret != "sec-1" {
		t.Fatalf("DeletePushGrant = (%+v, %t, %v)", removedGrant, removed, err)
	}
}

func TestNextPushRevisionIsStrictlyMonotonic(t *testing.T) {
	s := newTestStore(t)
	r1, err := s.NextPushRevision()
	if err != nil {
		t.Fatalf("NextPushRevision 1: %v", err)
	}
	r2, err := s.NextPushRevision()
	if err != nil {
		t.Fatalf("NextPushRevision 2: %v", err)
	}
	if r1 != 1 || r2 != 2 {
		t.Fatalf("revisions = %d, %d; want 1, 2", r1, r2)
	}
}

func TestDeletePushGrantForSessionPreservesReplacementSessionGrant(t *testing.T) {
	s, owner, device := seedOwnerDevice(t)
	key := seedSigningKey(t, s)
	sess1 := seedPushSession(t, s, owner, device, key, []string{"threads:read"}, 10_000, RefreshGrant{})
	sess2 := newTestSession("sess-2-"+device.ID, owner, device, key, 10_000)
	sess2.Scopes = []string{"threads:read"}
	if err := createSession(s.db, sess2); err != nil {
		t.Fatalf("createSession sess2: %v", err)
	}
	if err := s.UpsertPushGrantForSession(sess2.ID, device.ID, "android", "g-2", "s-2", testEncKey(2), 200); err != nil {
		t.Fatalf("UpsertPushGrantForSession sess2: %v", err)
	}
	// Delayed unregister from sess1 must not delete sess2's grant.
	if _, removed, err := s.DeletePushGrantForSession(sess1.ID, device.ID); err != nil || removed {
		t.Fatalf("DeletePushGrantForSession(sess1) = (%t, %v), want (false, nil)", removed, err)
	}
	if got, removed, err := s.DeletePushGrantForSession(sess2.ID, device.ID); err != nil || !removed || got.GrantID != "g-2" {
		t.Fatalf("DeletePushGrantForSession(sess2) = (%+v, %t, %v)", got, removed, err)
	}
}

func TestMigrationV201DropsLegacyPushTablesAndCreatesPushGrants(t *testing.T) {
	db := migrateThrough(t, 200)
	// Verify v200 had push_tokens and push_sender.
	var legacy int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('push_tokens','push_sender')`).Scan(&legacy); err != nil || legacy != 2 {
		t.Fatalf("legacy push tables at v200 = %d, %v; want 2", legacy, err)
	}
	migrateFromThrough(t, db, 200, 201)
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('push_tokens','push_sender')`).Scan(&legacy); err != nil || legacy != 0 {
		t.Fatalf("legacy push tables after v201 = %d, %v; want 0", legacy, err)
	}
	var next int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('push_grants','push_revision')`).Scan(&next); err != nil || next != 2 {
		t.Fatalf("new push tables after v201 = %d, %v; want 2", next, err)
	}
	var rev int64
	if err := db.QueryRow(`SELECT rev FROM push_revision WHERE id = 1`).Scan(&rev); err != nil || rev != 0 {
		t.Fatalf("initial push_revision = %d, %v; want 0", rev, err)
	}
}
