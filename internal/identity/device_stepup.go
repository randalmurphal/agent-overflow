package identity

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/store"

	"github.com/google/uuid"
)

// Hardware-backed biometric step-up keys for the native mobile shell.
//
// Enrollment trust boundary: the backend verifies cryptographic possession of
// the enrolled EC P-256 public key via a fresh server-minted challenge
// signature, binds the key uniquely to one non-revoked paired device row, and
// authorizes enrollment only through a host-confirmed pairing permit or an
// existing step-up proof. Local biometric/device-credential gating on every
// signature is enforced by Android Keystore + BiometricPrompt.CryptoObject
// rather than by external hardware-attestation certificate-chain verification
// against Google root CAs.
const (
	StepUpKeyLevelStrongBox = "strongbox"
	StepUpKeyLevelTEE       = "tee"

	AuditDeviceStepUpEnrolled = "device-stepup-enrolled"
	AuditDeviceStepUp         = "device-stepup"
	AuditDeviceStepUpRefused  = "device-stepup-refused"
	AuditDeviceStepUpRemoved  = "device-stepup-removed"

	deviceStepUpEnrollTTL      = 5 * time.Minute
	deviceStepUpProofTTL       = 2 * time.Minute
	maxDeviceStepUpCeremonies  = 64
	deviceStepUpEnrollDomain   = "ao-device-stepup-enroll-v1"
	deviceStepUpProofDomain    = "ao-device-stepup-proof-v1"
	maxDeviceStepUpKeyJWKBytes = 1024
)

type deviceStepUpCeremonyKind int

const (
	deviceStepUpEnroll deviceStepUpCeremonyKind = iota + 1
	deviceStepUpProof
)

type deviceStepUpCeremony struct {
	kind                 deviceStepUpCeremonyKind
	sessionID            string
	deviceID             string
	userID               string
	challenge            []byte
	expiresAt            int64
	usesEnrollmentPermit bool
}

// DeviceStepUpChallenge is the wire payload returned by BeginDeviceStepUpEnrollment
// and BeginDeviceStepUp. Challenge is base64url (unpadded) over 32 domain-separated
// bytes that the device signs with SHA256withECDSA (raw 64-byte r||s).
type DeviceStepUpChallenge struct {
	CeremonyID      string `json:"ceremonyId"`
	Challenge       string `json:"challenge"`
	ExpiresAtMillis int64  `json:"expiresAtMs"`
}

// DeviceStepUpStatus reports the hardware step-up key state for a device,
// including the authoritative list of enrollment ceremony IDs still open on
// this server for the device.
type DeviceStepUpStatus struct {
	Enrolled                                 bool     `json:"enrolled"`
	KeyLevel                                 string   `json:"keyLevel,omitempty"`
	EnrolledAtMillis                         int64    `json:"enrolledAtMs,omitempty"`
	PublicKeyThumbprint                      string   `json:"publicKeyThumbprint,omitempty"`
	CanEnroll                                bool     `json:"canEnroll"`
	PendingEnrollmentCeremonyIDs             []string `json:"pendingEnrollmentCeremonyIds"`
	PendingEnrollmentCeremoniesAuthoritative bool     `json:"pendingEnrollmentCeremoniesAuthoritative,omitempty"`
}

func validStepUpKeyLevel(level string) bool {
	return level == StepUpKeyLevelStrongBox || level == StepUpKeyLevelTEE
}

// PairingLinkAllowsDeviceStepUpEnrollment reports whether host-confirming link
// grants a post-pairing enrollment permit usable for a phone hardware step-up
// key (the exact invitation policy checked by eligibleForPasskeyEnrollmentPermit
// intersected with the DevicePhone enrollment restriction).
func PairingLinkAllowsDeviceStepUpEnrollment(link store.PairingLink) bool {
	return link.DeviceClass == string(DevicePhone) && pairingLinkGrantsEnrollmentPermit(link)
}

