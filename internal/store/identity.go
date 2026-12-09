package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"agent-overflow/internal/secret"
)

// Identity rows (migration v79). Persistence only: this package validates
// what SQLite can state — presence, uniqueness, the CHECK'd value sets —
// and leaves the meaning of a scope, a binding class, or an audit event
// to internal/identity, which is the layer that mints and verifies them.
//
// Every read and write here names its principal explicitly. There is no
// accessor that answers "the user", and the one accessor that resolves a
// user by ROLE (EnsureOwnerUser) exists solely for first boot and says so.
// That is what keeps a hub deployment with many accounts from inheriting a
// single-owner assumption baked into a query nobody re-read
// (docs/specs/remote-access.md §16 phase 2).

// Timestamps that mean "has not happened yet" are stored NULL and read as
// 0. Callers compare against zero; nothing in this package distinguishes
// "never revoked" from "revoked at the epoch", and nothing should.

// UserRoleOwner and UserRoleMember are the two values `users.role` may
// hold. Owner is the first-boot account and at most one row may carry it
// (partial unique index `idx_users_single_owner`); every later account is
// a member. The role is not a permission — scopes are — it only records
// which account bootstrapped this backend.
const (
	UserRoleOwner  = "owner"
	UserRoleMember = "member"
)

// User is one account.
type User struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
	CreatedAt   int64  `json:"createdAt"`
	// DisabledAt is 0 for an active account. A disabled account keeps its
	// rows — sessions, audit history, attribution on every thread it
	// started — which deleting it would take with them.
	DisabledAt int64 `json:"disabledAt,omitempty"`
}

// Device is one client instance: this desktop, this browser profile, this
// phone, a peer backend.
type Device struct {
	ID       string `json:"id"`
	UserID   string `json:"userId"`
	Label    string `json:"label"`
	Class    string `json:"class"`
	Platform string `json:"platform"`
	// KeyThumbprint and PasskeyCredentialID are the two proof-of-possession
	// slots. Empty means the device has not registered that factor; both
	// are filled by later phases and both are unique across devices when
	// present, so one key can never name two devices.
	KeyThumbprint       string `json:"keyThumbprint,omitempty"`
	PasskeyCredentialID string `json:"passkeyCredentialId,omitempty"`
	// ProofKind is how KeyThumbprint may be presented (migration v81).
	// `bearer` compares the thumbprint as a string; `key` accepts only a
	// signed proof over the request, and the thumbprint is then the RFC
	// 7638 thumbprint of the public key that signed it. Empty reads as
	// `bearer` for a row written before the column existed, which is what
	// the column DEFAULT already guarantees.
	//
	// The value set is closed and mirrored by the schema CHECK;
	// internal/identity declares the names and cross-checks both.
	ProofKind string `json:"proofKind,omitempty"`
	// Channel names a device the backend mints for ITSELF rather than one
	// a person paired: today only the local page channel (v80). Empty for
	// every paired device, and uniquely indexed when present, so a channel
	// resolves to the same row on every boot instead of accumulating one
	// device per launch.
	Channel string `json:"channel,omitempty"`
	// StepUpPublicKey, StepUpKeyThumbprint, StepUpKeyLevel, and
	// StepUpEnrolledAt record an optional hardware-backed EC P-256 step-up
	// signing key enrolled by a native shell (migration v182). Empty/0 when
	// unenrolled. Cleared atomically when the device is revoked so restoring
	// a revoked device never revives an earlier step-up key.
	StepUpPublicKey     string `json:"stepUpPublicKey,omitempty"`
	StepUpKeyThumbprint string `json:"stepUpKeyThumbprint,omitempty"`
	StepUpKeyLevel      string `json:"stepUpKeyLevel,omitempty"`
	StepUpEnrolledAt    int64  `json:"stepUpEnrolledAt,omitempty"`
	CreatedAt           int64  `json:"createdAt"`
	LastSeenAt          int64  `json:"lastSeenAt,omitempty"`
	RevokedAt           int64  `json:"revokedAt,omitempty"`
}

// Session binds a device to a user with a scope set for a bounded window.
// The row is the authoritative half of a credential; the signed claims
// that travel with it are the other half, and a presentation is valid only
// when both agree (§3).
type Session struct {
	ID           string   `json:"id"`
	UserID       string   `json:"userId"`
	DeviceID     string   `json:"deviceId"`
	BindingClass string   `json:"bindingClass"`
	Scopes       []string `json:"scopes"`
	// SigningKeyID names the key whose MAC the claims carry. Sessions
	// cascade with their key: dropping a key retires everything it minted.
	SigningKeyID string `json:"signingKeyId"`
	CreatedAt    int64  `json:"createdAt"`
	ExpiresAt    int64  `json:"expiresAt"`
	RevokedAt    int64  `json:"revokedAt,omitempty"`
	LastSeenAt   int64  `json:"lastSeenAt,omitempty"`
	// ActivatedAt is 0 while a session is still waiting for the owner to
	// confirm the pairing verification number (v80). Every directly minted
	// session carries the moment it was created, because nothing gates it.
	ActivatedAt int64 `json:"activatedAt,omitempty"`
	// DeviceRevokedAt is the DEVICE row's revocation stamp, joined in by
	// every read (sessionSelect). Derived, never written: the session
	// write ignores whatever a caller puts here.
	//
	// It rides on the session because "live" is the conjunction of both
	// rows and one predicate has to be able to answer it. A session whose
	// device was revoked is exactly as unusable as one revoked itself, and
	// a second check somewhere else is one a later call path forgets —
	// the same argument ActivatedAt already carries.
	DeviceRevokedAt int64 `json:"deviceRevokedAt,omitempty"`
}

