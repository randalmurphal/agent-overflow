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

	// 7. RemoveDeviceStepUpKey works for an enrolled active device and clears PublicKeyThumbprint.
	otherPriv, otherJWK := generateTestStepUpKey(t)
	enroll2, reason := sessions.BeginDeviceStepUpEnrollment(otherSess, true)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(other2): %s", reason)
	}
	enrolled2, reason := sessions.FinishDeviceStepUpEnrollment(enroll2.CeremonyID, otherSess, otherJWK, signTestStepUpChallenge(t, otherPriv, enroll2.Challenge), StepUpKeyLevelTEE)
	if reason.Refused() || enrolled2.PublicKeyThumbprint == "" {
		t.Fatalf("FinishDeviceStepUpEnrollment(other2) = %+v, %s", enrolled2, reason)
	}
	status2, reason := sessions.DeviceStepUpStatusForSession(otherSess, false)
	if reason.Refused() || !status2.Enrolled || status2.PublicKeyThumbprint != enrolled2.PublicKeyThumbprint {
		t.Fatalf("DeviceStepUpStatusForSession(other2) = %+v, %s", status2, reason)
	}
	removed, reason := sessions.RemoveDeviceStepUpKey(otherSess)
	if reason.Refused() || !removed {
		t.Fatalf("RemoveDeviceStepUpKey = %v, %s; want true, none", removed, reason)
	}
	afterRemove, reason := sessions.DeviceStepUpStatusForSession(otherSess, false)
	if reason.Refused() || afterRemove.Enrolled || afterRemove.PublicKeyThumbprint != "" {
		t.Fatalf("status after remove = %+v, %s", afterRemove, reason)
	}
	if _, reason := sessions.BeginDeviceStepUp(otherSess); reason != ReasonPasskeyUnavailable {
		t.Fatalf("BeginDeviceStepUp after remove = %s, want %s", reason, ReasonPasskeyUnavailable)
	}
}

