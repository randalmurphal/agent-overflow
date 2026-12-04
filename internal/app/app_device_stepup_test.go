package app

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/transport"
)

func testDeviceStepUpKeyPair(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	x := make([]byte, 32)
	y := make([]byte, 32)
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

func signDeviceStepUpChallenge(t *testing.T, priv *ecdsa.PrivateKey, challengeB64 string) string {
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
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return base64.RawURLEncoding.EncodeToString(sig)
}

func TestAppDeviceStepUpEnrollmentAndStepUpRPCs(t *testing.T) {
	t.Parallel()
	app := accessApp(t)
	state := app.identityState()

	link, err := state.sessions.MintPairingLink(identity.PairingRequest{
		UserID:       state.owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       identity.Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	redemption, reason := state.sessions.RedeemPairing(identity.RedemptionRequest{
		Token:    link.Token,
		Proof:    identity.DeviceProof{Value: "thumb-android-phone"},
		Label:    "Pixel 9",
		Platform: "android",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	confirmed, err := state.sessions.ConfirmPairingAsOwner(redemption.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner: %v", err)
	}
	phoneCtx := callFrom(confirmed.SessionID, false)

	// 1. Fresh host-confirmed phone sees CanEnroll=true, Enrolled=false.
	st, err := app.DeviceStepUpStatus(phoneCtx)
	if err != nil {
		t.Fatalf("DeviceStepUpStatus: %v", err)
	}
	if st.Enrolled || !st.CanEnroll {
		t.Fatalf("status = %+v, want Enrolled=false CanEnroll=true", st)
	}

	// 2. Enroll hardware step-up key using the host-confirmed pairing permit.
	enrollCh, err := app.BeginDeviceStepUpEnrollment(phoneCtx)
	if err != nil {
		t.Fatalf("BeginDeviceStepUpEnrollment: %v", err)
	}
	stPending, err := app.DeviceStepUpStatus(phoneCtx)
	if err != nil {
		t.Fatalf("DeviceStepUpStatus(pending): %v", err)
	}
	if !stPending.PendingEnrollmentCeremoniesAuthoritative || len(stPending.PendingEnrollmentCeremonyIDs) != 1 || stPending.PendingEnrollmentCeremonyIDs[0] != enrollCh.CeremonyID {
		t.Fatalf("status(pending) = %+v, want authoritative [%s]", stPending, enrollCh.CeremonyID)
	}
	priv, jwk := testDeviceStepUpKeyPair(t)
	enrolled, err := app.FinishDeviceStepUpEnrollment(
		phoneCtx,
		enrollCh.CeremonyID,
		jwk,
		signDeviceStepUpChallenge(t, priv, enrollCh.Challenge),
		identity.StepUpKeyLevelStrongBox,
	)
	if err != nil {
		t.Fatalf("FinishDeviceStepUpEnrollment: %v", err)
	}
	if !enrolled.Enrolled || enrolled.KeyLevel != identity.StepUpKeyLevelStrongBox || len(enrolled.PendingEnrollmentCeremonyIDs) != 0 {
		t.Fatalf("enrolled = %+v, want strongbox with no open ceremonies", enrolled)
	}

	// 3. Permit is spent; re-enrolling without a step-up proof returns StepUpRequired.
	if _, err := app.BeginDeviceStepUpEnrollment(phoneCtx); err == nil {
		t.Fatal("second BeginDeviceStepUpEnrollment without step-up succeeded")
	} else if frame, ok := transport.AuthzFrame(err); !ok || frame.Code != transport.ErrCodeStepUpRequired {
		t.Fatalf("err = %v, want step_up_required", err)
	}

	// 4. Satisfy step-up via BeginDeviceStepUp -> FinishDeviceStepUp and spend the grant.
	stepCh, err := app.BeginDeviceStepUp(phoneCtx)
	if err != nil {
		t.Fatalf("BeginDeviceStepUp: %v", err)
	}
	grant, err := app.FinishDeviceStepUp(phoneCtx, stepCh.CeremonyID, signDeviceStepUpChallenge(t, priv, stepCh.Challenge))
	if err != nil {
		t.Fatalf("FinishDeviceStepUp: %v", err)
	}
	if grant.Token == "" {
		t.Fatal("FinishDeviceStepUp returned empty token")
	}
	if !StepUpProof(app, confirmed.SessionID, grant.Token) {
		t.Fatal("StepUpProof rejected valid device step-up token")
	}
	if StepUpProof(app, confirmed.SessionID, grant.Token) {
		t.Fatal("StepUpProof accepted replayed device step-up token")
	}

	// 5. Removing the key clears it cleanly.
	removed, err := app.RemoveDeviceStepUpKey(phoneCtx)
	if err != nil || !removed {
		t.Fatalf("RemoveDeviceStepUpKey = %v, %v; want true, nil", removed, err)
	}
	after, err := app.DeviceStepUpStatus(phoneCtx)
	if err != nil {
		t.Fatalf("DeviceStepUpStatus(after remove): %v", err)
	}
	if after.Enrolled {
		t.Fatalf("after remove status = %+v, want Enrolled=false", after)
	}
}

func TestAppPairingViewsExposeStepUpEnrollmentPolicy(t *testing.T) {
	t.Parallel()
	app := accessApp(t)
	state := app.identityState()

	fullPhone, err := state.sessions.MintPairingLink(identity.PairingRequest{
		UserID:       state.owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       identity.Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(full phone): %v", err)
	}
	viewPhone, err := state.sessions.MintPairingLink(identity.PairingRequest{
		UserID:       state.owner.ID,
		DeviceClass:  identity.DevicePhone,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       []identity.Scope{identity.Scope(transport.ScopeThreadsRead)},
	})
	if err != nil {
		t.Fatalf("MintPairingLink(view-only phone): %v", err)
	}
	fullBrowser, err := state.sessions.MintPairingLink(identity.PairingRequest{
		UserID:       state.owner.ID,
		DeviceClass:  identity.DeviceBrowser,
		BindingClass: identity.BindingDeviceBound,
		Scopes:       identity.Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink(full browser): %v", err)
	}

	want := map[string]bool{
		fullPhone.Link.ID:   true,
		viewPhone.Link.ID:   false,
		fullBrowser.Link.ID: false,
	}
	// Verify policy both before redemption (pending) and after redemption (ready to confirm).
	checkViews := func(stage string) {
		t.Helper()
		for id, wantAllow := range want {
			status, err := app.DevicePairingStatus(id)
			if err != nil {
				t.Fatalf("%s: DevicePairingStatus(%s): %v", stage, id, err)
			}
			if status.AllowsDeviceStepUpEnrollment != wantAllow {
				t.Fatalf("%s: DevicePairingStatus(%s).AllowsDeviceStepUpEnrollment = %v, want %v", stage, id, status.AllowsDeviceStepUpEnrollment, wantAllow)
			}
		}

		overview, err := app.GetAccessOverview()
		if err != nil {
			t.Fatalf("%s: GetAccessOverview: %v", stage, err)
		}
		seen := map[string]bool{}
		for _, p := range overview.PendingPairings {
			if wantAllow, ok := want[p.LinkID]; ok {
				seen[p.LinkID] = true
				if p.AllowsDeviceStepUpEnrollment != wantAllow {
					t.Fatalf("%s: PendingPairing(%s).AllowsDeviceStepUpEnrollment = %v, want %v", stage, p.LinkID, p.AllowsDeviceStepUpEnrollment, wantAllow)
				}
			}
		}
		if len(seen) != len(want) {
			t.Fatalf("%s: overview pending pairings saw %d of %d links", stage, len(seen), len(want))
		}
	}

	checkViews("pending")

	for i, token := range []string{fullPhone.Token, viewPhone.Token, fullBrowser.Token} {
		if _, reason := state.sessions.RedeemPairing(identity.RedemptionRequest{
			Token:    token,
			Proof:    identity.DeviceProof{Value: "thumb-policy-" + string(rune('a'+i))},
			Label:    "Device",
			Platform: "android",
		}); reason.Refused() {
			t.Fatalf("RedeemPairing(%d): %s", i, reason)
		}
	}

	checkViews("redeemed")
}