// Live reports whether this row would admit a presentation at now (Unix
// millis) — activated, neither it nor its device revoked, not past its
// expiry. The claims still have to verify separately; this answers the row
// half only.
//
// All four are checked HERE rather than at the call sites that care,
// because a session awaiting confirmation, a session whose device the
// owner revoked, and a revoked session are equally unusable and must be
// refused by the same predicate. A second check somewhere else is one a
// later call path forgets.
//
// The device half is spec §2's "Revocation is absolute": a session row
// that outlives its device's revocation is inert by definition rather than
// a standing credential, whatever produced it.
func (s Session) Live(now int64) bool {
	return s.admitted() && !s.Expired(now)
}

// Usable reports whether this row lets its device in at now by either way
// a device has: presenting its access (Live), or, once that access ran
// out, renewing it, which renewable says the session can (an unspent,
// unexpired refresh secret, the secret identity's renewal rotates).
func (s Session) Usable(renewable bool, now int64) bool {
	return s.Live(now) || (s.admitted() && renewable)
}

// admitted is Live without the expiry: activated, and neither the session
// nor its device revoked.
func (s Session) admitted() bool {
	return s.ActivatedAt != 0 && s.RevokedAt == 0 && s.DeviceRevokedAt == 0
}

// ProcessBound reports whether the session uses the local boot credential.
func (s Session) ProcessBound() bool { return s.BindingClass == "loopback-only" && s.ExpiresAt == 0 }

// Expired checks timed access. Only an explicit local lifetime has no deadline.
func (s Session) Expired(now int64) bool { return !s.ProcessBound() && s.ExpiresAt <= now }

// AwaitingConfirmation reports whether this row exists but has not been
// confirmed yet, which is the one refusal `Live` produces that has an
// action attached: confirm the verification number on the device that
// minted the pairing link.
//
// A revoked device has no such action — restoring it and redeeming a fresh
// link is a different exchange — so it answers false there too.
func (s Session) AwaitingConfirmation() bool {
	return s.ActivatedAt == 0 && s.RevokedAt == 0 && s.DeviceRevokedAt == 0
}

// SigningKey is one HMAC secret the claims codec signs and verifies with.
// The active key is the newest row; older rows stay so credentials minted
// under them keep verifying until they are deliberately dropped.
type SigningKey struct {
	ID        string
	Secret    *secret.Bytes
	CreatedAt int64
}

// AuthAuditEntry is one credential event. Append-only: a BEFORE UPDATE
// trigger aborts any rewrite, so the history of what was minted, refused,
// and revoked cannot be edited after the fact. Rows are pruned by age
// order (see pruneAuthAudit) rather than rewritten.
//
// UserID / DeviceID / SessionID are attribution, not foreign keys: the
// record of a revocation matters most once the device row is gone.
type AuthAuditEntry struct {
	ID        int64  `json:"id"`
	At        int64  `json:"at"`
	Event     string `json:"event"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason,omitempty"`
	UserID    string `json:"userId,omitempty"`
	DeviceID  string `json:"deviceId,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	Peer      string `json:"peer,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// AuthAuditOutcomeAllowed / AuthAuditOutcomeRefused are the CHECK'd values
// of `auth_audit.outcome`.
const (
	AuthAuditOutcomeAllowed = "allowed"
	AuthAuditOutcomeRefused = "refused"
)

// maxAuthAuditRows bounds lifecycle and session-attributed audit rows.
const maxAuthAuditRows = 10000

// maxUnauthRefusalAuditRows bounds unauthenticated refusal rows (refusals
// with no user, device, or session attribution, excluding real-link
// pairing-refused entries that carry a link ID in detail) independently of
// lifecycle and attributed audit rows so unauthenticated probes on any auth
// route can never displace grants, revocations, or fill the 50-row Access
// overview.
const (
	maxUnauthRefusalAuditRows   = 20
	unauthRefusalAuditPredicate = `(outcome = 'refused' AND user_id = '' AND device_id = '' AND session_id = '' AND (event != 'pairing-refused' OR detail = ''))`
)

func isUnauthRefusalAudit(entry AuthAuditEntry) bool {
	if entry.Outcome != AuthAuditOutcomeRefused || entry.UserID != "" || entry.DeviceID != "" || entry.SessionID != "" {
		return false
	}
	return entry.Event != "pairing-refused" || entry.Detail == ""
}

// authAuditPruneEvery is how often an append also prunes. Pruning on every
// insert would put a second statement on every credential event for a
// table that grows one row at a time; every 64th insert bounds the table
// to maxAuthAuditRows + 63 while paying the DELETE once per 64 events.
const authAuditPruneEvery = 64

const userColumns = `id, display_name, role, created_at, disabled_at`

const deviceColumns = `id, user_id, label, class, platform, key_thumbprint,
	passkey_credential_id, channel, created_at, last_seen_at, revoked_at, proof_kind,
	step_up_public_key, step_up_key_thumbprint, step_up_key_level, step_up_enrolled_at`

// sessionSelect is the ONE way a session row is read, and the join is
// load-bearing: a session's liveness is the conjunction of its own row and
// its DEVICE's (docs/specs/remote-access.md §2, "Revocation is absolute"),
// so the device's revocation stamp travels with every row rather than
// being a second read each caller has to remember.
//
// INNER JOIN is total — `sessions.device_id` is `NOT NULL REFERENCES
// devices(id)` and the connection enforces foreign keys (dsn.go) — so it
// drops nothing. A query that reached `sessions` without it would fail to
// scan rather than silently report every device as live, which is what
// makes the column count the enforcement.
const sessionSelect = `SELECT s.id, s.user_id, s.device_id, s.binding_class, s.scopes,
	s.signing_key_id, s.created_at, s.expires_at, s.revoked_at, s.last_seen_at,
	s.activated_at, d.revoked_at
	FROM sessions s JOIN devices d ON d.id = s.device_id`

const authAuditColumns = `id, at, event, outcome, reason, user_id, device_id,
	session_id, peer, detail`

// ErrIdentityFieldRequired is returned when a write is missing a value the
// row cannot be meaningful without. It is a caller bug, not a data state,
// and it is checked in Go because SQLite's NOT NULL accepts the empty
// string.
var ErrIdentityFieldRequired = errors.New("store: identity field required")

// EnsureOwnerUser returns the owner account, creating it on first boot.
//
// This is the ONLY place a user is resolved by role, and it exists so the
// first pairing has something to bind to. Every other read takes an
// explicit user id. Concurrency-safe by construction: the insert races
// against the partial unique index, and a loser re-reads the winner's row
// rather than reporting a conflict.
func (s *Store) EnsureOwnerUser(displayName string) (User, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return User{}, fmt.Errorf("%w: owner display name", ErrIdentityFieldRequired)
	}
	if user, err := s.ownerUser(); err == nil {
		return user, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return User{}, err
	}
	_, err := s.db.Exec(
		`INSERT INTO users (id, display_name, role, created_at, disabled_at)
		 VALUES (?, ?, ?, ?, NULL)
		 ON CONFLICT DO NOTHING`,
		uuid.NewString(), displayName, UserRoleOwner, nowMillis(),
	)
	if err != nil {
		return User{}, fmt.Errorf("store: create owner user: %w", err)
	}
	return s.ownerUser()
}