func TestDeviceStepUpRejectsBrowserSameKeyAndNonCanonicalJWK(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)

	// 1. A host-confirmed full-access browser holds an enrollment permit for
	// WebAuthn passkeys, NOT for device step-up keys.
	browserLink, err := sessions.MintPairingLink(PairingRequest{
		UserID: owner.ID, DeviceClass: DeviceBrowser, BindingClass: BindingDeviceBound, Scopes: Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(browser): %v", err)
	}
	browserRedeem, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: browserLink.Token, Proof: DeviceProof{Value: "thumb-browser-1"}, Label: "Chrome", Platform: "mac",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing(browser): %s", reason)
	}
	browserConfirm, err := sessions.ConfirmPairingAsOwner(browserRedeem.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner(browser): %v", err)
	}
	if !sessions.HasPasskeyEnrollmentPermit(browserConfirm.SessionID) {
		t.Fatal("expected browser pairing to hold passkey enrollment permit")
	}
	bStatus, reason := sessions.DeviceStepUpStatusForSession(browserConfirm.SessionID, true)
	if reason.Refused() || bStatus.CanEnroll || bStatus.Enrolled || bStatus.PendingEnrollmentCeremoniesAuthoritative {
		t.Fatalf("browser DeviceStepUpStatusForSession = %+v, %s; want Enrolled=false CanEnroll=false Authoritative=false", bStatus, reason)
	}
	if _, reason := sessions.BeginDeviceStepUpEnrollment(browserConfirm.SessionID, false); reason != ReasonPasskeyUnavailable {
		t.Fatalf("browser BeginDeviceStepUpEnrollment(permit) = %s, want %s", reason, ReasonPasskeyUnavailable)
	}
	if _, reason := sessions.BeginDeviceStepUpEnrollment(browserConfirm.SessionID, true); reason != ReasonPasskeyUnavailable {
		t.Fatalf("browser BeginDeviceStepUpEnrollment(stepUp) = %s, want %s", reason, ReasonPasskeyUnavailable)
	}

	// 2. A phone cannot enroll its own ordinary session proof key as its step-up key.
	sessionKeyPriv, sessionKeyJWK := generateTestStepUpKey(t)
	_, _, sessionKeyThumb, reason := parseDeviceStepUpJWK(sessionKeyJWK)
	if reason.Refused() {
		t.Fatalf("parseDeviceStepUpJWK(sessionKey): %s", reason)
	}
	phoneLink, err := sessions.MintPairingLink(PairingRequest{
		UserID: owner.ID, DeviceClass: DevicePhone, BindingClass: BindingDeviceBound, Scopes: Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(phone): %v", err)
	}
	phoneRedeem, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: phoneLink.Token, Proof: DeviceProof{Value: sessionKeyThumb}, Label: "Pixel 9", Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing(phone): %s", reason)
	}
	phoneConfirm, err := sessions.ConfirmPairingAsOwner(phoneRedeem.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner(phone): %v", err)
	}
	enrollCh, reason := sessions.BeginDeviceStepUpEnrollment(phoneConfirm.SessionID, false)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(phone): %s", reason)
	}
	if _, reason := sessions.FinishDeviceStepUpEnrollment(
		enrollCh.CeremonyID,
		phoneConfirm.SessionID,
		sessionKeyJWK,
		signTestStepUpChallenge(t, sessionKeyPriv, enrollCh.Challenge),
		StepUpKeyLevelStrongBox,
	); reason != ReasonPasskeyRefused {
		t.Fatalf("enrolling own session proof key = %s, want %s", reason, ReasonPasskeyRefused)
	}
	// Verify the store also rejected persistence.
	sess, err := st.GetSession(phoneConfirm.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	dev, err := st.GetDevice(sess.DeviceID)
	if err != nil {
		t.Fatalf("GetDevice: %v", err)
	}
	if dev.StepUpPublicKey != "" {
		t.Fatalf("same-key enrollment persisted StepUpPublicKey: %q", dev.StepUpPublicKey)
	}

	// 3. Non-canonical RFC 4648 base64url coordinates (non-zero unused trailing
	// bits on 32-byte coordinate -> 43-char encoding) must be rejected.
	var jwkMap map[string]string
	if err := json.Unmarshal([]byte(sessionKeyJWK), &jwkMap); err != nil {
		t.Fatalf("unmarshal jwk: %v", err)
	}
	const b64url = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := jwkMap["x"][len(jwkMap["x"])-1]
	idx := -1
	for i := 0; i < len(b64url); i++ {
		if b64url[i] == last {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("unexpected base64url char %q", last)
	}
	// Flip bit 0 (one of the 2 unused trailing bits in a 43-char encoding of 32 bytes).
	mutatedX := jwkMap["x"][:len(jwkMap["x"])-1] + string(b64url[idx^1])
	jwkMap["x"] = mutatedX
	nonCanonical, err := json.Marshal(jwkMap)
	if err != nil {
		t.Fatalf("marshal nonCanonical: %v", err)
	}
	if _, _, _, reason := parseDeviceStepUpJWK(string(nonCanonical)); reason != ReasonMalformedProof {
		t.Fatalf("parseDeviceStepUpJWK(non-canonical) = %s, want %s", reason, ReasonMalformedProof)
	}

	// 4. Even if an already-paired legacy phone stored a non-canonical
	// key_thumbprint (with flipped trailing base64url bits on X or Y) for the
	// same mathematical EC P-256 point, enrolling the canonical encoding of
	// that same key as its step-up key must still be refused.
	nonCanonThumb := jwkThumbprint(deviceProofKey{
		Crv: "P-256", Kty: "EC", X: mutatedX, Y: jwkMap["y"],
	})
	if nonCanonThumb == sessionKeyThumb {
		t.Fatal("expected non-canonical thumbprint to differ from canonical thumbprint")
	}
	nonCanonPhoneLink, err := sessions.MintPairingLink(PairingRequest{
		UserID: owner.ID, DeviceClass: DevicePhone, BindingClass: BindingDeviceBound, Scopes: Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(nonCanonPhone): %v", err)
	}
	nonCanonRedeem, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: nonCanonPhoneLink.Token,
		Proof: DeviceProof{Value: nonCanonThumb},
		Label: "Legacy Pixel", Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing(nonCanonPhone): %s", reason)
	}
	nonCanonConfirm, err := sessions.ConfirmPairingAsOwner(nonCanonRedeem.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner(nonCanonPhone): %v", err)
	}
	nonCanonCh, reason := sessions.BeginDeviceStepUpEnrollment(nonCanonConfirm.SessionID, false)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(nonCanonPhone): %s", reason)
	}
	if _, reason := sessions.FinishDeviceStepUpEnrollment(
		nonCanonCh.CeremonyID,
		nonCanonConfirm.SessionID,
		sessionKeyJWK,
		signTestStepUpChallenge(t, sessionKeyPriv, nonCanonCh.Challenge),
		StepUpKeyLevelStrongBox,
	); reason != ReasonPasskeyRefused {
		t.Fatalf("enrolling canonical form of non-canonical ordinary device key = %s, want %s", reason, ReasonPasskeyRefused)
	}

	// 5. Real signed ordinary pairing rejects CR/LF in JWK coordinates at
	// decodeProofKey, and a validly signed phone cannot reuse its ordinary key
	// as its step-up key.
	signedDev := newSigningDevice(t)
	crlfJWK := signedDev.jwk
	crlfJWK.X = crlfJWK.X[:10] + "\n" + crlfJWK.X[10:]
	if _, reason := decodeProofKey(crlfJWK); reason != ReasonMalformedProof {
		t.Fatalf("decodeProofKey(embedded LF) = %s, want %s", reason, ReasonMalformedProof)
	}
	signedLink, err := sessions.MintPairingLink(PairingRequest{
		UserID: owner.ID, DeviceClass: DevicePhone, BindingClass: BindingDeviceBound, Scopes: Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(signed): %v", err)
	}
	badProof := DeviceProof{
		Value: signedDev.sign(t, deviceProofHeader{
			Typ: deviceProofType, Alg: deviceProofAlg, JWK: crlfJWK,
		}, deviceProofPayload{
			HTM: "POST", HTP: "/auth/pair", JTI: "jti-crlf", IatMs: sessions.now().UnixMilli(),
		}),
		Method: "POST", Path: "/auth/pair",
	}
	if _, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: signedLink.Token, Proof: badProof, Label: "Bad Phone", Platform: "android",
	}); reason != ReasonMalformedProof {
		t.Fatalf("RedeemPairing(signed LF coordinate) = %s, want %s", reason, ReasonMalformedProof)
	}
	goodRedeem, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: signedLink.Token,
		Proof: signedDev.proof(t, "POST", "/auth/pair", "jti-good", sessions.now()),
		Label: "Signed Pixel", Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing(signed good): %s", reason)
	}
	storedLink, err := sessions.PairingLink(signedLink.Link.ID)
	if err != nil {
		t.Fatalf("PairingLink: %v", err)
	}
	if !PairingLinkAllowsDeviceStepUpEnrollment(storedLink) {
		t.Fatal("expected redeemed full-access phone link to report AllowsDeviceStepUpEnrollment")
	}
	storedBrowserLink, err := sessions.PairingLink(browserLink.Link.ID)
	if err != nil {
		t.Fatalf("PairingLink(browser): %v", err)
	}
	if PairingLinkAllowsDeviceStepUpEnrollment(storedBrowserLink) {
		t.Fatal("expected browser link to NOT report AllowsDeviceStepUpEnrollment")
	}
	goodConfirm, err := sessions.ConfirmPairingAsOwner(goodRedeem.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner(signed good): %v", err)
	}
	signedEnrollCh, reason := sessions.BeginDeviceStepUpEnrollment(goodConfirm.SessionID, false)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(signed good): %s", reason)
	}
	signedKeyJSON, err := json.Marshal(signedDev.jwk)
	if err != nil {
		t.Fatalf("marshal signedDev.jwk: %v", err)
	}
	if _, reason := sessions.FinishDeviceStepUpEnrollment(
		signedEnrollCh.CeremonyID,
		goodConfirm.SessionID,
		string(signedKeyJSON),
		signTestStepUpChallenge(t, signedDev.key, signedEnrollCh.Challenge),
		StepUpKeyLevelStrongBox,
	); reason != ReasonPasskeyRefused {
		t.Fatalf("signed phone enrolling its own ordinary device key = %s, want %s", reason, ReasonPasskeyRefused)
	}
}