// DeviceStepUpStatusForSession returns the hardware step-up key status for
// the caller's live device session, including whether an unspent host-confirmed
// phone enrollment permit currently authorizes enrolling a key and which
// enrollment ceremonies remain open on this server for the device.
func (s *Sessions) DeviceStepUpStatusForSession(sessionID string, stepUpProven bool) (DeviceStepUpStatus, Reason) {
	session, reason := s.Live(sessionID)
	if reason.Refused() {
		return DeviceStepUpStatus{}, reason
	}
	s.deviceStepUpWriteMu.Lock()
	defer s.deviceStepUpWriteMu.Unlock()
	device, err := s.store.GetDevice(session.DeviceID)
	if err != nil {
		log.Printf("identity: read device %s for step-up status: %v", session.DeviceID, err)
		return DeviceStepUpStatus{}, ReasonTemporarilyUnavailable
	}
	if device.RevokedAt != 0 || device.Channel != "" {
		return DeviceStepUpStatus{}, ReasonRevokedDevice
	}
	if device.Class != string(DevicePhone) {
		return DeviceStepUpStatus{}, ReasonNone
	}
	now := s.now().UnixMilli()
	canEnroll := stepUpProven || s.HasDeviceStepUpEnrollmentPermit(sessionID)
	return DeviceStepUpStatus{
		Enrolled:                                 device.StepUpPublicKey != "",
		KeyLevel:                                 device.StepUpKeyLevel,
		EnrolledAtMillis:                         device.StepUpEnrolledAt,
		PublicKeyThumbprint:                      device.StepUpKeyThumbprint,
		CanEnroll:                                canEnroll,
		PendingEnrollmentCeremonyIDs:             s.openDeviceStepUpEnrollCeremonies(device.ID, now),
		PendingEnrollmentCeremoniesAuthoritative: true,
	}, ReasonNone
}

// BeginDeviceStepUpEnrollment starts a challenge ceremony to enroll a hardware
// step-up EC P-256 key on the caller's paired phone. Non-phone device classes
// (such as browsers) are refused. Requires either an active step-up proof
// (stepUpProven == true) or an unspent host-confirmed pairing enrollment permit
// for sessionID.
func (s *Sessions) BeginDeviceStepUpEnrollment(sessionID string, stepUpProven bool) (DeviceStepUpChallenge, Reason) {
	session, reason := s.Live(sessionID)
	if reason.Refused() {
		return DeviceStepUpChallenge{}, reason
	}
	device, err := s.store.GetDevice(session.DeviceID)
	if err != nil {
		log.Printf("identity: read device %s for step-up enrollment: %v", session.DeviceID, err)
		return DeviceStepUpChallenge{}, ReasonTemporarilyUnavailable
	}
	if device.RevokedAt != 0 || device.Channel != "" {
		return DeviceStepUpChallenge{}, ReasonRevokedDevice
	}
	if device.Class != string(DevicePhone) {
		s.auditDeviceStepUpRefused(session.UserID, device.ID, sessionID, ReasonPasskeyUnavailable, "non-phone-device")
		return DeviceStepUpChallenge{}, ReasonPasskeyUnavailable
	}
	usesPermit := !stepUpProven
	if usesPermit && !s.HasDeviceStepUpEnrollmentPermit(sessionID) {
		return DeviceStepUpChallenge{}, ReasonPasskeyRefused
	}

	ceremonyID := uuid.NewString()
	challenge, err := s.mintDeviceStepUpChallenge(deviceStepUpEnrollDomain, device.ID, sessionID, ceremonyID)
	if err != nil {
		log.Printf("identity: mint device step-up enrollment challenge: %v", err)
		return DeviceStepUpChallenge{}, ReasonTemporarilyUnavailable
	}
	now := s.now().UnixMilli()
	expiresAt := now + deviceStepUpEnrollTTL.Milliseconds()
	s.putDeviceStepUpCeremony(ceremonyID, deviceStepUpCeremony{
		kind:                 deviceStepUpEnroll,
		sessionID:            sessionID,
		deviceID:             device.ID,
		userID:               session.UserID,
		challenge:            challenge,
		expiresAt:            expiresAt,
		usesEnrollmentPermit: usesPermit,
	}, now)
	return DeviceStepUpChallenge{
		CeremonyID:      ceremonyID,
		Challenge:       base64.RawURLEncoding.EncodeToString(challenge),
		ExpiresAtMillis: expiresAt,
	}, ReasonNone
}