func (s *Store) ownerUser() (User, error) {
	return scanUser(s.reader().QueryRow(
		`SELECT ` + userColumns + ` FROM users WHERE role = '` + UserRoleOwner + `'`))
}

// CreateUser adds a member account. Team sharing mints these; nothing
// about the schema or these accessors treats them as second-class.
func (s *Store) CreateUser(displayName string) (User, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return User{}, fmt.Errorf("%w: user display name", ErrIdentityFieldRequired)
	}
	user := User{
		ID:          uuid.NewString(),
		DisplayName: displayName,
		Role:        UserRoleMember,
		CreatedAt:   nowMillis(),
	}
	if _, err := s.db.Exec(
		`INSERT INTO users (id, display_name, role, created_at, disabled_at)
		 VALUES (?, ?, ?, ?, NULL)`,
		user.ID, user.DisplayName, user.Role, user.CreatedAt,
	); err != nil {
		return User{}, fmt.Errorf("store: create user: %w", err)
	}
	return user, nil
}

// GetUser reads one account by id. sql.ErrNoRows when it does not exist.
func (s *Store) GetUser(id string) (User, error) {
	return scanUser(s.reader().QueryRow(
		`SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

// ListUsers returns every account, oldest first.
func (s *Store) ListUsers() (_ []User, err error) {
	rows, err := s.reader().Query(
		`SELECT ` + userColumns + ` FROM users ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer closeRows(rows, "store: list users", &err)
	var out []User
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, user)
	}
	return out, rows.Err()
}

func scanUser(sc interface{ Scan(...any) error }) (User, error) {
	var user User
	var disabledAt sql.NullInt64
	if err := sc.Scan(&user.ID, &user.DisplayName, &user.Role, &user.CreatedAt, &disabledAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, err
		}
		return User{}, fmt.Errorf("store: scan user: %w", err)
	}
	user.DisabledAt = disabledAt.Int64
	return user, nil
}

