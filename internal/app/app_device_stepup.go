package app

import (
	"context"
	"fmt"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/transport"
)

// DeviceStepUpStatusResult reports whether the calling session's device holds
// an enrolled hardware-backed biometric step-up key and whether this session is
// currently authorized to enroll one.
type DeviceStepUpStatusResult struct {
	Enrolled                                 bool     `json:"enrolled"`
	KeyLevel                                 string   `json:"keyLevel,omitempty"`
	EnrolledAtMs                             int64    `json:"enrolledAtMs,omitempty"`
	PublicKeyThumbprint                      string   `json:"publicKeyThumbprint,omitempty"`
	CanEnroll                                bool     `json:"canEnroll"`
	PendingEnrollmentCeremonyIDs             []string `json:"pendingEnrollmentCeremonyIds"`
	PendingEnrollmentCeremoniesAuthoritative bool     `json:"pendingEnrollmentCeremoniesAuthoritative,omitempty"`
}

// DeviceStepUpChallengeResult is the wire payload returned by
// BeginDeviceStepUpEnrollment and BeginDeviceStepUp.
type DeviceStepUpChallengeResult struct {
	CeremonyID  string `json:"ceremonyId"`
	Challenge   string `json:"challenge"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
}

func deviceStepUpStatusResult(st identity.DeviceStepUpStatus) DeviceStepUpStatusResult {
	return DeviceStepUpStatusResult{
		Enrolled:                                 st.Enrolled,
		KeyLevel:                                 st.KeyLevel,
		EnrolledAtMs:                             st.EnrolledAtMillis,
		PublicKeyThumbprint:                      st.PublicKeyThumbprint,
		CanEnroll:                                st.CanEnroll,
		PendingEnrollmentCeremonyIDs:             st.PendingEnrollmentCeremonyIDs,
		PendingEnrollmentCeremoniesAuthoritative: st.PendingEnrollmentCeremoniesAuthoritative,
	}
}

func deviceStepUpChallengeResult(ch identity.DeviceStepUpChallenge) DeviceStepUpChallengeResult {
	return DeviceStepUpChallengeResult{
		CeremonyID:  ch.CeremonyID,
		Challenge:   ch.Challenge,
		ExpiresAtMs: ch.ExpiresAtMillis,
	}
}

// DeviceStepUpStatus reports the hardware biometric step-up key status for the
// calling device session.
//
//ao:scope session
//ao:route home
//ao:remote
//ao:bridge
func (a *App) DeviceStepUpStatus(ctx context.Context) (DeviceStepUpStatusResult, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return DeviceStepUpStatusResult{}, nil
	}
	state, err := a.accessState()
	if err != nil {
		return DeviceStepUpStatusResult{}, err
	}
	st, reason := state.sessions.DeviceStepUpStatusForSession(sessionID, transport.StepUpProvenFromContext(ctx))
	if reason.Refused() {
		return DeviceStepUpStatusResult{}, transport.AuthRefused(reason.Code())
	}
	return deviceStepUpStatusResult(st), nil
}

// BeginDeviceStepUpEnrollment starts enrolling a hardware-backed biometric
// step-up EC P-256 key on the calling paired device. Requires either an active
// host-confirmed pairing enrollment permit or a fresh step-up proof.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) BeginDeviceStepUpEnrollment(ctx context.Context) (DeviceStepUpChallengeResult, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return DeviceStepUpChallengeResult{}, fmt.Errorf("access: device step-up enrollment requires a session")
	}
	state, err := a.accessState()
	if err != nil {
		return DeviceStepUpChallengeResult{}, err
	}
	stepUpProven := transport.StepUpProvenFromContext(ctx)
	if !stepUpProven && !state.sessions.HasDeviceStepUpEnrollmentPermit(sessionID) {
		return DeviceStepUpChallengeResult{}, transport.StepUpRequired("enrolling a hardware step-up key")
	}
	ch, reason := state.sessions.BeginDeviceStepUpEnrollment(sessionID, stepUpProven)
	if reason.Refused() {
		return DeviceStepUpChallengeResult{}, transport.AuthRefused(reason.Code())
	}
	return deviceStepUpChallengeResult(ch), nil
}

// FinishDeviceStepUpEnrollment verifies the enrolled EC P-256 key's signature
// over the enrollment challenge and binds the key to the calling device.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) FinishDeviceStepUpEnrollment(
	ctx context.Context,
	ceremonyID, publicKeyJWK, signature, keyLevel string,
) (DeviceStepUpStatusResult, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return DeviceStepUpStatusResult{}, fmt.Errorf("access: device step-up enrollment requires a session")
	}
	state, err := a.accessState()
	if err != nil {
		return DeviceStepUpStatusResult{}, err
	}
	st, reason := state.sessions.FinishDeviceStepUpEnrollment(ceremonyID, sessionID, publicKeyJWK, signature, keyLevel)
	if reason.Refused() {
		return DeviceStepUpStatusResult{}, transport.AuthRefused(reason.Code())
	}
	return deviceStepUpStatusResult(st), nil
}

// BeginDeviceStepUp starts a per-call hardware biometric step-up challenge for
// the calling device session.
//
//ao:scope session
//ao:route home
//ao:remote
//ao:bridge
func (a *App) BeginDeviceStepUp(ctx context.Context) (DeviceStepUpChallengeResult, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return DeviceStepUpChallengeResult{}, fmt.Errorf("access: step-up is for a call made from a session")
	}
	state, err := a.accessState()
	if err != nil {
		return DeviceStepUpChallengeResult{}, err
	}
	ch, reason := state.sessions.BeginDeviceStepUp(sessionID)
	if reason.Refused() {
		return DeviceStepUpChallengeResult{}, transport.AuthRefused(reason.Code())
	}
	return deviceStepUpChallengeResult(ch), nil
}

// FinishDeviceStepUp verifies the device's hardware-backed signature over the
// step-up challenge and returns the single-use, session-bound step-up token.
//
//ao:scope session
//ao:route home
//ao:remote
//ao:bridge
func (a *App) FinishDeviceStepUp(ctx context.Context, ceremonyID, signature string) (PasskeyStepUpGrant, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return PasskeyStepUpGrant{}, fmt.Errorf("access: step-up is for a call made from a session")
	}
	state, err := a.accessState()
	if err != nil {
		return PasskeyStepUpGrant{}, err
	}
	grant, reason := state.sessions.FinishDeviceStepUp(ceremonyID, sessionID, signature)
	if reason.Refused() {
		return PasskeyStepUpGrant{}, transport.AuthRefused(reason.Code())
	}
	return PasskeyStepUpGrant{Token: grant.Token, ExpiresAtMs: grant.ExpiresAtMillis}, nil
}

// RemoveDeviceStepUpKey removes the calling device's enrolled hardware step-up
// key. Subtractive and requires no step-up.
//
//ao:scope session
//ao:route home
//ao:remote
func (a *App) RemoveDeviceStepUpKey(ctx context.Context) (bool, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return false, fmt.Errorf("access: removing a device step-up key requires a session")
	}
	state, err := a.accessState()
	if err != nil {
		return false, err
	}
	removed, reason := state.sessions.RemoveDeviceStepUpKey(sessionID)
	if reason.Refused() {
		return false, transport.AuthRefused(reason.Code())
	}
	return removed, nil
}