// FinishDeviceStepUpEnrollment verifies the EC P-256 public key and raw 64-byte
// ECDSA signature over the enrollment challenge, atomically spends any backing
// enrollment permit while checking live session/device state, and persists the
// key on the device row.
func (s *Sessions) FinishDeviceStepUpEnrollment(
	ceremonyID, callerSessionID, publicKeyJWK, signatureB64, keyLevel string,
) (DeviceStepUpStatus, Reason) {
	if !validStepUpKeyLevel(keyLevel) || len(publicKeyJWK) == 0 || len(publicKeyJWK) > maxDeviceStepUpKeyJWKBytes {
		return DeviceStepUpStatus{}, ReasonMalformedProof
	}
	pub, canonicalJWK, thumbprint, reason := parseDeviceStepUpJWK(publicKeyJWK)
	if reason.Refused() {
		return DeviceStepUpStatus{}, reason
	}
	sig, err := base64.RawURLEncoding.DecodeString(signatureB64)
	if err != nil || len(sig) != deviceProofSigBytes {
		return DeviceStepUpStatus{}, ReasonMalformedProof
	}

	s.deviceStepUpWriteMu.Lock()
	ceremony, reason := s.takeDeviceStepUpCeremony(ceremonyID, deviceStepUpEnroll, callerSessionID)
	if reason.Refused() {
		s.deviceStepUpWriteMu.Unlock()
		return DeviceStepUpStatus{}, reason
	}
	if !verifyP256RawSignature(pub, ceremony.challenge, sig) {
		s.deviceStepUpWriteMu.Unlock()
		s.auditDeviceStepUpRefused(ceremony.userID, ceremony.deviceID, callerSessionID, ReasonInvalidSignature, "enroll-signature")
		return DeviceStepUpStatus{}, ReasonInvalidSignature
	}
	session, reason := s.Live(callerSessionID)
	if reason.Refused() {
		s.deviceStepUpWriteMu.Unlock()
		return DeviceStepUpStatus{}, reason
	}
	if session.DeviceID != ceremony.deviceID {
		s.deviceStepUpWriteMu.Unlock()
		return DeviceStepUpStatus{}, ReasonPasskeyRefused
	}
	device, err := s.store.GetDevice(session.DeviceID)
	if err != nil {
		s.deviceStepUpWriteMu.Unlock()
		log.Printf("identity: read device %s for finish enrollment: %v", session.DeviceID, err)
		return DeviceStepUpStatus{}, ReasonTemporarilyUnavailable
	}
	if device.RevokedAt != 0 || device.Channel != "" {
		s.deviceStepUpWriteMu.Unlock()
		return DeviceStepUpStatus{}, ReasonRevokedDevice
	}
	if device.Class != string(DevicePhone) {
		s.deviceStepUpWriteMu.Unlock()
		s.auditDeviceStepUpRefused(ceremony.userID, ceremony.deviceID, callerSessionID, ReasonPasskeyUnavailable, "non-phone-device")
		return DeviceStepUpStatus{}, ReasonPasskeyUnavailable
	}
	if sameDevicePublicKey(device.KeyThumbprint, pub) {
		s.deviceStepUpWriteMu.Unlock()
		s.auditDeviceStepUpRefused(ceremony.userID, ceremony.deviceID, callerSessionID, ReasonPasskeyRefused, "same-as-device-key")
		return DeviceStepUpStatus{}, ReasonPasskeyRefused
	}

	now := s.now().UnixMilli()
	if reason := s.commitDeviceStepUpEnrollment(ceremony, callerSessionID, canonicalJWK, thumbprint, keyLevel, now); reason.Refused() {
		s.deviceStepUpWriteMu.Unlock()
		return DeviceStepUpStatus{}, reason
	}
	openCeremonies := s.openDeviceStepUpEnrollCeremonies(ceremony.deviceID, now)
	s.deviceStepUpWriteMu.Unlock()
	s.audit(store.AuthAuditEntry{
		Event:     AuditDeviceStepUpEnrolled,
		Outcome:   store.AuthAuditOutcomeAllowed,
		UserID:    ceremony.userID,
		DeviceID:  ceremony.deviceID,
		SessionID: callerSessionID,
		Detail:    keyLevel,
	})
	return DeviceStepUpStatus{
		Enrolled:                                 true,
		KeyLevel:                                 keyLevel,
		EnrolledAtMillis:                         now,
		PublicKeyThumbprint:                      thumbprint,
		CanEnroll:                                false,
		PendingEnrollmentCeremonyIDs:             openCeremonies,
		PendingEnrollmentCeremoniesAuthoritative: true,
	}, ReasonNone
}