// CreateDevice registers a client instance. The caller supplies the label,
// class, and platform; ids and stamps are minted here so two callers
// cannot disagree about them.
//
// The proof-of-possession slots start empty. A device without one is a
// device that has not yet presented a key, which every phase-2 client is.
func (s *Store) CreateDevice(userID, label, class, platform string) (Device, error) {
	if strings.TrimSpace(userID) == "" {
		return Device{}, fmt.Errorf("%w: device user id", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(label) == "" {
		return Device{}, fmt.Errorf("%w: device label", ErrIdentityFieldRequired)
	}
	device := Device{
		ID:        uuid.NewString(),
		UserID:    userID,
		Label:     strings.TrimSpace(label),
		Class:     class,
		Platform:  platform,
		CreatedAt: nowMillis(),
	}
	if _, err := s.db.Exec(
		`INSERT INTO devices (id, user_id, label, class, platform, key_thumbprint,
			passkey_credential_id, channel, created_at, last_seen_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, NULL, NULL, '', ?, 0, NULL)`,
		device.ID, device.UserID, device.Label, device.Class, device.Platform, device.CreatedAt,
	); err != nil {
		return Device{}, fmt.Errorf("store: create device: %w", err)
	}
	return device, nil
}

// EnsureChannelDevice resolves the one device row belonging to an implicit
// backend channel (v80 `devices.channel`), creating it on first boot.
// Idempotent, and safe against a concurrent boot of the same store: the
// insert names the channel, the partial unique index refuses the second
// one, and the loser re-reads the winner's row.
//
// Unlike CreateDevice this is a resolve, not a mint — the channel is a
// property of this backend, not of something a person paired, so two calls
// must answer the same device rather than two.
//
// A revoked channel device is returned as it is, revoked. Reviving it here
// would let a boot undo a deliberate revocation, and the caller is the one
// that knows whether re-minting is the right answer.
func (s *Store) EnsureChannelDevice(userID, channel, label, class, platform string) (Device, error) {
	if strings.TrimSpace(channel) == "" {
		return Device{}, fmt.Errorf("%w: device channel", ErrIdentityFieldRequired)
	}
	existing, err := s.deviceByChannel(channel)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Device{}, err
	}
	if strings.TrimSpace(userID) == "" {
		return Device{}, fmt.Errorf("%w: device user id", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(label) == "" {
		return Device{}, fmt.Errorf("%w: device label", ErrIdentityFieldRequired)
	}
	device := Device{
		ID:        uuid.NewString(),
		UserID:    userID,
		Label:     strings.TrimSpace(label),
		Class:     class,
		Platform:  platform,
		Channel:   channel,
		CreatedAt: nowMillis(),
	}
	if _, err := s.db.Exec(
		`INSERT INTO devices (id, user_id, label, class, platform, key_thumbprint,
			passkey_credential_id, channel, created_at, last_seen_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, NULL, NULL, ?, ?, 0, NULL)`,
		device.ID, device.UserID, device.Label, device.Class, device.Platform,
		device.Channel, device.CreatedAt,
	); err != nil {
		// A concurrent boot won the unique index. Its row is as good as
		// ours would have been, so read it rather than reporting a
		// conflict nobody can act on.
		if raced, readErr := s.deviceByChannel(channel); readErr == nil {
			return raced, nil
		}
		return Device{}, fmt.Errorf("store: ensure channel device: %w", err)
	}
	return device, nil
}

func (s *Store) deviceByChannel(channel string) (Device, error) {
	return scanDevice(s.reader().QueryRow(
		`SELECT `+deviceColumns+` FROM devices WHERE channel = ? AND channel <> ''`, channel))
}

// NewPairedDevice builds the row of a device that already holds a key, for
// the transaction that writes it together with the session it was created
// for (DeviceSession). The thumbprint is in the same INSERT as the row, so a
// thumbprint that loses the unique index to a concurrent redemption refuses
// the whole write.
func NewPairedDevice(userID, label, class, platform, thumbprint, proofKind string) (Device, error) {
	if strings.TrimSpace(userID) == "" {
		return Device{}, fmt.Errorf("%w: device user id", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(label) == "" {
		return Device{}, fmt.Errorf("%w: device label", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(thumbprint) == "" {
		return Device{}, fmt.Errorf("%w: device key thumbprint", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(proofKind) == "" {
		return Device{}, fmt.Errorf("%w: device proof kind", ErrIdentityFieldRequired)
	}
	device := Device{
		ID:            uuid.NewString(),
		UserID:        userID,
		Label:         strings.TrimSpace(label),
		Class:         class,
		Platform:      platform,
		KeyThumbprint: thumbprint,
		ProofKind:     proofKind,
		CreatedAt:     nowMillis(),
	}
	return device, nil
}

func insertPairedDevice(db sqlExecutor, device Device) error {
	if _, err := db.Exec(
		`INSERT INTO devices (id, user_id, label, class, platform, key_thumbprint,
			passkey_credential_id, channel, created_at, last_seen_at, revoked_at, proof_kind)
		 VALUES (?, ?, ?, ?, ?, ?, NULL, '', ?, 0, NULL, ?)`,
		device.ID, device.UserID, device.Label, device.Class, device.Platform,
		device.KeyThumbprint, device.CreatedAt, device.ProofKind,
	); err != nil {
		return fmt.Errorf("store: create paired device: %w", err)
	}
	return nil
}

// DeviceByKeyThumbprint resolves a device from the public key it presented.
// sql.ErrNoRows when no device holds it, which is the ordinary answer for a
// device pairing for the first time.
func (s *Store) DeviceByKeyThumbprint(thumbprint string) (Device, error) {
	if strings.TrimSpace(thumbprint) == "" {
		return Device{}, sql.ErrNoRows
	}
	return scanDevice(s.reader().QueryRow(
		`SELECT `+deviceColumns+` FROM devices
		  WHERE key_thumbprint = ? AND key_thumbprint IS NOT NULL`, thumbprint))
}

// RelabelDevice rewrites the label and platform a device reports for
// itself. Called when a known key re-pairs: the machine may have been
// renamed or moved to another OS since, and the row should say what the
// device says.
func (s *Store) RelabelDevice(deviceID, label, platform string) error {
	return relabelDevice(s.db, deviceID, label, platform)
}

func relabelDevice(db sqlExecutor, deviceID, label, platform string) error {
	if strings.TrimSpace(label) == "" {
		return fmt.Errorf("%w: device label", ErrIdentityFieldRequired)
	}
	result, err := db.Exec(
		`UPDATE devices SET label = ?, platform = ? WHERE id = ?`,
		strings.TrimSpace(label), platform, deviceID)
	if err != nil {
		return fmt.Errorf("store: relabel device: %w", err)
	}
	return requireRowsAffected(result, "store: relabel device")
}

// GetDevice reads one device by id. sql.ErrNoRows when it does not exist.
func (s *Store) GetDevice(id string) (Device, error) {
	return scanDevice(s.reader().QueryRow(
		`SELECT `+deviceColumns+` FROM devices WHERE id = ?`, id))
}

// ListDevicesForUser returns one account's devices, oldest first,
// including revoked ones — the device list is also the revocation history
// a person reads to check that a lost laptop really is off.
func (s *Store) ListDevicesForUser(userID string) (_ []Device, err error) {
	rows, err := s.reader().Query(
		`SELECT `+deviceColumns+` FROM devices WHERE user_id = ? ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list devices: %w", err)
	}
	defer closeRows(rows, "store: list devices", &err)
	var out []Device
	for rows.Next() {
		device, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, device)
	}
	return out, rows.Err()
}

// SetDeviceKeyThumbprint records the device's public-key thumbprint. The
// column is uniquely indexed, so a thumbprint already naming another
// device is refused by SQLite rather than silently moved.
func (s *Store) SetDeviceKeyThumbprint(deviceID, thumbprint string) error {
	if strings.TrimSpace(thumbprint) == "" {
		return fmt.Errorf("%w: device key thumbprint", ErrIdentityFieldRequired)
	}
	result, err := s.db.Exec(
		`UPDATE devices SET key_thumbprint = ? WHERE id = ?`, thumbprint, deviceID)
	if err != nil {
		return fmt.Errorf("store: set device key thumbprint: %w", err)
	}
	return requireRowsAffected(result, "store: set device key thumbprint")
}

// SetDevicePasskeyCredential records the device's passkey credential id,
// under the same uniqueness rule as the key thumbprint.
func (s *Store) SetDevicePasskeyCredential(deviceID, credentialID string) error {
	if strings.TrimSpace(credentialID) == "" {
		return fmt.Errorf("%w: device passkey credential id", ErrIdentityFieldRequired)
	}
	result, err := s.db.Exec(
		`UPDATE devices SET passkey_credential_id = ? WHERE id = ?`, credentialID, deviceID)
	if err != nil {
		return fmt.Errorf("store: set device passkey credential: %w", err)
	}
	return requireRowsAffected(result, "store: set device passkey credential")
}

// SetDeviceStepUpKeyForLiveSession records a device's hardware-backed step-up
// public key only while the device is unrevoked, non-channel, and the named
// session is live on that device. Returns false when the device or session is
// no longer live.
func (s *Store) SetDeviceStepUpKeyForLiveSession(deviceID, sessionID, publicKeyJWK, thumbprint, level string, now int64) (bool, error) {
	if strings.TrimSpace(deviceID) == "" || strings.TrimSpace(sessionID) == "" {
		return false, fmt.Errorf("%w: device and session id", ErrIdentityFieldRequired)
	}
	if strings.TrimSpace(publicKeyJWK) == "" || strings.TrimSpace(thumbprint) == "" || strings.TrimSpace(level) == "" {
		return false, fmt.Errorf("%w: device step-up key metadata", ErrIdentityFieldRequired)
	}
	result, err := s.db.Exec(
		`UPDATE devices
		    SET step_up_public_key = ?,
		        step_up_key_thumbprint = ?,
		        step_up_key_level = ?,
		        step_up_enrolled_at = ?
		  WHERE id = ?
		    AND class = 'phone'
		    AND revoked_at IS NULL
		    AND channel = ''
		    AND COALESCE(key_thumbprint, '') != ?
		    AND EXISTS (
		        SELECT 1 FROM sessions s
		         WHERE s.id = ?
		           AND s.device_id = devices.id
		           AND s.activated_at != 0
		           AND s.revoked_at IS NULL
		           AND ((s.binding_class = 'loopback-only' AND s.expires_at IS NULL) OR s.expires_at > ?)
		    )`,
		publicKeyJWK, thumbprint, level, now, deviceID, thumbprint, sessionID, now,
	)
	if err != nil {
		return false, fmt.Errorf("store: set device step-up key: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: set device step-up key: rows affected: %w", err)
	}
	return rows > 0, nil
}

// ClearDeviceStepUpKey removes any enrolled hardware step-up key from deviceID
// and reports whether a key was cleared.
func (s *Store) ClearDeviceStepUpKey(deviceID string) (bool, error) {
	result, err := s.db.Exec(
		`UPDATE devices
		    SET step_up_public_key = NULL,
		        step_up_key_thumbprint = NULL,
		        step_up_key_level = NULL,
		        step_up_enrolled_at = NULL
		  WHERE id = ?
		    AND (step_up_public_key IS NOT NULL OR step_up_key_thumbprint IS NOT NULL OR step_up_key_level IS NOT NULL OR step_up_enrolled_at IS NOT NULL)`,
		deviceID,
	)
	if err != nil {
		return false, fmt.Errorf("store: clear device step-up key: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: clear device step-up key: rows affected: %w", err)
	}
	return rows > 0, nil
}

// TouchDevice advances last_seen_at, reporting whether it moved. The
// change predicate keeps a repeat presentation within the same
// millisecond from writing a page.
func (s *Store) TouchDevice(deviceID string, at int64) (bool, error) {
	result, err := s.db.Exec(
		`UPDATE devices SET last_seen_at = ? WHERE id = ? AND last_seen_at IS NOT ?`,
		at, deviceID, at)
	if err != nil {
		return false, fmt.Errorf("store: touch device: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: touch device: rows affected: %w", err)
	}
	return rows > 0, nil
}

// DeviceRevocation is what one RevokeDevice actually did.
type DeviceRevocation struct {
	// DeviceMoved is false when the device row was already revoked — or
	// does not exist. A revoke that moved nothing is not a failure; it is
	// the answer a caller has to be able to report honestly.
	DeviceMoved bool
	// SessionIDs are the sessions this call revoked. Never a subset: it is
	// every un-revoked session the device held at this instant, whether or
	// not the device row itself moved.
	SessionIDs []string
	// ReleasedThreads are the threads whose spawn link the device owned,
	// released in the same transaction (session_end.go): a computer that
	// lost its access owns nothing here.
	ReleasedThreads []string
	// OwnRetired reports whether this revocation also retired an active
	// own-device membership in the same transaction.
	OwnRetired bool
}

// RevokeDevice marks a device revoked, revokes every session it still
// holds and releases every spawn link it owns, in ONE transaction,
// returning what moved.
//
// The two halves cannot be separate calls. A device marked revoked whose
// sessions are still live is a credential that keeps working, and a caller
// that has to remember the second write is one forgotten call site away
// from exactly that. The returned ids are what the live-session registry
// force-closes, so a partial write cannot leave a connection open under a
// credential the database says is dead.
//
// **An already-revoked device still gets swept.** The device UPDATE's row
// count says whether the DEVICE moved and nothing more; it is deliberately
// not a reason to skip the sessions. This function used to return early
// there, on the theory that a prior revocation had already closed
// everything — which made every later revoke a silent no-op and left one
// session on a revoked device reachable by nothing (incident 2026-08-31).
// It is the same doctrine RevokeSession already carries: a credential that
// survived a first revocation is exactly the one worth revoking again.
//
// A device id that names no row answers an empty result rather than an
// error. There is nothing to revoke and nothing to say about it.
func (s *Store) RevokeDevice(deviceID string, at int64) (DeviceRevocation, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	revoked, err := revokeDeviceTx(tx, deviceID, at)
	if err != nil {
		return DeviceRevocation{}, err
	}
	if err := tx.Commit(); err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: commit: %w", err)
	}
	return revoked, nil
}

func revokeDeviceTx(tx *sql.Tx, deviceID string, at int64) (DeviceRevocation, error) {
	result, err := tx.Exec(
		`UPDATE devices
		    SET revoked_at = ?,
		        step_up_public_key = NULL,
		        step_up_key_thumbprint = NULL,
		        step_up_key_level = NULL,
		        step_up_enrolled_at = NULL
		  WHERE id = ? AND revoked_at IS NULL`, at, deviceID)
	if err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: %w", err)
	}
	moved, err := result.RowsAffected()
	if err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: rows affected: %w", err)
	}
	if moved == 0 {
		// Sweep any residual step-up key even on a re-revoke so restoring a
		// revoked device can never revive an old key.
		if _, err := tx.Exec(
			`UPDATE devices
			    SET step_up_public_key = NULL,
			        step_up_key_thumbprint = NULL,
			        step_up_key_level = NULL,
			        step_up_enrolled_at = NULL
			  WHERE id = ?
			    AND (step_up_public_key IS NOT NULL OR step_up_key_thumbprint IS NOT NULL OR step_up_key_level IS NOT NULL OR step_up_enrolled_at IS NOT NULL)`,
			deviceID,
		); err != nil {
			return DeviceRevocation{}, fmt.Errorf("store: revoke device clear step-up key: %w", err)
		}
	}

	// The device itself is checked whether or not a session moved, so a
	// re-revoke also releases a link a previous one left.
	sessionIDs, released, err := endSessionsTx(tx, revokeSessions, at, []string{deviceID}, `device_id = ?`, deviceID)
	if err != nil {
		return DeviceRevocation{}, fmt.Errorf("store: revoke device: %w", err)
	}
	return DeviceRevocation{DeviceMoved: moved > 0, SessionIDs: sessionIDs, ReleasedThreads: released}, nil
}

// RestoreDevice clears a device's revocation, reporting whether a row
// moved. Only the device row: its sessions stay revoked, because a
// restore re-admits the KEY to pairing, never a credential that was
// withdrawn — the device still has to redeem a fresh owner-minted link
// and pass the verification number to hold one again.
func (s *Store) RestoreDevice(deviceID string) (bool, error) {
	result, err := s.db.Exec(
		`UPDATE devices SET revoked_at = NULL WHERE id = ? AND revoked_at IS NOT NULL`, deviceID)
	if err != nil {
		return false, fmt.Errorf("store: restore device: %w", err)
	}
	moved, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: restore device: rows affected: %w", err)
	}
	return moved > 0, nil
}

// DeleteDevice removes a REVOKED device row and everything the schema
// hangs off it: its sessions cascade (`sessions.device_id ... ON DELETE
// CASCADE`), and their refresh secrets cascade behind those. Rows that
// only NAME the device by string — `auth_audit.device_id`,
// `pairing_links.device_id` — have no foreign key and stay, which is the
// point: the log is the record of what this backend admitted and
// withdrew, and deleting the device must not delete its history.
//
// The revoked-only guard is in the WHERE clause rather than in a caller,
// so it holds for every path and cannot lose a race with a restore. An
// un-revoked device answers false, the same shape a missing one does;
// the caller distinguishes them when it needs a sentence.
//
// The device's key thumbprint becomes free afterwards
// (`idx_devices_key_thumbprint` is unique over the surviving rows), so
// the same key may enroll again. That is the intent: re-pairing still
// costs an owner-minted link and the verification number.
//
// Its sessions are deleted first, through the one path that ends sessions
// (session_end.go), rather than by the cascade; released names the threads
// whose links that released.
func (s *Store) DeleteDevice(deviceID string) (deleted bool, released []string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, nil, fmt.Errorf("store: delete device: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, released, err = endSessionsTx(tx, deleteSessions, 0, nil,
		`device_id IN (SELECT id FROM devices WHERE id = ? AND revoked_at IS NOT NULL)`, deviceID); err != nil {
		return false, nil, fmt.Errorf("store: delete device: %w", err)
	}
	result, err := tx.Exec(
		`DELETE FROM devices WHERE id = ? AND revoked_at IS NOT NULL`, deviceID)
	if err != nil {
		return false, nil, fmt.Errorf("store: delete device: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, nil, fmt.Errorf("store: delete device: rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, nil, fmt.Errorf("store: delete device: commit: %w", err)
	}
	return rows > 0, released, nil
}

func scanDevice(sc interface{ Scan(...any) error }) (Device, error) {
	var device Device
	var thumbprint, passkey sql.NullString
	var stepUpKey, stepUpThumb, stepUpLevel sql.NullString
	var revokedAt, stepUpEnrolledAt sql.NullInt64
	if err := sc.Scan(
		&device.ID, &device.UserID, &device.Label, &device.Class, &device.Platform,
		&thumbprint, &passkey, &device.Channel, &device.CreatedAt, &device.LastSeenAt,
		&revokedAt, &device.ProofKind,
		&stepUpKey, &stepUpThumb, &stepUpLevel, &stepUpEnrolledAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Device{}, err
		}
		return Device{}, fmt.Errorf("store: scan device: %w", err)
	}
	device.KeyThumbprint = thumbprint.String
	device.PasskeyCredentialID = passkey.String
	device.RevokedAt = revokedAt.Int64
	device.StepUpPublicKey = stepUpKey.String
	device.StepUpKeyThumbprint = stepUpThumb.String
	device.StepUpKeyLevel = stepUpLevel.String
	device.StepUpEnrolledAt = stepUpEnrolledAt.Int64
	return device, nil
}

// encodeScopes renders a scope set as the JSON array the column holds. A
// nil or empty set encodes as `[]`, never as `null` or the empty string,
// so "this session was granted nothing" has exactly one spelling and a
// reader never has to branch on which.
func encodeScopes(scopes []string) (string, error) {
	if len(scopes) == 0 {
		return "[]", nil
	}
	buf, err := json.Marshal(scopes)
	if err != nil {
		return "", fmt.Errorf("store: encode session scopes: %w", err)
	}
	return string(buf), nil
}

// decodeScopes is strict. A blob that does not decode is an error, not an
// empty grant: silently reading a corrupt scope set as "no scopes" would
// turn a storage fault into a permissions answer, and a caller cannot tell
// the difference.
func decodeScopes(raw string) ([]string, error) {
	if raw == "" {
		return nil, fmt.Errorf("store: decode session scopes: empty blob")
	}
	var scopes []string
	if err := json.Unmarshal([]byte(raw), &scopes); err != nil {
		return nil, fmt.Errorf("store: decode session scopes: %w", err)
	}
	return scopes, nil
}

// InsertSigningKey persists one HMAC secret.
func (s *Store) InsertSigningKey(key SigningKey) error {
	if strings.TrimSpace(key.ID) == "" {
		return fmt.Errorf("%w: signing key id", ErrIdentityFieldRequired)
	}
	if key.Secret.Len() == 0 {
		return fmt.Errorf("%w: signing key secret", ErrIdentityFieldRequired)
	}
	if _, err := s.db.Exec(
		`INSERT INTO signing_keys (id, secret, created_at) VALUES (?, ?, ?)
		 ON CONFLICT(id) DO NOTHING`,
		key.ID, key.Secret.Reveal(), key.CreatedAt,
	); err != nil {
		return fmt.Errorf("store: insert signing key: %w", err)
	}
	return nil
}

// ActiveSigningKey returns the newest key, which is the one new claims are
// signed with. sql.ErrNoRows before first boot has minted one.
//
// Ordering breaks ties on id so two keys minted in the same millisecond
// still have one deterministic answer — otherwise two processes could
// disagree about which key is active and each would refuse the other's
// credentials.
func (s *Store) ActiveSigningKey() (SigningKey, error) {
	return scanSigningKey(s.reader().QueryRow(
		`SELECT id, secret, created_at FROM signing_keys ORDER BY created_at DESC, id DESC LIMIT 1`))
}

// SigningKeyByID reads the key a presentation names. sql.ErrNoRows means
// this backend does not hold that key, which is a refusal reason of its
// own — distinct from a signature that failed to verify.
func (s *Store) SigningKeyByID(id string) (SigningKey, error) {
	return scanSigningKey(s.reader().QueryRow(
		`SELECT id, secret, created_at FROM signing_keys WHERE id = ?`, id))
}

func scanSigningKey(sc interface{ Scan(...any) error }) (SigningKey, error) {
	var key SigningKey
	var raw []byte
	if err := sc.Scan(&key.ID, &raw, &key.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SigningKey{}, err
		}
		return SigningKey{}, fmt.Errorf("store: scan signing key: %w", err)
	}
	key.Secret = secret.Adopt(raw)
	return key, nil
}

// ReplaceRecoveryCodes writes a fresh set of hashed codes for one user and
// drops that user's unconsumed codes in the same transaction.
//
// One transaction because the two halves are one intent: re-minting must
// not leave the previous set usable, and a crash between the delete and
// the insert must not leave an account with no way back in. Consumed rows
// survive — they are the record that a code was spent, which is what makes
// a replay visibly a replay rather than an unknown code.
func (s *Store) ReplaceRecoveryCodes(userID string, hashes [][]byte, at int64) error {
	if strings.TrimSpace(userID) == "" {
		return fmt.Errorf("%w: recovery code user id", ErrIdentityFieldRequired)
	}
	if len(hashes) == 0 {
		return fmt.Errorf("%w: recovery code hashes", ErrIdentityFieldRequired)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: replace recovery codes: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`DELETE FROM recovery_codes WHERE user_id = ? AND consumed_at IS NULL`, userID,
	); err != nil {
		return fmt.Errorf("store: replace recovery codes: %w", err)
	}
	for _, hash := range hashes {
		if len(hash) == 0 {
			return fmt.Errorf("%w: recovery code hash", ErrIdentityFieldRequired)
		}
		if _, err := tx.Exec(
			`INSERT INTO recovery_codes (id, user_id, code_hash, created_at, consumed_at, consumed_by)
			 VALUES (?, ?, ?, ?, NULL, '')`,
			uuid.NewString(), userID, hash, at,
		); err != nil {
			return fmt.Errorf("store: replace recovery codes: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: replace recovery codes: commit: %w", err)
	}
	return nil
}

// ConsumeRecoveryCode spends one code and returns the account it admits.
//
// ONE statement, so consumption is atomic against every other connection:
// the `consumed_at IS NULL` predicate is the single-use rule, and SQLite
// decides the winner. A replay of a spent code matches no row and comes
// back sql.ErrNoRows, indistinguishable from a code that never existed —
// which is the correct answer to both.
//
// The caller passes the hash, never the code: this package never sees the
// value a person typed.
func (s *Store) ConsumeRecoveryCode(hash []byte, at int64, byDevice string) (string, error) {
	if len(hash) == 0 {
		return "", fmt.Errorf("%w: recovery code hash", ErrIdentityFieldRequired)
	}
	var userID string
	err := s.db.QueryRow(
		`UPDATE recovery_codes SET consumed_at = ?, consumed_by = ?
		 WHERE code_hash = ? AND consumed_at IS NULL
		 RETURNING user_id`,
		at, byDevice, hash,
	).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("store: consume recovery code: %w", err)
	}
	return userID, nil
}

// CountRecoveryCodes reports how many codes an account has EVER been
// issued, spent ones included. It is the question first boot asks: an
// account with zero rows has never been given a set, while an account
// whose codes are all spent has, and must not be silently re-minted a set
// nobody was shown.
func (s *Store) CountRecoveryCodes(userID string) (int, error) {
	var count int
	if err := s.reader().QueryRow(
		`SELECT COUNT(*) FROM recovery_codes WHERE user_id = ?`, userID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count recovery codes: %w", err)
	}
	return count, nil
}

// CountUnspentRecoveryCodes reports how many codes an account has left, so
// a surface can tell someone to re-mint before they run out.
func (s *Store) CountUnspentRecoveryCodes(userID string) (int, error) {
	var count int
	if err := s.reader().QueryRow(
		`SELECT COUNT(*) FROM recovery_codes WHERE user_id = ? AND consumed_at IS NULL`,
		userID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count unspent recovery codes: %w", err)
	}
	return count, nil
}

// AppendAuthAudit records one credential event and returns its row id.
//
// Every append is a fact about something that already happened, so this
// never refuses on the strength of the payload — an event naming a device
// that no longer exists is exactly what the log is for. It refuses only an
// empty event kind or an outcome outside the CHECK'd pair, both of which
// would make the row unreadable rather than merely sparse.
func (s *Store) AppendAuthAudit(entry AuthAuditEntry) (int64, error) {
	if strings.TrimSpace(entry.Event) == "" {
		return 0, fmt.Errorf("%w: auth audit event", ErrIdentityFieldRequired)
	}
	if entry.Outcome != AuthAuditOutcomeAllowed && entry.Outcome != AuthAuditOutcomeRefused {
		return 0, fmt.Errorf("store: append auth audit: outcome %q is not allowed/refused", entry.Outcome)
	}
	if entry.At == 0 {
		entry.At = nowMillis()
	}
	result, err := s.db.Exec(
		`INSERT INTO auth_audit (at, event, outcome, reason, user_id, device_id,
			session_id, peer, detail)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.At, entry.Event, entry.Outcome, entry.Reason, entry.UserID, entry.DeviceID,
		entry.SessionID, entry.Peer, entry.Detail,
	)
	if err != nil {
		return 0, fmt.Errorf("store: append auth audit: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: append auth audit: last insert id: %w", err)
	}
	if isUnauthRefusalAudit(entry) {
		if err := s.pruneUnauthRefusalAudit(); err != nil {
			return id, err
		}
	}
	if id%authAuditPruneEvery == 0 {
		if err := s.pruneAuthAudit(); err != nil {
			return id, err
		}
	}
	return id, nil
}

// pruneUnauthRefusalAudit keeps at most maxUnauthRefusalAuditRows newest
// unauthenticated refusal entries so unauthenticated traffic on any auth
// ingress never displaces lifecycle events or crowds out the Access overview.
func (s *Store) pruneUnauthRefusalAudit() error {
	if _, err := s.db.Exec(
		`DELETE FROM auth_audit
		 WHERE ` + unauthRefusalAuditPredicate + `
		   AND id NOT IN (
		     SELECT id FROM auth_audit
		     WHERE ` + unauthRefusalAuditPredicate + `
		     ORDER BY id DESC LIMIT ` + strconv.Itoa(maxUnauthRefusalAuditRows) + `
		   )`,
	); err != nil {
		return fmt.Errorf("store: prune unauth refusal audit: %w", err)
	}
	return nil
}

// pruneAuthAudit drops the oldest lifecycle/attributed rows past
// maxAuthAuditRows by actual surviving row count (never MAX(id) arithmetic,
// which unauthenticated refusal inserts would advance) and also enforces the
// independent unauthenticated-refusal cap.
func (s *Store) pruneAuthAudit() error {
	if err := s.pruneUnauthRefusalAudit(); err != nil {
		return err
	}
	if _, err := s.db.Exec(
		`DELETE FROM auth_audit
		 WHERE NOT ` + unauthRefusalAuditPredicate + `
		   AND id NOT IN (
		     SELECT id FROM auth_audit
		     WHERE NOT ` + unauthRefusalAuditPredicate + `
		     ORDER BY id DESC LIMIT ` + strconv.Itoa(maxAuthAuditRows) + `
		   )`,
	); err != nil {
		return fmt.Errorf("store: prune auth audit: %w", err)
	}
	return nil
}

// ListRecentAuthAudit returns the newest entries first, capped at limit.
// A non-positive limit returns no entries without reading.
func (s *Store) ListRecentAuthAudit(limit int) ([]AuthAuditEntry, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.reader().Query(
		`SELECT ` + authAuditColumns + ` FROM auth_audit ORDER BY at DESC, id DESC LIMIT ` + strconv.Itoa(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list auth audit: %w", err)
	}
	return collectAuthAudit(rows, limit)
}

// ListAuthAuditForDevice returns one device's credential events, newest
// first. The partial index on (device_id, at) serves it, which is why the
// non-empty `device_id` term is repeated here: SQLite uses a partial index
// only when the query's predicates textually imply its WHERE clause. A
// non-positive limit returns no entries without reading.
func (s *Store) ListAuthAuditForDevice(deviceID string, limit int) ([]AuthAuditEntry, error) {
	if limit <= 0 || deviceID == "" {
		return nil, nil
	}
	rows, err := s.reader().Query(
		`SELECT `+authAuditColumns+` FROM auth_audit
		 WHERE device_id = ? AND device_id <> ''
		 ORDER BY at DESC, id DESC LIMIT `+strconv.Itoa(limit), deviceID)
	if err != nil {
		return nil, fmt.Errorf("store: list auth audit for device: %w", err)
	}
	return collectAuthAudit(rows, limit)
}

// collectAuthAudit drains one audit query. Both list paths share it so
// the column order in authAuditColumns has exactly one Scan to agree with.
func collectAuthAudit(rows *sql.Rows, limit int) (_ []AuthAuditEntry, err error) {
	defer closeRows(rows, "store: scan auth audit", &err)
	out := make([]AuthAuditEntry, 0, limit)
	for rows.Next() {
		var entry AuthAuditEntry
		if err := rows.Scan(
			&entry.ID, &entry.At, &entry.Event, &entry.Outcome, &entry.Reason,
			&entry.UserID, &entry.DeviceID, &entry.SessionID, &entry.Peer, &entry.Detail,
		); err != nil {
			return nil, fmt.Errorf("store: scan auth audit: %w", err)
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}
