package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Phone-push persistence: per-device relay grants bound to their authorizing
// session and E2EE AES-256-GCM key (migration v201).

// PushGrant is one paired device's send-only relay grant, joined to the device
// class needed to resolve that device's notification preferences.
type PushGrant struct {
	DeviceID    string
	DeviceClass string
	SessionID   string
	Platform    string
	GrantID     string
	SendSecret  string
	EncKey      []byte
	UpdatedAt   int64
}

// ErrPushSessionUnauthorized is returned when UpsertPushGrantForSession runs
// against a device or session that is revoked, unconfirmed, expired without
// renewal, or lacks `threads:read`.
var ErrPushSessionUnauthorized = errors.New("store: push registration session is not authorized")

// usablePushSessionWhere matches Session.Usable(renewable, now) AND requires
// `threads:read` on a session alias `s` with timestamp parameter `?1`.
// Including `s.activated_at IS NOT NULL` prevents a pending unconfirmed
// re-pairing row from authorizing push.
const usablePushSessionWhere = `s.activated_at IS NOT NULL
   AND s.revoked_at IS NULL
   AND (
       s.expires_at > ?1
       OR EXISTS (
           SELECT 1 FROM refresh_secrets rs
            WHERE rs.session_id = s.id
              AND rs.consumed_at IS NULL
              AND rs.expires_at > ?1
       )
   )
   AND EXISTS (
       SELECT 1 FROM json_each(s.scopes)
        WHERE value = 'threads:read'
   )`

// UpsertPushGrantForSession atomically records a device's push relay grant
// bound to sessionID ONLY if sessionID is still activated, unrevoked, usable
// at `now`, holds `threads:read`, and belongs to an unrevoked `deviceID`.
func (s *Store) UpsertPushGrantForSession(
	sessionID, deviceID, platform, grantID, sendSecret string,
	encKey []byte,
	now int64,
) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: push grant session id", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(deviceID) == "" {
		return fmt.Errorf("%w: push grant device id", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(platform) == "" {
		return fmt.Errorf("%w: push grant platform", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(grantID) == "" {
		return fmt.Errorf("%w: push grant id", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(sendSecret) == "" {
		return fmt.Errorf("%w: push grant send secret", ErrIdentityFieldRequired)
	}
	if len(encKey) != 32 {
		return fmt.Errorf("%w: push grant encryption key must be 32 bytes", ErrIdentityFieldRequired)
	}
	result, err := s.db.Exec(
		`INSERT INTO push_grants (device_id, session_id, platform, grant_id, send_secret, enc_key, updated_at)
		 SELECT d.id, s.id, ?4, ?5, ?6, ?7, ?1
		   FROM devices d
		   JOIN sessions s ON s.device_id = d.id
		  WHERE d.id = ?2
		    AND d.revoked_at IS NULL
		    AND s.id = ?3
		    AND `+usablePushSessionWhere+`
		 ON CONFLICT(device_id) DO UPDATE SET
		     session_id  = excluded.session_id,
		     platform    = excluded.platform,
		     grant_id    = excluded.grant_id,
		     send_secret = excluded.send_secret,
		     enc_key     = excluded.enc_key,
		     updated_at  = excluded.updated_at`,
		now, deviceID, sessionID, platform, grantID, sendSecret, encKey,
	)
	if err != nil {
		return fmt.Errorf("store: upsert push grant for session: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: upsert push grant for session: %w", err)
	}
	if affected == 0 {
		return ErrPushSessionUnauthorized
	}
	return nil
}

// DeletePushGrantForSession forgets a device's push grant ONLY when it is
// bound to sessionID, preventing a delayed unregister from an older session
// from deleting a replacement session's grant. Returns the removed row so the
// caller can best-effort relinquish it at the relay.
func (s *Store) DeletePushGrantForSession(sessionID, deviceID string) (PushGrant, bool, error) {
	var g PushGrant
	err := s.db.QueryRow(
		`DELETE FROM push_grants
		  WHERE device_id = ? AND session_id = ?
		 RETURNING device_id, session_id, platform, grant_id, send_secret, enc_key, updated_at`,
		deviceID, sessionID,
	).Scan(&g.DeviceID, &g.SessionID, &g.Platform, &g.GrantID, &g.SendSecret, &g.EncKey, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PushGrant{}, false, nil
	}
	if err != nil {
		return PushGrant{}, false, fmt.Errorf("store: delete push grant for session: %w", err)
	}
	return g, true, nil
}

// DeletePushGrant forgets one device's push grant and returns the removed row
// (if any) so the caller can best-effort relinquish it at the relay.
func (s *Store) DeletePushGrant(deviceID string) (PushGrant, bool, error) {
	var g PushGrant
	err := s.db.QueryRow(
		`DELETE FROM push_grants
		  WHERE device_id = ?
		 RETURNING device_id, session_id, platform, grant_id, send_secret, enc_key, updated_at`,
		deviceID,
	).Scan(&g.DeviceID, &g.SessionID, &g.Platform, &g.GrantID, &g.SendSecret, &g.EncKey, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PushGrant{}, false, nil
	}
	if err != nil {
		return PushGrant{}, false, fmt.Errorf("store: delete push grant: %w", err)
	}
	return g, true, nil
}

// DeletePushGrantIfMatch forgets one device's push grant ONLY when its stored
// grant_id still matches grantID. A late 410 grant_gone for an older grant
// never deletes a replacement grant the phone registered meanwhile.
func (s *Store) DeletePushGrantIfMatch(deviceID, grantID string) (bool, error) {
	result, err := s.db.Exec(`DELETE FROM push_grants WHERE device_id = ? AND grant_id = ?`, deviceID, grantID)
	if err != nil {
		return false, fmt.Errorf("store: delete matching push grant: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: delete matching push grant: %w", err)
	}
	return affected > 0, nil
}

// LivePushGrants returns every grant whose device is unrevoked AND whose
// specific bound session is activated, unrevoked, usable at `now`, and grants
// `threads:read`.
func (s *Store) LivePushGrants(now int64) (_ []PushGrant, err error) {
	rows, err := s.reader().Query(
		`SELECT g.device_id, d.class, g.session_id, g.platform, g.grant_id, g.send_secret, g.enc_key, g.updated_at
		   FROM push_grants g
		   JOIN devices d ON d.id = g.device_id
		   JOIN sessions s ON s.id = g.session_id
		  WHERE d.revoked_at IS NULL
		    AND `+usablePushSessionWhere+`
		  ORDER BY g.device_id`,
		now,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list push grants: %w", err)
	}
	defer closeRows(rows, "store: list push grants", &err)
	var out []PushGrant
	for rows.Next() {
		var g PushGrant
		if err := rows.Scan(
			&g.DeviceID, &g.DeviceClass, &g.SessionID, &g.Platform,
			&g.GrantID, &g.SendSecret, &g.EncKey, &g.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("store: scan push grant: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// NextPushRevision atomically increments and returns the persistent monotonic
// push revision for this backend. Phones use this revision to discard stale or
// out-of-order FCM/APNs deliveries and retractions across restarts.
func (s *Store) NextPushRevision() (int64, error) {
	var rev int64
	err := s.db.QueryRow(
		`INSERT INTO push_revision (id, rev) VALUES (1, 1)
		 ON CONFLICT(id) DO UPDATE SET rev = push_revision.rev + 1
		 RETURNING rev`,
	).Scan(&rev)
	if err != nil {
		return 0, fmt.Errorf("store: next push revision: %w", err)
	}
	return rev, nil
}