// BeginDeviceStepUp starts a per-call step-up challenge ceremony for a device
// that already holds an enrolled hardware step-up key.
func (s *Sessions) BeginDeviceStepUp(sessionID string) (DeviceStepUpChallenge, Reason) {
	session, reason := s.Live(sessionID)
	if reason.Refused() {
		return DeviceStepUpChallenge{}, reason
	}
	device, err := s.store.GetDevice(session.DeviceID)
	if err != nil {
		log.Printf("identity: read device %s for step-up: %v", session.DeviceID, err)
		return DeviceStepUpChallenge{}, ReasonTemporarilyUnavailable
	}
	if device.RevokedAt != 0 || device.Channel != "" {
		return DeviceStepUpChallenge{}, ReasonRevokedDevice
	}
	if device.StepUpPublicKey == "" {
		return DeviceStepUpChallenge{}, ReasonPasskeyUnavailable
	}

	ceremonyID := uuid.NewString()
	challenge, err := s.mintDeviceStepUpChallenge(deviceStepUpProofDomain, device.ID, sessionID, ceremonyID)
	if err != nil {
		log.Printf("identity: mint device step-up challenge: %v", err)
		return DeviceStepUpChallenge{}, ReasonTemporarilyUnavailable
	}
	now := s.now().UnixMilli()
	expiresAt := now + deviceStepUpProofTTL.Milliseconds()
	s.putDeviceStepUpCeremony(ceremonyID, deviceStepUpCeremony{
		kind:      deviceStepUpProof,
		sessionID: sessionID,
		deviceID:  device.ID,
		userID:    session.UserID,
		challenge: challenge,
		expiresAt: expiresAt,
	}, now)
	return DeviceStepUpChallenge{
		CeremonyID:      ceremonyID,
		Challenge:       base64.RawURLEncoding.EncodeToString(challenge),
		ExpiresAtMillis: expiresAt,
	}, ReasonNone
}

