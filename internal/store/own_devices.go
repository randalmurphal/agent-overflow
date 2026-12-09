package store

import (
	"agent-overflow/internal/owndevices"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
)

type ownQuery interface {
	Query(string, ...any) (*sql.Rows, error)
}

func readOwnDevices(q ownQuery) (_ []owndevices.Member, err error) {
	rows, e := q.Query(`SELECT member FROM own_devices ORDER BY key_thumbprint`)
	if e != nil {
		return nil, e
	}
	defer closeRows(rows, "store: read own devices", &err)
	out := []owndevices.Member{}
	for rows.Next() {
		var raw string
		var m owndevices.Member
		if e = rows.Scan(&raw); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &m); e != nil {
			return nil, e
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func (s *Store) OwnDevices() ([]owndevices.Member, error) { return readOwnDevices(s.reader()) }
func (s *Store) OwnDevice(key string) (owndevices.Member, error) {
	var raw string
	var m owndevices.Member
	e := s.reader().QueryRow(`SELECT member FROM own_devices WHERE key_thumbprint=?`, key).Scan(&raw)
	if e != nil {
		return m, e
	}
	e = json.Unmarshal([]byte(raw), &m)
	return m, e
}
func (s *Store) OwnDeviceForSession(id string) (owndevices.Member, error) {
	var raw string
	var m owndevices.Member
	e := s.reader().QueryRow(`SELECT d.member FROM own_device_sessions o JOIN own_devices d ON d.key_thumbprint=o.key_thumbprint AND d.generation=o.generation WHERE o.session_id=? AND d.removed=0`, id).Scan(&raw)
	if e != nil {
		return m, e
	}
	e = json.Unmarshal([]byte(raw), &m)
	return m, e
}
func writeOwnDevice(tx *sql.Tx, m owndevices.Member) error {
	if err := owndevices.Validate(m); err != nil {
		return err
	}
	raw, e := json.Marshal(m)
	if e != nil {
		return e
	}
	_, e = tx.Exec(`INSERT INTO own_devices(key_thumbprint,member,generation,removed) VALUES(?,?,?,?) ON CONFLICT(key_thumbprint) DO UPDATE SET member=excluded.member,generation=excluded.generation,removed=excluded.removed`, m.KeyThumbprint, string(raw), m.Generation, m.Removed)
	return e
}

// MergeOwnDevices commits membership and revokes obsolete group sessions together.
// Returned IDs must be invalidated in the identity cache after the transaction.
// The revocation releases the spawn links of the devices it leaves with no
// unrevoked session here, and released names their threads (session_end.go).
func (s *Store) MergeOwnDevices(in []owndevices.Member, at int64, backendID string) (changed bool, ids, released []string, e error) {
	tx, e := s.db.Begin()
	if e != nil {
		return false, nil, nil, e
	}
	defer rollbackTx(tx, "store: merge own devices", &e)
	changed, ids, released, e = mergeOwnDevicesTx(tx, in, at, backendID)
	if e != nil || !changed {
		return false, nil, nil, e
	}
	if e = tx.Commit(); e != nil {
		return false, nil, nil, e
	}
	return true, ids, released, nil
}

func mergeOwnDevicesTx(tx *sql.Tx, in []owndevices.Member, at int64, backendID string) (changed bool, ids, released []string, e error) {
	old, e := readOwnDevices(tx)
	if e != nil {
		return false, nil, nil, e
	}
	next, changed, e := owndevices.Merge(old, in)
	if e != nil || !changed {
		return false, nil, nil, e
	}
	for _, m := range next {
		if e = writeOwnDevice(tx, m); e != nil {
			return false, nil, nil, e
		}
	}
	// Withdrawing this serving host withdraws every personal inbound grant.
	// Ordinary shares are not group-derived and remain independent.
	hostingRemoved := false
	if backendID != "" {
		removed, active := false, false
		for _, m := range next {
			if m.BackendID == backendID {
				if m.Removed {
					removed = true
				} else {
					active = true
				}
			}
		}
		hostingRemoved = removed && !active
	}
	var canceled []pairingCancellations
	if hostingRemoved {
		personal, e := cancelPairingLinksTx(tx, at, `purpose='own-device' AND confirmed_at IS NULL`)
		if e != nil {
			return false, nil, nil, e
		}
		canceled = append(canceled, personal)
	}
	// An introduction its device never renewed with (unredeemed, or admitted
	// without a first renewal) is withdrawn with its sponsor or its target.
	// An admitted one keeps its session here unless the statement below
	// ends it.
	introductions, e := cancelPairingLinksTx(tx, at, `purpose='own-introduction' AND (? OR sponsor_key IN(SELECT key_thumbprint FROM own_devices WHERE removed=1) OR EXISTS(SELECT 1 FROM own_devices d WHERE d.key_thumbprint=expected_key AND (d.removed=1 OR d.generation<>member_generation))) AND NOT EXISTS(SELECT 1 FROM refresh_secrets r WHERE r.session_id=pairing_links.session_id AND r.consumed_at IS NOT NULL)`, hostingRemoved)
	if e != nil {
		return false, nil, nil, e
	}
	canceled = append(canceled, introductions)
	ids, released, e = endSessionsTx(tx, revokeSessions, at, nil, `id IN (SELECT o.session_id FROM own_device_sessions o JOIN own_devices d ON d.key_thumbprint=o.key_thumbprint WHERE ? OR d.removed=1 OR d.generation<>o.generation)`, hostingRemoved)
	if e != nil {
		return false, nil, nil, e
	}
	for _, c := range canceled {
		ids, released = append(ids, c.revoked...), append(released, c.released...)
	}
	return true, ids, released, nil
}

// RevokeDeviceWithOwn atomically retires any active own-device membership for
// deviceID's key thumbprint and revokes the device and all its sessions in ONE
// SQLite transaction. Distinguishes sql.ErrNoRows from storage errors so a
// failed own-device lookup never silently leaves membership intact.
func (s *Store) RevokeDeviceWithOwn(deviceID string, at int64, backendID string) (DeviceRevocation, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var keyThumbprint sql.NullString
	err = tx.QueryRow(`SELECT key_thumbprint FROM devices WHERE id = ?`, deviceID).Scan(&keyThumbprint)
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceRevocation{}, nil
	}
	if err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: read key: %w", err)
	}

	var ownRetired bool
	var ownSessionIDs, ownReleased []string
	if keyThumbprint.Valid && keyThumbprint.String != "" {
		var raw string
		err = tx.QueryRow(`SELECT member FROM own_devices WHERE key_thumbprint = ?`, keyThumbprint.String).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return DeviceRevocation{}, fmt.Errorf("store: revoke device: read own device: %w", err)
		}
		if err == nil {
			var member owndevices.Member
			if err := json.Unmarshal([]byte(raw), &member); err != nil {
				return DeviceRevocation{}, fmt.Errorf("store: revoke device: decode own device: %w", err)
			}
			if !member.Removed {
				member.Removed = true
				ownRetired, ownSessionIDs, ownReleased, err = mergeOwnDevicesTx(tx, []owndevices.Member{member}, at, backendID)
				if err != nil {
					return DeviceRevocation{}, fmt.Errorf("store: revoke device: retire own device: %w", err)
				}
			}
		}
	}

	revoked, err := revokeDeviceTx(tx, deviceID, at)
	if err != nil {
		return DeviceRevocation{}, err
	}
	if err := tx.Commit(); err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: commit: %w", err)
	}
	revoked.OwnRetired = ownRetired
	revoked.SessionIDs = mergeUniqueStrings(ownSessionIDs, revoked.SessionIDs)
	revoked.ReleasedThreads = mergeUniqueStrings(ownReleased, revoked.ReleasedThreads)
	return revoked, nil
}