func TestDeviceStepUpBrowserInviteAdoptingPhoneRowCannotEnrollWithoutDisclosure(t *testing.T) {
	t.Parallel()
	sessions, _, _, owner := newPasskeyFixture(t)
	phoneKey := newSigningDevice(t)

	// 1. Pair the phone key first as a DevicePhone so the stored device row has class="phone".
	phoneInvite, err := sessions.MintPairingLink(PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  DevicePhone,
		BindingClass: BindingDeviceBound,
		Scopes:       Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(phone): %v", err)
	}
	phoneRedeem, reason := sessions.RedeemPairing(RedemptionRequest{
		Token:    phoneInvite.Token,
		Proof:    phoneKey.proof(t, "POST", "/auth/pair", "jti-phone-1", sessions.now()),
		Label:    "Pixel 9",
		Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing(phone): %s", reason)
	}
	if _, err := sessions.ConfirmPairingAsOwner(phoneRedeem.PairingID, true); err != nil {
		t.Fatalf("ConfirmPairingAsOwner(phone): %v", err)
	}

	// 2. Now mint a full-access BROWSER invitation and redeem it with the SAME phone key.
	// Redemption adopts the existing DevicePhone row, while host confirmation displays
	// AllowsDeviceStepUpEnrollment=false for the browser invitation.
	browserInvite, err := sessions.MintPairingLink(PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  DeviceBrowser,
		BindingClass: BindingDeviceBound,
		Scopes:       Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(browser): %v", err)
	}
	browserRedeem, reason := sessions.RedeemPairing(RedemptionRequest{
		Token:    browserInvite.Token,
		Proof:    phoneKey.proof(t, "POST", "/auth/pair", "jti-browser-adopt", sessions.now()),
		Label:    "Pixel Browser",
		Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing(browser adopt): %s", reason)
	}
	storedBrowserLink, err := sessions.PairingLink(browserInvite.Link.ID)
	if err != nil {
		t.Fatalf("PairingLink(browser adopt): %v", err)
	}
	if PairingLinkAllowsDeviceStepUpEnrollment(storedBrowserLink) {
		t.Fatal("browser invitation must not report AllowsDeviceStepUpEnrollment")
	}
	browserConfirm, err := sessions.ConfirmPairingAsOwner(browserRedeem.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner(browser adopt): %v", err)
	}

	// The adopted browser session holds a generic passkey permit, NOT a device step-up permit.
	if !sessions.HasPasskeyEnrollmentPermit(browserConfirm.SessionID) {
		t.Fatal("expected browser invitation to still grant generic passkey enrollment permit")
	}
	if sessions.HasDeviceStepUpEnrollmentPermit(browserConfirm.SessionID) {
		t.Fatal("browser invitation adopting a phone device row must NOT grant device step-up enrollment permit")
	}
	st, reason := sessions.DeviceStepUpStatusForSession(browserConfirm.SessionID, false)
	if reason.Refused() {
		t.Fatalf("DeviceStepUpStatusForSession: %s", reason)
	}
	if st.CanEnroll {
		t.Fatal("adopted phone session from browser invitation must report CanEnroll=false")
	}
	if _, reason := sessions.BeginDeviceStepUpEnrollment(browserConfirm.SessionID, false); reason != ReasonPasskeyRefused {
		t.Fatalf("BeginDeviceStepUpEnrollment(browser adopt) = %s, want %s", reason, ReasonPasskeyRefused)
	}
}

func TestDeviceStepUpRemoveInvalidatesPendingEnrollmentAndTracksOpenCeremonies(t *testing.T) {
	t.Parallel()
	sessions, _, _, owner := newPasskeyFixture(t)
	link, err := sessions.MintPairingLink(PairingRequest{
		UserID:       owner.ID,
		DeviceClass:  DevicePhone,
		BindingClass: BindingDeviceBound,
		Scopes:       Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	redemption, reason := sessions.RedeemPairing(RedemptionRequest{
		Token:    link.Token,
		Proof:    DeviceProof{Value: "thumb-phone-remove-race"},
		Label:    "Pixel 9",
		Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	confirmed, err := sessions.ConfirmPairingAsOwner(redemption.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner: %v", err)
	}
	phoneSess := confirmed.SessionID

	// Start enrollment ceremony #1 (simulating an enrollment whose Finish is delayed).
	ch1, reason := sessions.BeginDeviceStepUpEnrollment(phoneSess, false)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(1): %s", reason)
	}
	priv1, jwk1 := generateTestStepUpKey(t)
	sig1 := signTestStepUpChallenge(t, priv1, ch1.Challenge)

	// Status authoritatively reports ch1 as open while in flight.
	stOpen, reason := sessions.DeviceStepUpStatusForSession(phoneSess, false)
	if reason.Refused() {
		t.Fatalf("DeviceStepUpStatusForSession(open): %s", reason)
	}
	if !stOpen.PendingEnrollmentCeremoniesAuthoritative || len(stOpen.PendingEnrollmentCeremonyIDs) != 1 || stOpen.PendingEnrollmentCeremonyIDs[0] != ch1.CeremonyID {
		t.Fatalf("status(open) = %+v, want authoritative [%s]", stOpen, ch1.CeremonyID)
	}

	// Enroll an initial key (using step-up proven) so RemoveDeviceStepUpKey clears a real stored key,
	// while ch1 remains pending in flight.
	chInit, reason := sessions.BeginDeviceStepUpEnrollment(phoneSess, true)
	if reason.Refused() {
		t.Fatalf("BeginDeviceStepUpEnrollment(init): %s", reason)
	}
	privInit, jwkInit := generateTestStepUpKey(t)
	if _, reason := sessions.FinishDeviceStepUpEnrollment(
		chInit.CeremonyID, phoneSess, jwkInit,
		signTestStepUpChallenge(t, privInit, chInit.Challenge),
		StepUpKeyLevelTEE,
	); reason.Refused() {
		t.Fatalf("FinishDeviceStepUpEnrollment(init): %s", reason)
	}

	// Explicit removal succeeds while ch1 is still unresolved.
	cleared, reason := sessions.RemoveDeviceStepUpKey(phoneSess)
	if reason.Refused() || !cleared {
		t.Fatalf("RemoveDeviceStepUpKey = %v, %s; want true, none", cleared, reason)
	}

	// Status reports Enrolled=false AND PendingEnrollmentCeremonyIDs=[] (ch1 canceled).
	stAfterRemove, reason := sessions.DeviceStepUpStatusForSession(phoneSess, false)
	if reason.Refused() {
		t.Fatalf("DeviceStepUpStatusForSession(after remove): %s", reason)
	}
	if stAfterRemove.Enrolled {
		t.Fatal("expected Enrolled=false immediately after RemoveDeviceStepUpKey")
	}
	if !stAfterRemove.PendingEnrollmentCeremoniesAuthoritative || len(stAfterRemove.PendingEnrollmentCeremonyIDs) != 0 {
		t.Fatalf("status(after remove) = %+v, want authoritative empty ceremony list", stAfterRemove)
	}

	// Delayed Finish for ch1 arrives AFTER RemoveDeviceStepUpKey: MUST be refused
	// and MUST NOT re-enable the key in SQLite!
	if _, reason := sessions.FinishDeviceStepUpEnrollment(
		ch1.CeremonyID, phoneSess, jwk1, sig1, StepUpKeyLevelStrongBox,
	); reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("delayed FinishDeviceStepUpEnrollment after remove = %s, want %s", reason, ReasonPasskeyChallengeUnknown)
	}
	stFinal, reason := sessions.DeviceStepUpStatusForSession(phoneSess, false)
	if reason.Refused() {
		t.Fatalf("DeviceStepUpStatusForSession(final): %s", reason)
	}
	if stFinal.Enrolled {
		t.Fatal("delayed Finish re-enabled biometric confirmation after explicit removal")
	}
}