// FinishDeviceStepUp verifies the device's raw 64-byte ECDSA P-256 signature
// over the step-up challenge against the device's persisted step-up public key
// and issues the same single-use, session-bound StepUpGrant used by passkeys.
func (s *Sessions) FinishDeviceStepUp(ceremonyID, callerSessionID, signatureB64 string) (StepUpGrant, Reason) {
	sig, err := base64.RawURLEncoding.DecodeString(signatureB64)
	if err != nil || len(sig) != deviceProofSigBytes {
		return StepUpGrant{}, ReasonMalformedProof
	}
	ceremony, reason := s.takeDeviceStepUpCeremony(ceremonyID, deviceStepUpProof, callerSessionID)
	if reason.Refused() {
		return StepUpGrant{}, reason
	}
	session, reason := s.Live(callerSessionID)
	if reason.Refused() {
		return StepUpGrant{}, reason
	}
	device, err := s.store.GetDevice(session.DeviceID)
	if err != nil {
		log.Printf("identity: read device %s for finish step-up: %v", session.DeviceID, err)
		return StepUpGrant{}, ReasonTemporarilyUnavailable
	}
	if device.RevokedAt != 0 || device.ID != ceremony.deviceID {
		return StepUpGrant{}, ReasonRevokedDevice
	}
	if device.StepUpPublicKey == "" {
		return StepUpGrant{}, ReasonPasskeyUnavailable
	}
	pub, _, _, reason := parseDeviceStepUpJWK(device.StepUpPublicKey)
	if reason.Refused() {
		return StepUpGrant{}, ReasonPasskeyUnavailable
	}
	if !verifyP256RawSignature(pub, ceremony.challenge, sig) {
		s.auditDeviceStepUpRefused(ceremony.userID, ceremony.deviceID, callerSessionID, ReasonInvalidSignature, "step-up-signature")
		return StepUpGrant{}, ReasonInvalidSignature
	}

	token, err := randomURLToken(32)
	if err != nil {
		log.Printf("identity: mint device step-up token: %v", err)
		return StepUpGrant{}, ReasonTemporarilyUnavailable
	}
	expiresAt := s.now().UnixMilli() + StepUpTokenTTL.Milliseconds()
	s.recordStepUp(token, stepUpGrant{
		sessionID: callerSessionID,
		expiresAt: expiresAt,
	})
	s.audit(store.AuthAuditEntry{
		Event:     AuditDeviceStepUp,
		Outcome:   store.AuthAuditOutcomeAllowed,
		UserID:    ceremony.userID,
		DeviceID:  ceremony.deviceID,
		SessionID: callerSessionID,
		Detail:    device.StepUpKeyLevel,
	})
	return StepUpGrant{Token: token, ExpiresAtMillis: expiresAt}, ReasonNone
}

// RemoveDeviceStepUpKey removes the hardware step-up key for the caller's live
// device session and invalidates all pending enrollment ceremonies for that
// device so an earlier delayed Finish cannot re-enable the key afterward.
// Removing a key is subtractive and requires no step-up.
func (s *Sessions) RemoveDeviceStepUpKey(sessionID string) (bool, Reason) {
	session, reason := s.Live(sessionID)
	if reason.Refused() {
		return false, reason
	}
	s.deviceStepUpWriteMu.Lock()
	s.cancelDeviceStepUpEnrollCeremonies(session.DeviceID)
	cleared, err := s.store.ClearDeviceStepUpKey(session.DeviceID)
	s.deviceStepUpWriteMu.Unlock()
	if err != nil {
		log.Printf("identity: remove device step-up key for %s: %v", session.DeviceID, err)
		return false, ReasonTemporarilyUnavailable
	}
	if cleared {
		s.audit(store.AuthAuditEntry{
			Event:     AuditDeviceStepUpRemoved,
			Outcome:   store.AuthAuditOutcomeAllowed,
			UserID:    session.UserID,
			DeviceID:  session.DeviceID,
			SessionID: sessionID,
		})
	}
	return cleared, ReasonNone
}

func (s *Sessions) commitDeviceStepUpEnrollment(
	ceremony deviceStepUpCeremony,
	callerSessionID, canonicalJWK, thumbprint, keyLevel string,
	now int64,
) Reason {
	if ceremony.usesEnrollmentPermit {
		s.permitMu.Lock()
		defer s.permitMu.Unlock()
		permit, ok := s.enrollmentPermits[callerSessionID]
		if !ok || permit.expiresAt <= now {
			delete(s.enrollmentPermits, callerSessionID)
			return ReasonPasskeyRefused
		}
		if !permit.allowDeviceStepUp {
			return ReasonPasskeyRefused
		}
		saved, err := s.store.SetDeviceStepUpKeyForLiveSession(ceremony.deviceID, callerSessionID, canonicalJWK, thumbprint, keyLevel, now)
		if err != nil {
			log.Printf("identity: persist device step-up key for %s: %v", ceremony.deviceID, err)
			return ReasonPasskeyRefused
		}
		delete(s.enrollmentPermits, callerSessionID)
		if !saved {
			return ReasonRevokedSession
		}
		return ReasonNone
	}
	saved, err := s.store.SetDeviceStepUpKeyForLiveSession(ceremony.deviceID, callerSessionID, canonicalJWK, thumbprint, keyLevel, now)
	if err != nil {
		log.Printf("identity: persist device step-up key for %s: %v", ceremony.deviceID, err)
		return ReasonPasskeyRefused
	}
	if !saved {
		return ReasonRevokedSession
	}
	return ReasonNone
}