func mergeUniqueStrings(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range b {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

// RegisterOwnDevice changes metadata only, never membership or removal state.
func (s *Store) RegisterOwnDevice(m owndevices.Member) (err error) {
	if e := owndevices.Validate(m); e != nil {
		return e
	}
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer rollbackTx(tx, "store: register own device", &err)
	var raw string
	e = tx.QueryRow(`SELECT member FROM own_devices WHERE key_thumbprint=? AND removed=0`, m.KeyThumbprint).Scan(&raw)
	if e != nil {
		return e
	}
	var old owndevices.Member
	if e = json.Unmarshal([]byte(raw), &old); e != nil {
		return e
	}
	if old.BackendID != "" && old.BackendID != m.BackendID {
		return errors.New("a device cannot change its backend identity")
	}
	var count int
	if m.BackendID != "" {
		e = tx.QueryRow(`SELECT count(*) FROM own_devices WHERE json_extract(member,'$.backendId')=? AND key_thumbprint<>? AND removed=0`, m.BackendID, m.KeyThumbprint).Scan(&count)
		if e != nil {
			return e
		}
		if count > 0 {
			return errors.New("backend identity already belongs to another device")
		}
	}
	m.Generation, m.Removed = old.Generation, false
	if m.DeviceClass == "" {
		m.DeviceClass = old.DeviceClass
	}
	if reflect.DeepEqual(m, old) {
		return nil
	}
	if e = writeOwnDevice(tx, m); e != nil {
		return e
	}
	return tx.Commit()
}

// AdmitOwnPairing is restart-safe: the personal invitation is durable evidence
// of human approval; introductions may only use a still-active generation.
func (s *Store) AdmitOwnPairing(link PairingLink) (err error) {
	if link.Purpose == "" {
		return nil
	}
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer rollbackTx(tx, "store: admit own pairing", &err)
	if e = admitOwnPairingTx(tx, link); e != nil {
		return e
	}
	return tx.Commit()
}

// ErrOwnAdmissionRefused reports a personal pairing whose membership is no
// longer admissible; a retry cannot change that answer.
var ErrOwnAdmissionRefused = errors.New("store: personal pairing admission refused")

// admitOwnPairingTx is AdmitOwnPairing's statements, in tx.
func admitOwnPairingTx(tx *sql.Tx, link PairingLink) error {
	if link.Purpose == "" {
		return nil
	}
	var confirmed int64
	e := tx.QueryRow(`SELECT confirmed_at FROM pairing_links WHERE id=? AND confirmed_at IS NOT NULL AND canceled_at IS NULL`, link.ID).Scan(&confirmed)
	if e != nil {
		return e
	}
	var exists int
	e = tx.QueryRow(`SELECT count(*) FROM own_device_sessions WHERE session_id=?`, link.SessionID).Scan(&exists)
	if e != nil || exists > 0 {
		return e
	}
	var m owndevices.Member
	var raw string
	e = tx.QueryRow(`SELECT member FROM own_devices WHERE key_thumbprint=?`, link.KeyThumbprint).Scan(&raw)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if e == nil {
		if e = json.Unmarshal([]byte(raw), &m); e != nil {
			return e
		}
	}
	if link.Purpose == "own-introduction" {
		if m.Removed || m.Generation != link.MemberGeneration {
			return fmt.Errorf("%w: own-device introduction is no longer authorized", ErrOwnAdmissionRefused)
		}
		var active int
		e = tx.QueryRow(`SELECT count(*) FROM own_devices WHERE key_thumbprint=? AND removed=0`, link.SponsorKey).Scan(&active)
		if e != nil {
			return e
		}
		if active != 1 {
			return fmt.Errorf("%w: own-device sponsor was removed", ErrOwnAdmissionRefused)
		}
	} else {
		if m.KeyThumbprint == "" {
			var count int
			if e = tx.QueryRow(`SELECT count(*) FROM own_devices`).Scan(&count); e != nil {
				return e
			}
			if count >= owndevices.MaxMembers {
				return fmt.Errorf("%w: too many own devices", ErrOwnAdmissionRefused)
			}
			m = owndevices.Member{KeyThumbprint: link.KeyThumbprint, Generation: 1}
			if e = tx.QueryRow(`SELECT label,class FROM devices WHERE id=?`, link.DeviceID).Scan(&m.Name, &m.DeviceClass); e != nil {
				return e
			}
		}
		if link.MemberGeneration < 1 || m.Generation > link.MemberGeneration || (m.Removed && m.Generation >= link.MemberGeneration) {
			return fmt.Errorf("%w: personal pairing admission was superseded", ErrOwnAdmissionRefused)
		}
		m.Generation = link.MemberGeneration
		m.Removed = false
		if e = writeOwnDevice(tx, m); e != nil {
			return e
		}
	}
	_, e = tx.Exec(`INSERT INTO own_device_sessions(session_id,key_thumbprint,generation) VALUES(?,?,?)`, link.SessionID, link.KeyThumbprint, m.Generation)
	return e
}

func (s *Store) PairingLinkByTokenHash(hash []byte) (PairingLink, error) {
	return scanPairingLink(s.reader().QueryRow(`SELECT `+pairingLinkColumns+` FROM pairing_links WHERE token_hash=?`, hash))
}

// RetireOwnIntroductions replaces only enrollments whose first renewal was never
// acknowledged. A completed independent session is never revoked by a retry.
// The revocation releases the spawn links of the devices it leaves with no
// unrevoked session here, and released names their threads (session_end.go).
func (s *Store) RetireOwnIntroductions(key string, at int64) (ids, released []string, e error) {
	tx, e := s.db.Begin()
	if e != nil {
		return nil, nil, e
	}
	defer rollbackTx(tx, "store: retire own introductions", &e)
	canceled, e := cancelPairingLinksTx(tx, at, `purpose='own-introduction' AND expected_key=? AND NOT EXISTS(SELECT 1 FROM refresh_secrets r WHERE r.session_id=pairing_links.session_id AND r.consumed_at IS NOT NULL)`, key)
	if e != nil {
		return nil, nil, e
	}
	ids, released, e = endSessionsTx(tx, revokeSessions, at, nil, `id IN(SELECT session_id FROM pairing_links WHERE purpose='own-introduction' AND expected_key=? AND canceled_at IS NOT NULL)`, key)
	if e != nil {
		return nil, nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, nil, e
	}
	return append(ids, canceled.revoked...), append(released, canceled.released...), nil
}

// prepareOwnPairing freezes the generation authorized by this human approval.
// Crash recovery may finish that admission, never invent a newer restoration.
func prepareOwnPairing(db sqlExecutor, id string) error {
	_, e := db.Exec(`UPDATE pairing_links SET member_generation=COALESCE((SELECT generation+removed FROM own_devices WHERE key_thumbprint=pairing_links.key_thumbprint),1) WHERE id=? AND purpose='own-device' AND confirmed_at IS NULL AND canceled_at IS NULL`, id)
	return e
}
func (s *Store) IncompleteOwnAdmissions() (_ []PairingLink, err error) {
	rows, e := s.reader().Query(`SELECT ` + pairingLinkColumns + ` FROM pairing_links WHERE purpose<>'' AND confirmed_at IS NOT NULL AND canceled_at IS NULL AND session_id NOT IN(SELECT session_id FROM own_device_sessions) AND session_id IN(SELECT id FROM sessions WHERE revoked_at IS NULL)`)
	if e != nil {
		return nil, e
	}
	defer closeRows(rows, "store: incomplete own admissions", &err)
	out := []PairingLink{}
	for rows.Next() {
		link, e := scanPairingLink(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, link)
	}
	return out, rows.Err()
}
