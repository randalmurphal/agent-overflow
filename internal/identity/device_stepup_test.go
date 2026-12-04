package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func generateTestStepUpKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	x := make([]byte, p256CoordBytes)
	y := make([]byte, p256CoordBytes)
	priv.X.FillBytes(x)
	priv.Y.FillBytes(y)
	raw, err := json.Marshal(map[string]string{
		"kty": "EC",
		"crv": "P-256",
		"x":   base64.RawURLEncoding.EncodeToString(x),
		"y":   base64.RawURLEncoding.EncodeToString(y),
	})
	if err != nil {
		t.Fatalf("marshal jwk: %v", err)
	}
	return priv, string(raw)
}

func signTestStepUpChallenge(t *testing.T, priv *ecdsa.PrivateKey, challengeB64 string) string {
	t.Helper()
	msg, err := base64.RawURLEncoding.DecodeString(challengeB64)
	if err != nil {
		t.Fatalf("decode challenge: %v", err)
	}
	digest := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign: %v", err)
	}
	sig := make([]byte, deviceProofSigBytes)
	r.FillBytes(sig[:p256CoordBytes])
	s.FillBytes(sig[p256CoordBytes:])
	return base64.RawURLEncoding.EncodeToString(sig)
}

func TestDeviceStepUpKeyEnrollmentAndProofLifecycle(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)
	pairPhone := func(thumb string, hostConfirmed bool) (sessionID, deviceID string) {
		t.Helper()
		link, err := sessions.MintPairingLink(PairingRequest{
			UserID: owner.ID, DeviceClass: DevicePhone, BindingClass: BindingDeviceBound, Scopes: Scopes,
		})
		if err != nil {
			t.Fatalf("MintPairingLink: %v", err)
		}
		redemption, reason := sessions.RedeemPairing(RedemptionRequest{
			Token: link.Token, Proof: DeviceProof{Value: thumb}, Label: "Pixel 9", Platform: "android",
		})
		if reason.Refused() {
			t.Fatalf("RedeemPairing: %s", reason)
		}
		confirmed, err := sessions.ConfirmPairingAsOwner(redemption.PairingID, hostConfirmed)
		if err != nil {
			t.Fatalf("ConfirmPairingAsOwner: %v", err)
		}
		sess, err := st.GetSession(confirmed.SessionID)
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		return sess.ID, sess.DeviceID
	}

	phoneSess, phoneDev := pairPhone("thumb-phone-1", true)
	otherSess, _ := pairPhone("thumb-phone-2", false)

	// 1. Host-confirmed phone has permit and can begin enrollment; unconfirmed-by-host phone cannot without step-up.
	status, reason := sessions.DeviceStepUpStatusForSession(phoneSess, false)
	if reason.Refused() || status.Enrolled || !status.CanEnroll {
		t.Fatalf("status(phone) = %+v, %s; want Enrolled=false CanEnroll=true", status, reason)
	}
	if _, reason := sessions.BeginDeviceStepUpEnrollment(otherSess, false); reason != ReasonPasskeyRefused {
		t.Fatalf("BeginDeviceStepUpEnrollment(no permit, no step-up) = %s, want %s", reason, ReasonPasskeyRefused)
	}

	// 2. Begin enrollment, prove wrong-session check-before-delete does NOT burn ceremony, then finish with real signature.
	enrollCh, reason := sessions.BeginDeviceStepUpEnrollment(phoneSess, false)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment: %s", reason)
	}
	priv, jwk := generateTestStepUpKey(t)
	sig := signTestStepUpChallenge(t, priv, enrollCh.Challenge)

	// Wrong caller session must be refused without consuming the ceremony.
	if _, reason := sessions.FinishDeviceStepUpEnrollment(enrollCh.CeremonyID, otherSess, jwk, sig, StepUpKeyLevelStrongBox); reason != ReasonPasskeyRefused {
		t.Fatalf("cross-session FinishDeviceStepUpEnrollment = %s, want %s", reason, ReasonPasskeyRefused)
	}
	// Legitimate owner session still succeeds after cross-session probe.
	enrolled, reason := sessions.FinishDeviceStepUpEnrollment(enrollCh.CeremonyID, phoneSess, jwk, sig, StepUpKeyLevelStrongBox)
	if reason.Refused() || !enrolled.Enrolled || enrolled.KeyLevel != StepUpKeyLevelStrongBox {
		t.Fatalf("FinishDeviceStepUpEnrollment = %+v, %s", enrolled, reason)
	}
	// Permit is now spent.
	if sessions.HasPasskeyEnrollmentPermit(phoneSess) {
		t.Fatal("enrollment permit survived device step-up key enrollment")
	}

	// 3. Replaying the same public key on another device fails (unique thumbprint index).
	otherCh, reason := sessions.BeginDeviceStepUpEnrollment(otherSess, true)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(other with step-up): %s", reason)
	}
	otherSig := signTestStepUpChallenge(t, priv, otherCh.Challenge)
	if _, reason := sessions.FinishDeviceStepUpEnrollment(otherCh.CeremonyID, otherSess, jwk, otherSig, StepUpKeyLevelTEE); reason != ReasonPasskeyRefused {
		t.Fatalf("duplicate step-up key on second device = %s, want %s", reason, ReasonPasskeyRefused)
	}

	// 4. Step-up proof ceremony issues a single-use, session-bound StepUpGrant.
	stepCh, reason := sessions.BeginDeviceStepUp(phoneSess)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUp: %s", reason)
	}
	stepSig := signTestStepUpChallenge(t, priv, stepCh.Challenge)
	// Wrong session cannot hijack or burn the step-up ceremony.
	if _, reason := sessions.FinishDeviceStepUp(stepCh.CeremonyID, otherSess, stepSig); reason != ReasonPasskeyRefused {
		t.Fatalf("cross-session FinishDeviceStepUp = %s, want %s", reason, ReasonPasskeyRefused)
	}
	grant, reason := sessions.FinishDeviceStepUp(stepCh.CeremonyID, phoneSess, stepSig)
	if reason.Refused() || grant.Token == "" {
		t.Fatalf("FinishDeviceStepUp = %+v, %s", grant, reason)
	}
	// Grant is bound to phoneSess and burned on wrong-session probe.
	if sessions.SpendStepUpToken(otherSess, grant.Token) {
		t.Fatal("device step-up token accepted for a different session")
	}
	if sessions.SpendStepUpToken(phoneSess, grant.Token) {
		t.Fatal("device step-up token survived a cross-session spend attempt")
	}
	// A fresh grant is accepted once by its owning session and rejected on replay.
	stepCh2, reason := sessions.BeginDeviceStepUp(phoneSess)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUp(2): %s", reason)
	}
	grant2, reason := sessions.FinishDeviceStepUp(stepCh2.CeremonyID, phoneSess, signTestStepUpChallenge(t, priv, stepCh2.Challenge))
	if reason.Refused() || grant2.Token == "" {
		t.Fatalf("FinishDeviceStepUp(2) = %+v, %s", grant2, reason)
	}
	if !sessions.SpendStepUpToken(phoneSess, grant2.Token) {
		t.Fatal("device step-up token refused for its owning session")
	}
	if sessions.SpendStepUpToken(phoneSess, grant2.Token) {
		t.Fatal("device step-up token spent twice")
	}

	// 5. Tampered signature is refused.
	badCh, reason := sessions.BeginDeviceStepUp(phoneSess)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUp(bad): %s", reason)
	}
	wrongPriv, _ := generateTestStepUpKey(t)
	badSig := signTestStepUpChallenge(t, wrongPriv, badCh.Challenge)
	if _, reason := sessions.FinishDeviceStepUp(badCh.CeremonyID, phoneSess, badSig); reason != ReasonInvalidSignature {
		t.Fatalf("wrong key FinishDeviceStepUp = %s, want %s", reason, ReasonInvalidSignature)
	}

	// 6. Revoking the device clears the step-up key; restoring never revives it.
	if _, err := sessions.RevokeDevice(phoneDev); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	if _, err := st.RestoreDevice(phoneDev); err != nil {
		t.Fatalf("RestoreDevice: %v", err)
	}
	reloaded, err := st.GetDevice(phoneDev)
	if err != nil {
		t.Fatalf("GetDevice: %v", err)
	}
	if reloaded.StepUpPublicKey != "" {
		t.Fatalf("RestoreDevice revived StepUpPublicKey: %q", reloaded.StepUpPublicKey)
	}

	// 7. RemoveDeviceStepUpKey works for an enrolled active device.
	otherPriv, otherJWK := generateTestStepUpKey(t)
	enroll2, reason := sessions.BeginDeviceStepUpEnrollment(otherSess, true)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(other2): %s", reason)
	}
	if _, reason := sessions.FinishDeviceStepUpEnrollment(enroll2.CeremonyID, otherSess, otherJWK, signTestStepUpChallenge(t, otherPriv, enroll2.Challenge), StepUpKeyLevelTEE); reason.Refused() {
		t.Fatalf("FinishDeviceStepUpEnrollment(other2): %s", reason)
	}
	removed, reason := sessions.RemoveDeviceStepUpKey(otherSess)
	if reason.Refused() || !removed {
		t.Fatalf("RemoveDeviceStepUpKey = %v, %s; want true, none", removed, reason)
	}
	if _, reason := sessions.BeginDeviceStepUp(otherSess); reason != ReasonPasskeyUnavailable {
		t.Fatalf("BeginDeviceStepUp after remove = %s, want %s", reason, ReasonPasskeyUnavailable)
	}
}