func (s *Sessions) mintDeviceStepUpChallenge(domain, deviceID, sessionID, ceremonyID string) ([]byte, error) {
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write([]byte{0})
	h.Write([]byte(s.backendID))
	h.Write([]byte{0})
	h.Write([]byte(deviceID))
	h.Write([]byte{0})
	h.Write([]byte(sessionID))
	h.Write([]byte{0})
	h.Write([]byte(ceremonyID))
	h.Write([]byte{0})
	h.Write(nonce)
	return h.Sum(nil), nil
}

func (s *Sessions) putDeviceStepUpCeremony(id string, c deviceStepUpCeremony, now int64) {
	s.deviceStepUpMu.Lock()
	defer s.deviceStepUpMu.Unlock()
	for existingID, existing := range s.deviceStepUpCeremonies {
		if existing.expiresAt <= now {
			delete(s.deviceStepUpCeremonies, existingID)
		}
	}
	if len(s.deviceStepUpCeremonies) >= maxDeviceStepUpCeremonies {
		dropOldest(s.deviceStepUpCeremonies, func(c deviceStepUpCeremony) int64 { return c.expiresAt }, nil)
	}
	s.deviceStepUpCeremonies[id] = c
}

func (s *Sessions) openDeviceStepUpEnrollCeremonies(deviceID string, now int64) []string {
	s.deviceStepUpMu.Lock()
	defer s.deviceStepUpMu.Unlock()
	open := make([]string, 0)
	for id, c := range s.deviceStepUpCeremonies {
		if c.expiresAt <= now {
			delete(s.deviceStepUpCeremonies, id)
			continue
		}
		if c.kind == deviceStepUpEnroll && c.deviceID == deviceID {
			open = append(open, id)
		}
	}
	slices.Sort(open)
	return open
}

func (s *Sessions) cancelDeviceStepUpEnrollCeremonies(deviceID string) {
	s.deviceStepUpMu.Lock()
	defer s.deviceStepUpMu.Unlock()
	for id, c := range s.deviceStepUpCeremonies {
		if c.kind == deviceStepUpEnroll && c.deviceID == deviceID {
			delete(s.deviceStepUpCeremonies, id)
		}
	}
}

// takeDeviceStepUpCeremony checks kind and callerSessionID BEFORE deleting so
// another session cannot burn or hijack an in-flight ceremony.
func (s *Sessions) takeDeviceStepUpCeremony(id string, kind deviceStepUpCeremonyKind, callerSessionID string) (deviceStepUpCeremony, Reason) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(callerSessionID) == "" {
		return deviceStepUpCeremony{}, ReasonPasskeyChallengeUnknown
	}
	now := s.now().UnixMilli()
	s.deviceStepUpMu.Lock()
	defer s.deviceStepUpMu.Unlock()
	c, ok := s.deviceStepUpCeremonies[id]
	if !ok {
		return deviceStepUpCeremony{}, ReasonPasskeyChallengeUnknown
	}
	if c.expiresAt <= now {
		delete(s.deviceStepUpCeremonies, id)
		return deviceStepUpCeremony{}, ReasonPasskeyChallengeUnknown
	}
	if c.kind != kind || c.sessionID != callerSessionID {
		return deviceStepUpCeremony{}, ReasonPasskeyRefused
	}
	delete(s.deviceStepUpCeremonies, id)
	return c, ReasonNone
}

func (s *Sessions) auditDeviceStepUpRefused(userID, deviceID, sessionID string, reason Reason, detail string) {
	s.audit(store.AuthAuditEntry{
		Event:     AuditDeviceStepUpRefused,
		Outcome:   store.AuthAuditOutcomeRefused,
		Reason:    reason.Code(),
		UserID:    userID,
		DeviceID:  deviceID,
		SessionID: sessionID,
		Detail:    detail,
	})
}

// sameDevicePublicKey reports whether storedThumbprint matches stepUpPub under
// its canonical RFC 7638 thumbprint OR any of the 15 RFC 4648 non-canonical
// trailing-bit encodings of the same 32-byte P-256 coordinates (2 unused bits
// in the 43rd base64url character of X and Y -> 4x4 = 16 total encodings). This
// guarantees mathematical EC point distinctness even against legacy rows paired
// before strict base64url decoding was enforced.
func ecdsaP256Coords(pub *ecdsa.PublicKey) ([]byte, []byte, bool) {
	if pub == nil {
		return nil, nil, false
	}
	raw, err := pub.Bytes()
	if err != nil || len(raw) != 1+2*p256CoordBytes || raw[0] != 0x04 {
		return nil, nil, false
	}
	return raw[1 : 1+p256CoordBytes], raw[1+p256CoordBytes:], true
}

func sameDevicePublicKey(storedThumbprint string, stepUpPub *ecdsa.PublicKey) bool {
	if storedThumbprint == "" {
		return false
	}
	xBuf, yBuf, ok := ecdsaP256Coords(stepUpPub)
	if !ok {
		return false
	}
	canonX := base64.RawURLEncoding.EncodeToString(xBuf)
	canonY := base64.RawURLEncoding.EncodeToString(yBuf)
	xVariants := coordBase64Variants(canonX)
	yVariants := coordBase64Variants(canonY)
	for _, xv := range xVariants {
		for _, yv := range yVariants {
			if jwkThumbprint(deviceProofKey{Crv: "P-256", Kty: "EC", X: xv, Y: yv}) == storedThumbprint {
				return true
			}
		}
	}
	return false
}

func coordBase64Variants(canon string) [4]string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var out [4]string
	last := canon[len(canon)-1]
	idx := strings.IndexByte(alphabet, last)
	if idx < 0 {
		return [4]string{canon, canon, canon, canon}
	}
	baseIdx := idx &^ 0x03
	prefix := canon[:len(canon)-1]
	for i := 0; i < 4; i++ {
		out[i] = prefix + string(alphabet[baseIdx|i])
	}
	return out
}

func parseDeviceStepUpJWK(raw string) (*ecdsa.PublicKey, string, string, Reason) {
	var jwk deviceProofKey
	if err := strictJSON([]byte(raw), &jwk); err != nil {
		return nil, "", "", ReasonMalformedProof
	}
	pub, reason := decodeProofKey(jwk)
	if reason.Refused() {
		return nil, "", "", reason
	}
	// Require canonical RFC 4648 base64url encodings of the 32-byte P-256
	// coordinates so non-canonical trailing bits cannot bypass thumbprint
	// uniqueness for the same EC point.
	xBuf, yBuf, ok := ecdsaP256Coords(pub)
	if !ok {
		return nil, "", "", ReasonMalformedProof
	}
	canonX := base64.RawURLEncoding.EncodeToString(xBuf)
	canonY := base64.RawURLEncoding.EncodeToString(yBuf)
	if jwk.X != canonX || jwk.Y != canonY {
		return nil, "", "", ReasonMalformedProof
	}
	canonicalKey := deviceProofKey{Crv: "P-256", Kty: "EC", X: canonX, Y: canonY}
	// Canonical RFC 7638 key order matches jwkThumbprint.
	canonical, err := json.Marshal(struct {
		Crv string `json:"crv"`
		Kty string `json:"kty"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}{Crv: canonicalKey.Crv, Kty: canonicalKey.Kty, X: canonicalKey.X, Y: canonicalKey.Y})
	if err != nil {
		return nil, "", "", ReasonMalformedProof
	}
	return pub, string(canonical), jwkThumbprint(canonicalKey), ReasonNone
}

func verifyP256RawSignature(pub *ecdsa.PublicKey, message, sig []byte) bool {
	if pub == nil || len(sig) != deviceProofSigBytes {
		return false
	}
	digest := sha256.Sum256(message)
	r := new(big.Int).SetBytes(sig[:p256CoordBytes])
	s := new(big.Int).SetBytes(sig[p256CoordBytes:])
	return ecdsa.Verify(pub, digest[:], r, s)
}

func randomURLToken(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
