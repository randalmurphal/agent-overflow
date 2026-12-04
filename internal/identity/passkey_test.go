package identity

import (
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/store"

	"github.com/go-webauthn/webauthn/protocol"
)

// newPasskeyFixture is newFixture with a relying party installed, which
// is what every passkey surface refuses without.
func newPasskeyFixture(t *testing.T) (*Sessions, *store.Store, *clock, store.User) {
	t.Helper()
	sessions, st, c, owner, _ := newFixture(t)
	sessions.SetRelyingParties(testRelyingParties)
	return sessions, st, c, owner
}

// enroll runs a whole registration ceremony and returns the stored row.
func enroll(t *testing.T, s *Sessions, userID string, auth *softAuthenticator) store.Passkey {
	t.Helper()
	challenge, reason := s.BeginPasskeyRegistration(userID, "", "Phone", testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration: %s", reason)
	}
	row, reason := s.FinishPasskeyRegistration(challenge.CeremonyID, "", auth.register(t, challenge, testOrigin))
	if reason.Refused() {
		t.Fatalf("FinishPasskeyRegistration: %s", reason)
	}
	return row
}

// signIn runs a whole sign-in ceremony for a device presenting thumbprint.
func signIn(t *testing.T, s *Sessions, auth *softAuthenticator, thumbprint string) (PasskeySignIn, Reason) {
	t.Helper()
	challenge, reason := s.BeginPasskeySignIn(testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn: %s", reason)
	}
	return s.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: challenge.CeremonyID,
		Response:   auth.assert(t, challenge, testOrigin),
		Proof:      bearerProof(thumbprint),
		Label:      "Laptop browser",
		Platform:   "linux",
		Peer:       "192.0.2.10:44321",
	})
}

// signedInSession signs the browser presenting thumb-laptop in with auth, as
// the owner's own browser would, and returns its session.
func signedInSession(t *testing.T, s *Sessions, auth *softAuthenticator) store.Session {
	t.Helper()
	result, reason := signIn(t, s, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("sign in: %s", reason)
	}
	session, err := s.store.GetSession(result.Tokens.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	return session
}

func TestPasskeyRegistrationRecordsWhatTheCeremonyReported(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	auth.backupEligible, auth.backupState = true, true

	row := enroll(t, sessions, owner.ID, auth)

	if row.UserID != owner.ID || row.Label != "Phone" {
		t.Fatalf("the row did not record its account or label: %+v", row)
	}
	if string(row.CredentialID) != string(auth.credentialID) {
		t.Fatal("the row must record the authenticator's own credential id")
	}
	if row.RPID != testRPID {
		t.Fatalf("rpId = %q, want the relying party the ceremony ran under", row.RPID)
	}
	if !row.UserVerified {
		t.Fatal("a ceremony that verified the person must record it")
	}
	if !row.BackupEligible || !row.BackupState {
		t.Fatalf("the synced-credential flags did not survive: %+v", row)
	}
	if len(row.Transports) == 0 {
		t.Fatal("the browser's transport hints must be recorded")
	}
	if row.CloneWarning {
		t.Fatal("a fresh credential has no counter anomaly")
	}
}

// The library will validate the same SessionData twice quite happily, so
// single use is entirely this package's. Everything else in the passkey
// design rests on it: a captured assertion is only worthless because the
// challenge it answers is gone.
func TestAPasskeyChallengeIsAnsweredOnce(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)

	challenge, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration: %s", reason)
	}
	response := auth.register(t, challenge, testOrigin)
	if _, reason := sessions.FinishPasskeyRegistration(challenge.CeremonyID, "", response); reason.Refused() {
		t.Fatalf("first finish: %s", reason)
	}
	_, reason = sessions.FinishPasskeyRegistration(challenge.CeremonyID, "", response)
	if reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("a second finish answered %s, want %s", reason, ReasonPasskeyChallengeUnknown)
	}
}

// A finish that FAILS spends the challenge too. Leaving it answerable
// would let a caller try responses against one challenge until one
// verified.
func TestAFailedFinishStillSpendsItsChallenge(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)

	challenge, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration: %s", reason)
	}
	if _, reason := sessions.FinishPasskeyRegistration(challenge.CeremonyID, "", []byte("{")); reason != ReasonPasskeyRefused {
		t.Fatalf("an unreadable response answered %s, want %s", reason, ReasonPasskeyRefused)
	}
	_, reason = sessions.FinishPasskeyRegistration(challenge.CeremonyID, "", auth.register(t, challenge, testOrigin))
	if reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("the challenge survived a failed finish: %s", reason)
	}
}

func TestAPasskeyChallengeExpires(t *testing.T) {
	sessions, _, c, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)

	challenge, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration: %s", reason)
	}
	response := auth.register(t, challenge, testOrigin)
	c.advance(PasskeyCeremonyTTL + time.Second)

	if _, reason := sessions.FinishPasskeyRegistration(challenge.CeremonyID, "", response); reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("an expired challenge answered %s, want %s", reason, ReasonPasskeyChallengeUnknown)
	}
}

// A registration answered at an origin this backend does not serve is
// refused. It is the one property the RP ID cannot carry by itself: an
// authenticator binds to a DOMAIN, and several ports on that domain are
// several origins.
func TestAPasskeyCeremonyIsBoundToItsOrigin(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)

	challenge, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration: %s", reason)
	}
	_, reason = sessions.FinishPasskeyRegistration(
		challenge.CeremonyID, "", auth.register(t, challenge, "http://localhost:9999"))
	if reason != ReasonPasskeyRefused {
		t.Fatalf("a response from another origin answered %s, want %s", reason, ReasonPasskeyRefused)
	}
}

func TestPasskeySignInMintsALiveSessionForANewDevice(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)

	result, reason := signIn(t, sessions, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("FinishPasskeySignIn: %s", reason)
	}
	if result.Tokens.AwaitingConfirmation {
		t.Fatal("a passkey assertion is the owner; there is nothing to confirm")
	}
	if result.Tokens.Credential == "" || result.Tokens.RefreshSecret == "" {
		t.Fatalf("the sign-in must issue a renewable pair: %+v", result.Tokens)
	}
	if len(result.Tokens.Scopes) != len(Scopes) {
		t.Fatalf("a passkey sign-in holds full access, got %v", result.Tokens.Scopes)
	}
	if _, reason := sessions.Live(result.Tokens.SessionID); reason.Refused() {
		t.Fatalf("the session must admit calls immediately, got %s", reason)
	}
	device, err := st.GetDevice(result.DeviceID)
	if err != nil {
		t.Fatalf("GetDevice: %v", err)
	}
	if device.Class != string(DeviceBrowser) {
		t.Fatalf("class = %q, want the class this backend decides, not one the request named", device.Class)
	}
	if device.UserID != owner.ID {
		t.Fatalf("the device must belong to the account the credential does, got %s", device.UserID)
	}
}

// Re-authenticating from a browser this backend already knows is the same
// device, and pairing's adoption rule is what says so.
func TestPasskeySignInAdoptsADeviceItAlreadyKnows(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)

	first, reason := signIn(t, sessions, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("first sign-in: %s", reason)
	}
	second, reason := signIn(t, sessions, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("second sign-in: %s", reason)
	}
	if first.DeviceID != second.DeviceID {
		t.Fatalf("re-auth minted a second device row: %s then %s", first.DeviceID, second.DeviceID)
	}
	if first.Tokens.SessionID == second.Tokens.SessionID {
		t.Fatal("re-auth must mint a FRESH session, not hand back the old one")
	}
	devices, err := st.ListDevicesForUser(owner.ID)
	if err != nil {
		t.Fatalf("ListDevicesForUser: %v", err)
	}
	browsers := 0
	for _, device := range devices {
		if device.Class == string(DeviceBrowser) {
			browsers++
		}
	}
	if browsers != 1 {
		t.Fatalf("two sign-ins from one browser left %d device rows", browsers)
	}
}

// The passkey proves the PERSON. The device proof is what a revocation
// reaches, so a sign-in without one would mint a session nothing could
// withdraw.
func TestPasskeySignInRefusesWithoutADeviceProof(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)

	challenge, reason := sessions.BeginPasskeySignIn(testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn: %s", reason)
	}
	_, reason = sessions.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: challenge.CeremonyID,
		Response:   auth.assert(t, challenge, testOrigin),
	})
	if reason != ReasonMissingProof {
		t.Fatalf("a sign-in with no device proof answered %s, want %s", reason, ReasonMissingProof)
	}
}

func TestPasskeySignInRefusesARevokedDevice(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)

	first, reason := signIn(t, sessions, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("first sign-in: %s", reason)
	}
	if _, err := sessions.RevokeDevice(first.DeviceID); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	if _, reason := signIn(t, sessions, auth, "thumb-laptop"); reason != ReasonRevokedDevice {
		t.Fatalf("a revoked device signed back in with a passkey: %s", reason)
	}
	rows, err := st.ListRecentAuthAudit(10)
	if err != nil {
		t.Fatalf("ListRecentAuthAudit: %v", err)
	}
	if len(rows) == 0 || rows[0].Event != string(AuditPasskeyRefused) || rows[0].Reason != ReasonRevokedDevice.Code() || rows[0].UserID != owner.ID {
		t.Fatalf("revoked-device passkey refusal audit = %+v, want event=%q reason=%q user_id=%q", rows, AuditPasskeyRefused, ReasonRevokedDevice.Code(), owner.ID)
	}
}

// The counter is evidence, never a verdict: authenticators that keep none
// report zero forever, so refusing on it would sign people out of working
// keys.
func TestAPasskeyCounterThatDoesNotAdvanceIsFlaggedAndAdmitted(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	row := enroll(t, sessions, owner.ID, auth)

	if _, reason := signIn(t, sessions, auth, "thumb-laptop"); reason.Refused() {
		t.Fatalf("first sign-in: %s", reason)
	}
	auth.freezeCounter = true
	result, reason := signIn(t, sessions, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("a stalled counter must not refuse the sign-in, got %s", reason)
	}
	if !result.CloneWarning {
		t.Fatal("a stalled counter must be reported to the caller")
	}
	stored, err := st.PasskeyByCredentialID(row.CredentialID)
	if err != nil {
		t.Fatalf("PasskeyByCredentialID: %v", err)
	}
	if !stored.CloneWarning {
		t.Fatal("the anomaly must be persisted, so a list can surface it later")
	}
	if stored.LastUsedAt == 0 {
		t.Fatal("a successful assertion must stamp the row")
	}
}

// The step-up decision reads the ASSERTION's own flags. The stored
// credential's UV bit latches at registration, so a credential enrolled
// with verification would answer yes forever.
func TestStepUpCeremonyDemandsVerificationOfThisTouch(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	session := signedInSession(t, sessions, auth)

	challenge, reason := sessions.BeginPasskeyStepUp(session.ID, testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyStepUp: %s", reason)
	}
	assertionDemandsVerification(t, challenge)

	// The same credential, presented without verifying the person.
	auth.userVerified = false
	if _, reason := sessions.FinishPasskeyStepUp(challenge.CeremonyID, session.ID, auth.assert(t, challenge, testOrigin), ""); reason != ReasonPasskeyRefused {
		t.Fatalf("a presence-only assertion proved step-up: %s", reason)
	}
	rows, err := st.ListRecentAuthAudit(10)
	if err != nil {
		t.Fatalf("ListRecentAuthAudit: %v", err)
	}
	if len(rows) == 0 || rows[0].Event != string(AuditPasskeyRefused) || rows[0].SessionID != session.ID {
		t.Fatalf("denied step-up audit = %+v, want event=%q session_id=%q", rows, AuditPasskeyRefused, session.ID)
	}
}

// The tripwire for the one field whose loss is silent: a ceremony whose
// SessionData no longer demands verification downgrades step-up to
// presence and nothing else changes.
func TestEveryDiscoverableCeremonyRecordsThatVerificationIsRequired(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	session := signedInSession(t, sessions, auth)

	signInChallenge, reason := sessions.BeginPasskeySignIn(testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn: %s", reason)
	}
	stepUpChallenge, reason := sessions.BeginPasskeyStepUp(session.ID, testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyStepUp: %s", reason)
	}
	for name, id := range map[string]string{
		"sign-in": signInChallenge.CeremonyID,
		"step-up": stepUpChallenge.CeremonyID,
	} {
		sessions.passkeyMu.Lock()
		ceremony := sessions.ceremonies[id]
		sessions.passkeyMu.Unlock()
		if ceremony.session.UserVerification != protocol.VerificationRequired {
			t.Fatalf("the %s ceremony recorded userVerification=%q, want %q — the library reads THIS "+
				"field at finish, so a lost value is a silent downgrade to presence-only",
				name, ceremony.session.UserVerification, protocol.VerificationRequired)
		}
	}
}

func TestStepUpTokenIsSpentOnceAndBoundToItsSession(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	session := signedInSession(t, sessions, auth)
	other := signedInSession(t, sessions, auth)

	challenge, reason := sessions.BeginPasskeyStepUp(session.ID, testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyStepUp: %s", reason)
	}
	grant, reason := sessions.FinishPasskeyStepUp(challenge.CeremonyID, session.ID, auth.assert(t, challenge, testOrigin), "")
	if reason.Refused() {
		t.Fatalf("FinishPasskeyStepUp: %s", reason)
	}
	if sessions.SpendStepUpToken(other.ID, grant.Token) {
		t.Fatal("a token proved step-up for a session that did not earn it")
	}
	if sessions.SpendStepUpToken(session.ID, grant.Token) {
		t.Fatal("a wrong-session attempt must consume the token, so ids cannot be probed")
	}
}

func TestStepUpTokenProvesOneCall(t *testing.T) {
	sessions, _, c, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	session := signedInSession(t, sessions, auth)

	prove := func() StepUpGrant {
		t.Helper()
		challenge, reason := sessions.BeginPasskeyStepUp(session.ID, testRPID)
		if reason.Refused() {
			t.Fatalf("BeginPasskeyStepUp: %s", reason)
		}
		grant, reason := sessions.FinishPasskeyStepUp(challenge.CeremonyID, session.ID, auth.assert(t, challenge, testOrigin), "")
		if reason.Refused() {
			t.Fatalf("FinishPasskeyStepUp: %s", reason)
		}
		return grant
	}

	first := prove()
	if !sessions.SpendStepUpToken(session.ID, first.Token) {
		t.Fatal("a fresh token must prove step-up")
	}
	if sessions.SpendStepUpToken(session.ID, first.Token) {
		t.Fatal("a token that survived its call would be standing elevation")
	}

	second := prove()
	c.advance(StepUpTokenTTL + time.Second)
	if sessions.SpendStepUpToken(session.ID, second.Token) {
		t.Fatal("an expired token must prove nothing")
	}
}

// A challenge minted for one ceremony must not be finishable as another:
// a sign-in and a step-up produce very different things from the same
// assertion shape.
func TestAPasskeyChallengeCannotChangeItsPurpose(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	session := signedInSession(t, sessions, auth)

	stepUp, reason := sessions.BeginPasskeyStepUp(session.ID, testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyStepUp: %s", reason)
	}
	_, reason = sessions.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: stepUp.CeremonyID,
		Response:   auth.assert(t, stepUp, testOrigin),
		Proof:      bearerProof("thumb-laptop"),
	})
	if reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("a step-up challenge was finished as a sign-in: %s", reason)
	}

	signInChallenge, reason := sessions.BeginPasskeySignIn(testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn: %s", reason)
	}
	if _, reason := sessions.FinishPasskeyStepUp(signInChallenge.CeremonyID, session.ID, auth.assert(t, signInChallenge, testOrigin), ""); reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("a sign-in challenge was finished as a step-up: %s", reason)
	}
}

// No canonical domain means no RP ID, and a credential cannot be bound to
// an address. Every surface says so rather than guessing a name.
func TestPasskeysAreUnavailableWithoutARelyingParty(t *testing.T) {
	sessions, _, _, owner, device := newFixture(t)
	session, _ := mustMint(t, sessions, owner, device, time.Hour)

	if sessions.PasskeysAvailableFor(testRPID) {
		t.Fatal("a backend with no relying party must not offer passkeys")
	}
	if _, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", testRPID); reason != ReasonPasskeyUnavailable {
		t.Fatalf("registration answered %s, want %s", reason, ReasonPasskeyUnavailable)
	}
	if _, reason := sessions.BeginPasskeySignIn(testRPID); reason != ReasonPasskeyUnavailable {
		t.Fatalf("sign-in answered %s, want %s", reason, ReasonPasskeyUnavailable)
	}
	if _, reason := sessions.BeginPasskeyStepUp(session.ID, testRPID); reason != ReasonPasskeyUnavailable {
		t.Fatalf("step-up answered %s, want %s", reason, ReasonPasskeyUnavailable)
	}

	sessions.SetRelyingParties(func() []RelyingParty { return []RelyingParty{{ID: "backend.example"}} })
	if sessions.PasskeysAvailableFor("backend.example") {
		t.Fatal("a relying party naming no origin can verify nothing and must not be offered")
	}
}

// A credential registered under a domain the owner has since changed is
// still LISTED, and can no longer assert. Both halves matter: the person
// needs to see the row to delete it, and the ceremony must not verify an
// assertion bound to a name this backend no longer answers to.
func TestAPasskeyOutlivesItsDomainAsAListingAndNotAsACredential(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)

	moved := RelyingParty{
		ID: "backend.example", DisplayName: testRPLabel,
		Origins: []string{"https://backend.example"},
	}
	sessions.SetRelyingParties(func() []RelyingParty { return []RelyingParty{moved} })

	listed, err := sessions.ListPasskeys(owner.ID)
	if err != nil {
		t.Fatalf("ListPasskeys: %v", err)
	}
	if len(listed) != 1 || listed[0].RPID != testRPID {
		t.Fatalf("the stale credential must still be listed with its own RP ID: %+v", listed)
	}

	challenge, reason := sessions.BeginPasskeySignIn("backend.example")
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn: %s", reason)
	}
	// The authenticator still holds the old RP ID, which is exactly what
	// makes the credential dead: it will only ever answer for that name.
	_, reason = sessions.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: challenge.CeremonyID,
		Response:   auth.assert(t, challenge, "https://backend.example"),
		Proof:      bearerProof("thumb-laptop"),
	})
	if reason != ReasonPasskeyRefused {
		t.Fatalf("a credential bound to another domain signed in: %s", reason)
	}
}

// Deleting a credential removes a way to sign in again. It does not end a
// session that credential already minted — that is what revocation is
// for, and the surface's wording says so.
func TestDeletingAPasskeyEndsNoSession(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	row := enroll(t, sessions, owner.ID, auth)

	result, reason := signIn(t, sessions, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("sign-in: %s", reason)
	}
	removed, err := sessions.DeletePasskey(owner.ID, row.ID)
	if err != nil || !removed {
		t.Fatalf("DeletePasskey: %v %v", removed, err)
	}
	if _, reason := sessions.Live(result.Tokens.SessionID); reason.Refused() {
		t.Fatalf("deleting a credential ended a session it had already minted: %s", reason)
	}
	removed, err = sessions.DeletePasskey(owner.ID, row.ID)
	if err != nil || removed {
		t.Fatalf("a second delete is a no-op, not an error: %v %v", removed, err)
	}
}

// The book is bounded, and it drops the oldest entry rather than refusing
// a begin: refusing would let repeated begin requests prevent the owner
// from starting their own sign-in.
func TestTheCeremonyBookIsBoundedAndKeepsTheNewest(t *testing.T) {
	sessions, _, _, _ := newPasskeyFixture(t)

	var newest PasskeyChallenge
	for range passkeyCeremonyLimit * 3 {
		challenge, reason := sessions.BeginPasskeySignIn(testRPID)
		if reason.Refused() {
			t.Fatalf("BeginPasskeySignIn: %s", reason)
		}
		newest = challenge
	}
	sessions.passkeyMu.Lock()
	held := len(sessions.ceremonies)
	_, keptNewest := sessions.ceremonies[newest.CeremonyID]
	sessions.passkeyMu.Unlock()

	if held > passkeyCeremonyLimit {
		t.Fatalf("the book held %d challenges, want at most %d", held, passkeyCeremonyLimit)
	}
	if !keptNewest {
		t.Fatal("the cap dropped the challenge somebody is about to answer")
	}
}

// The cap is PER PURPOSE, and eviction never crosses a purpose boundary.
// Sign-in is the one ceremony a caller holding nothing can begin, so a
// single book would let a run of them flush the registration and step-up
// challenges a session-bound surface had just minted, and the person at
// that surface would see their touch refused for no reason they could act
// on.
func TestTheCeremonyBookIsCappedPerPurpose(t *testing.T) {
	sessions, _, c, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	signedIn, reason := signIn(t, sessions, auth, "thumb-laptop")
	if reason.Refused() {
		t.Fatalf("sign-in: %s", reason)
	}

	// Both session-bound ceremonies are minted FIRST, so under a shared
	// book they are the oldest entries and the ones a cap would spend.
	registration, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration: %s", reason)
	}
	c.advance(time.Millisecond)
	stepUp, reason := sessions.BeginPasskeyStepUp(signedIn.Tokens.SessionID, testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyStepUp: %s", reason)
	}

	// Well past the cap, and inside the ceremony TTL throughout so nothing
	// here is expiry rather than eviction.
	for range passkeyCeremonyLimit * 3 {
		c.advance(time.Millisecond)
		if _, reason := sessions.BeginPasskeySignIn(testRPID); reason.Refused() {
			t.Fatalf("BeginPasskeySignIn: %s", reason)
		}
	}

	sessions.passkeyMu.Lock()
	_, keptRegistration := sessions.ceremonies[registration.CeremonyID]
	_, keptStepUp := sessions.ceremonies[stepUp.CeremonyID]
	signIns := countPurpose(sessions.ceremonies, purposeSignIn)
	sessions.passkeyMu.Unlock()

	if !keptRegistration {
		t.Fatal("a run of sign-in begins evicted a registration challenge")
	}
	if !keptStepUp {
		t.Fatal("a run of sign-in begins evicted a step-up challenge")
	}
	if signIns > passkeyCeremonyLimit {
		t.Fatalf("the book held %d sign-in challenges, want at most %d", signIns, passkeyCeremonyLimit)
	}
}

// The account's handle is minted once and never re-minted, because it is
// what an authenticator stored alongside the credential: a second one
// would make every existing credential resolve to nothing.
func TestTheWebAuthnHandleIsMintedOncePerAccount(t *testing.T) {
	sessions, st, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)

	first := auth.userHandle
	if len(first) != webAuthnUserHandleBytes {
		t.Fatalf("handle is %d bytes, want %d", len(first), webAuthnUserHandleBytes)
	}
	second := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, second)
	if string(second.userHandle) != string(first) {
		t.Fatal("a second registration must enroll against the account's existing handle")
	}
	resolved, err := st.UserByWebAuthnHandle(first)
	if err != nil || resolved.ID != owner.ID {
		t.Fatalf("the handle must resolve its account: %v %v", resolved.ID, err)
	}
}

func TestPasskeyMultiRPSelectsMatchingHost(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	canonicalRP := RelyingParty{ID: "ao.example.test", DisplayName: testRPLabel, Origins: []string{"https://ao.example.test"}}
	tailnetRP := RelyingParty{ID: "mac.tail.ts.net", DisplayName: testRPLabel, Origins: []string{"https://mac.tail.ts.net"}}
	sessions.SetRelyingParties(func() []RelyingParty { return []RelyingParty{canonicalRP, tailnetRP} })

	if !sessions.PasskeysAvailableFor("ao.example.test") || !sessions.PasskeysAvailableFor("mac.tail.ts.net.") {
		t.Fatal("both live relying parties must be available")
	}
	if sessions.PasskeysAvailableFor("other.example.test") || sessions.PasskeysAvailableFor("") {
		t.Fatal("unknown host must not be available")
	}
	if !sessions.PasskeysAvailableFor("https://mac.tail.ts.net") {
		t.Fatal("exact tailnet HTTPS origin must be available")
	}
	if sessions.PasskeysAvailableFor("http://mac.tail.ts.net") || sessions.PasskeysAvailableFor("https://mac.tail.ts.net:9999") {
		t.Fatal("wrong scheme or port for tailnet RP must not be available")
	}
	if _, reason := sessions.BeginPasskeySignIn("other.example.test"); reason != ReasonPasskeyUnavailable {
		t.Fatalf("BeginPasskeySignIn(unknown) = %s, want %s", reason, ReasonPasskeyUnavailable)
	}

	tailnetAuth := newSoftAuthenticator(t)
	ch, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", "mac.tail.ts.net")
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration(tailnet): %s", reason)
	}
	row, reason := sessions.FinishPasskeyRegistration(ch.CeremonyID, "", tailnetAuth.register(t, ch, "https://mac.tail.ts.net"))
	if reason.Refused() {
		t.Fatalf("FinishPasskeyRegistration(tailnet): %s", reason)
	}
	if row.RPID != "mac.tail.ts.net" {
		t.Fatalf("RPID = %q, want mac.tail.ts.net", row.RPID)
	}

	// Sign-in on tailnet succeeds with the tailnet credential; sign-in on
	// canonical domain refuses the tailnet credential.
	signCh, reason := sessions.BeginPasskeySignIn("mac.tail.ts.net")
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn(tailnet): %s", reason)
	}
	if _, reason := sessions.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: signCh.CeremonyID,
		Response:   tailnetAuth.assert(t, signCh, "https://mac.tail.ts.net"),
		Proof:      bearerProof("thumb-tailnet"),
	}); reason.Refused() {
		t.Fatalf("FinishPasskeySignIn(tailnet): %s", reason)
	}

	canonicalCh, reason := sessions.BeginPasskeySignIn("ao.example.test")
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn(canonical): %s", reason)
	}
	if _, reason := sessions.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: canonicalCh.CeremonyID,
		Response:   tailnetAuth.assert(t, canonicalCh, "https://ao.example.test"),
		Proof:      bearerProof("thumb-canonical"),
	}); reason != ReasonPasskeyRefused {
		t.Fatalf("tailnet credential signed in on canonical domain: %s", reason)
	}

	// Stored RPID enforcement independent of authenticator rpIdHash: loading
	// the user for ao.example.test must exclude credentials stored under
	// mac.tail.ts.net, and vice versa.
	canonUser, err := sessions.passkeyUser(owner.ID, "ao.example.test")
	if err != nil {
		t.Fatalf("passkeyUser(canonical): %v", err)
	}
	if len(canonUser.credentials) != 0 {
		t.Fatalf("passkeyUser(canonical) returned %d credentials from another RP, want 0", len(canonUser.credentials))
	}
	tailnetUser, err := sessions.passkeyUser(owner.ID, "mac.tail.ts.net")
	if err != nil {
		t.Fatalf("passkeyUser(tailnet): %v", err)
	}
	if len(tailnetUser.credentials) != 1 {
		t.Fatalf("passkeyUser(tailnet) returned %d credentials, want 1", len(tailnetUser.credentials))
	}
}

func TestPasskeyEnrollmentPermitRulesAndConsumption(t *testing.T) {
	pairAndConfirm := func(t *testing.T, s *Sessions, owner store.User, class DeviceClass, scopes []Scope, purpose PairingPurpose, ownerPresent bool, thumb string) string {
		t.Helper()
		link, err := s.MintPairingLink(PairingRequest{
			UserID: owner.ID, DeviceClass: class, BindingClass: BindingDeviceBound,
			Scopes: scopes, Purpose: purpose,
		})
		if err != nil {
			t.Fatalf("MintPairingLink: %v", err)
		}
		proof := bearerProof(thumb)
		if purpose == PairingPurposeOwnDevice {
			dev := newSigningDevice(t)
			proof = dev.proof(t, "POST", "/auth/pair", link.Token, s.now())
		}
		redemption, reason := s.RedeemPairing(RedemptionRequest{
			Token: link.Token, Proof: proof, Label: "Browser",
		})
		if reason.Refused() {
			t.Fatalf("RedeemPairing: %s", reason)
		}
		confirmed, err := s.ConfirmPairingAsOwner(redemption.PairingID, ownerPresent)
		if err != nil {
			t.Fatalf("ConfirmPairingAsOwner: %v", err)
		}
		return confirmed.SessionID
	}

	t.Run("host-confirmed full-access browser and phone receive single-use permit", func(t *testing.T) {
		sessions, _, _, owner := newPasskeyFixture(t)
		sessID := pairAndConfirm(t, sessions, owner, DevicePhone, Scopes, "own-device", true, "thumb-phone")
		if !sessions.HasPasskeyEnrollmentPermit(sessID) {
			t.Fatal("host-confirmed full-access phone pairing did not receive permit")
		}
		// Permit is NOT a step-up token.
		if sessions.SpendStepUpToken(sessID, sessID) {
			t.Fatal("enrollment permit satisfied SpendStepUpToken")
		}

		// Dismissing/failing a first ceremony leaves the permit retryable.
		first, reason := sessions.BeginPairedPasskeyRegistration(owner.ID, sessID, "iPhone", testRPID)
		if reason.Refused() {
			t.Fatalf("first BeginPairedPasskeyRegistration: %s", reason)
		}
		if _, reason := sessions.FinishPasskeyRegistration(first.CeremonyID, sessID, []byte("{")); reason != ReasonPasskeyRefused {
			t.Fatalf("bad finish = %s, want %s", reason, ReasonPasskeyRefused)
		}
		if !sessions.HasPasskeyEnrollmentPermit(sessID) {
			t.Fatal("failed registration consumed permit instead of allowing retry")
		}

		// Another session cannot finish this session's ceremony.
		otherID := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", true, "thumb-other")
		second, reason := sessions.BeginPairedPasskeyRegistration(owner.ID, sessID, "iPhone", testRPID)
		if reason.Refused() {
			t.Fatalf("second BeginPairedPasskeyRegistration: %s", reason)
		}
		auth := newSoftAuthenticator(t)
		resp := auth.register(t, second, testOrigin)
		if _, reason := sessions.FinishPasskeyRegistration(second.CeremonyID, otherID, resp); reason != ReasonPasskeyRefused {
			t.Fatalf("wrong-session finish = %s, want %s", reason, ReasonPasskeyRefused)
		}

		// True concurrent finish race: start two ceremonies while the permit is
		// live, build valid responses for both, then release both finishes
		// simultaneously. Strictly one must commit and one must be refused.
		third, reason := sessions.BeginPairedPasskeyRegistration(owner.ID, sessID, "iPhone", testRPID)
		if reason.Refused() {
			t.Fatalf("third BeginPairedPasskeyRegistration: %s", reason)
		}
		racer, reason := sessions.BeginPairedPasskeyRegistration(owner.ID, sessID, "iPhone", testRPID)
		if reason.Refused() {
			t.Fatalf("racing BeginPairedPasskeyRegistration: %s", reason)
		}
		resp1 := auth.register(t, third, testOrigin)
		auth2 := newSoftAuthenticator(t)
		resp2 := auth2.register(t, racer, testOrigin)

		start := make(chan struct{})
		reasons := make([]Reason, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, reasons[0] = sessions.FinishPasskeyRegistration(third.CeremonyID, sessID, resp1)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, reasons[1] = sessions.FinishPasskeyRegistration(racer.CeremonyID, sessID, resp2)
		}()
		close(start)
		wg.Wait()

		allowed, refused := 0, 0
		for _, r := range reasons {
			if r == ReasonNone {
				allowed++
			} else if r == ReasonPasskeyRefused {
				refused++
			}
		}
		if allowed != 1 || refused != 1 {
			t.Fatalf("concurrent finishes = %v, want 1 allowed and 1 refused", reasons)
		}
		if sessions.HasPasskeyEnrollmentPermit(sessID) {
			t.Fatal("permit survived successful registration")
		}
		rows, err := sessions.ListPasskeys(owner.ID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("ListPasskeys after concurrent race = %d, %v; want 1", len(rows), err)
		}
		if _, reason := sessions.BeginPairedPasskeyRegistration(owner.ID, sessID, "iPhone", testRPID); reason != ReasonPasskeyRefused {
			t.Fatalf("second BeginPairedPasskeyRegistration after spend = %s, want %s", reason, ReasonPasskeyRefused)
		}
	})

	t.Run("revoking session or device before finish prevents passkey insert and clears permit", func(t *testing.T) {
		sessions, st, _, owner := newPasskeyFixture(t)

		// 1. Session revocation between begin and finish.
		sessRev := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", true, "thumb-rev-sess")
		ch1, reason := sessions.BeginPairedPasskeyRegistration(owner.ID, sessRev, "Safari", testRPID)
		if reason.Refused() {
			t.Fatalf("BeginPairedPasskeyRegistration(sessRev): %s", reason)
		}
		resp1 := newSoftAuthenticator(t).register(t, ch1, testOrigin)
		if _, err := sessions.RevokeSession(sessRev); err != nil {
			t.Fatalf("RevokeSession: %v", err)
		}
		if _, reason := sessions.FinishPasskeyRegistration(ch1.CeremonyID, sessRev, resp1); !reason.Refused() {
			t.Fatalf("FinishPasskeyRegistration succeeded after RevokeSession: %s", reason)
		}

		// 2. Device revocation between begin and finish must drop the permit and refuse insert.
		devRevSess := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", true, "thumb-rev-dev")
		sessRow, err := st.GetSession(devRevSess)
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		ch2, reason := sessions.BeginPairedPasskeyRegistration(owner.ID, devRevSess, "Chrome", testRPID)
		if reason.Refused() {
			t.Fatalf("BeginPairedPasskeyRegistration(devRev): %s", reason)
		}
		resp2 := newSoftAuthenticator(t).register(t, ch2, testOrigin)
		if _, err := sessions.RevokeDevice(sessRow.DeviceID); err != nil {
			t.Fatalf("RevokeDevice: %v", err)
		}
		if sessions.HasPasskeyEnrollmentPermit(devRevSess) {
			t.Fatal("RevokeDevice left enrollment permit in memory")
		}
		if _, reason := sessions.FinishPasskeyRegistration(ch2.CeremonyID, devRevSess, resp2); !reason.Refused() {
			t.Fatalf("FinishPasskeyRegistration succeeded after RevokeDevice: %s", reason)
		}

		// 3. Ordinary session-bound registration cannot be finished by another session or after revocation.
		sessA := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", true, "thumb-ord-a")
		sessB := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", true, "thumb-ord-b")
		ordCh, reason := sessions.BeginPasskeyRegistration(owner.ID, sessA, "Laptop", testRPID)
		if reason.Refused() {
			t.Fatalf("BeginPasskeyRegistration(sessA): %s", reason)
		}
		ordResp := newSoftAuthenticator(t).register(t, ordCh, testOrigin)
		if _, reason := sessions.FinishPasskeyRegistration(ordCh.CeremonyID, sessB, ordResp); reason != ReasonPasskeyRefused {
			t.Fatalf("cross-session ordinary FinishPasskeyRegistration = %s, want %s", reason, ReasonPasskeyRefused)
		}

		if rows, err := sessions.ListPasskeys(owner.ID); err != nil || len(rows) != 0 {
			t.Fatalf("passkeys stored after refused enrollments = %d, %v; want 0", len(rows), err)
		}
	})

	t.Run("remote confirm, view-only, desktop, expiry, and revocation deny permit", func(t *testing.T) {
		sessions, _, c, owner := newPasskeyFixture(t)
		remoteConfirmed := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", false, "thumb-remote-confirm")
		if sessions.HasPasskeyEnrollmentPermit(remoteConfirmed) {
			t.Fatal("remote confirmation granted an enrollment permit")
		}
		viewOnly := pairAndConfirm(t, sessions, owner, DeviceBrowser, ObserveScopes, "", true, "thumb-view")
		if sessions.HasPasskeyEnrollmentPermit(viewOnly) {
			t.Fatal("view-only pairing granted an enrollment permit")
		}
		desktop := pairAndConfirm(t, sessions, owner, DeviceDesktop, Scopes, "", true, "thumb-desktop")
		if sessions.HasPasskeyEnrollmentPermit(desktop) {
			t.Fatal("desktop pairing granted an enrollment permit")
		}
		expiring := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", true, "thumb-expiring")
		revoked := pairAndConfirm(t, sessions, owner, DeviceBrowser, Scopes, "", true, "thumb-revoking")
		if _, err := sessions.RevokeSession(revoked); err != nil {
			t.Fatalf("RevokeSession: %v", err)
		}
		if sessions.HasPasskeyEnrollmentPermit(revoked) {
			t.Fatal("revoked session kept enrollment permit")
		}
		c.advance(PasskeyEnrollmentPermitTTL + time.Second)
		if sessions.HasPasskeyEnrollmentPermit(expiring) {
			t.Fatal("expired enrollment permit remained valid")
		}
	})
}

// A wrong-session or wrong-purpose finish must NOT burn the owner's live
// ceremony: takeCeremony checks expiry, purpose, and session ownership before
// deleting so another session cannot DoS or probe away an active challenge.
func TestWrongSessionAndWrongPurposeDoNotBurnCeremonies(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	sessionA := signedInSession(t, sessions, auth)
	sessionB := signedInSession(t, sessions, auth)

	// 1. Step-up ceremony bound to sessionA survives wrong-session, empty-session,
	//    and wrong-purpose finish attempts, then succeeds for sessionA.
	stepUp, reason := sessions.BeginPasskeyStepUp(sessionA.ID, testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyStepUp: %s", reason)
	}
	assertion := auth.assert(t, stepUp, testOrigin)
	if _, reason := sessions.FinishPasskeyStepUp(stepUp.CeremonyID, sessionB.ID, assertion, ""); reason != ReasonPasskeyRefused {
		t.Fatalf("wrong-session FinishPasskeyStepUp = %s, want %s", reason, ReasonPasskeyRefused)
	}
	if _, reason := sessions.FinishPasskeyStepUp(stepUp.CeremonyID, "", assertion, ""); reason != ReasonPasskeyRefused {
		t.Fatalf("empty-session FinishPasskeyStepUp = %s, want %s", reason, ReasonPasskeyRefused)
	}
	if _, reason := sessions.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: stepUp.CeremonyID,
		Response:   assertion,
		Proof:      bearerProof("thumb-wrong-purpose"),
	}); reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("wrong-purpose FinishPasskeySignIn = %s, want %s", reason, ReasonPasskeyChallengeUnknown)
	}
	grant, reason := sessions.FinishPasskeyStepUp(stepUp.CeremonyID, sessionA.ID, assertion, "")
	if reason.Refused() {
		t.Fatalf("owner FinishPasskeyStepUp failed after rejected wrong-session/purpose attempts: %s", reason)
	}
	if !sessions.SpendStepUpToken(sessionA.ID, grant.Token) {
		t.Fatal("owner step-up grant did not spend for sessionA")
	}

	// 2. Session-bound registration ceremony survives wrong-session and
	//    wrong-purpose finish attempts, then succeeds for sessionA.
	regAuth := newSoftAuthenticator(t)
	regCh, reason := sessions.BeginPasskeyRegistration(owner.ID, sessionA.ID, "Second Key", testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration: %s", reason)
	}
	regResp := regAuth.register(t, regCh, testOrigin)
	if _, reason := sessions.FinishPasskeyRegistration(regCh.CeremonyID, sessionB.ID, regResp); reason != ReasonPasskeyRefused {
		t.Fatalf("wrong-session FinishPasskeyRegistration = %s, want %s", reason, ReasonPasskeyRefused)
	}
	if _, reason := sessions.FinishPasskeyStepUp(regCh.CeremonyID, sessionA.ID, regResp, ""); reason != ReasonPasskeyChallengeUnknown {
		t.Fatalf("wrong-purpose FinishPasskeyStepUp = %s, want %s", reason, ReasonPasskeyChallengeUnknown)
	}
	if _, reason := sessions.FinishPasskeyRegistration(regCh.CeremonyID, sessionA.ID, regResp); reason.Refused() {
		t.Fatalf("owner FinishPasskeyRegistration failed after rejected attempts: %s", reason)
	}
}

func TestPasskeyRelyingPartyForRejectsMalformedAndPlainHTTPOrigins(t *testing.T) {
	sessions, _, _, owner := newPasskeyFixture(t)
	const domain = "ao.example.test"
	sessions.SetRelyingParties(func() []RelyingParty {
		return []RelyingParty{{
			ID:          domain,
			DisplayName: "Agent Overflow",
			Origins:     []string{"https://" + domain},
		}}
	})
	for _, bad := range []string{
		"http://" + domain,
		"http://" + domain + ":8080",
		"https://" + domain + ":9443",
		"https://" + domain + "/path",
		"https://" + domain + "?q=1",
		"https://" + domain + "?",
		"https://" + domain + "#frag",
		"https://" + domain + "#",
		"https://user@" + domain,
		"ftp://" + domain,
		// Trailing dot must NOT match https://ao.example.test because
		// go-webauthn preserves the dot when checking clientDataJSON.origin.
		"https://" + domain + ".",
		"HTTPS://" + domain + ".",
	} {
		if rp := sessions.PasskeyRelyingPartyFor(bad); rp.Configured() {
			t.Fatalf("PasskeyRelyingPartyFor(%q) matched %+v, want empty", bad, rp)
		}
	}
	for _, good := range []string{
		"https://" + domain,
		"https://" + domain + ":443",
		"HTTPS://" + domain,
		domain,
	} {
		if rp := sessions.PasskeyRelyingPartyFor(good); rp.ID != domain {
			t.Fatalf("PasskeyRelyingPartyFor(%q) = %+v, want %q", good, rp, domain)
		}
	}

	// Prove a full registration + sign-in ceremony succeeds with the normalized
	// default-port origin ("https://ao.example.test:443") and that a trailing-dot
	// clientDataJSON origin is rejected at verification.
	auth := newSoftAuthenticator(t)
	ch, reason := sessions.BeginPasskeyRegistration(owner.ID, "", "Phone", "https://"+domain+":443")
	if reason.Refused() {
		t.Fatalf("BeginPasskeyRegistration(:443): %s", reason)
	}
	if _, reason := sessions.FinishPasskeyRegistration(ch.CeremonyID, "", auth.register(t, ch, "https://"+domain+":443")); reason.Refused() {
		t.Fatalf("FinishPasskeyRegistration(:443): %s", reason)
	}
	badCh, reason := sessions.BeginPasskeySignIn("https://" + domain)
	if reason.Refused() {
		t.Fatalf("BeginPasskeySignIn: %s", reason)
	}
	if _, reason := sessions.FinishPasskeySignIn(PasskeySignInRequest{
		CeremonyID: badCh.CeremonyID,
		Response:   auth.assert(t, badCh, "https://"+domain+"."),
		Proof:      bearerProof("thumb-dotted"),
	}); reason != ReasonPasskeyRefused {
		t.Fatalf("FinishPasskeySignIn with dotted origin = %s, want %s", reason, ReasonPasskeyRefused)
	}
}

// A permit-backed FinishPasskeyRegistration blocked on its SQLite write inside
// commitPasskeyRegistration must hold permitMu rather than passkeyMu, so
// PasskeyRelyingParties, BeginPasskeyStepUp (with a warm Live cache), and
// SpendStepUpToken all make progress without waiting on the registration write.
// Moving commitPasskeyRegistration back to passkeyMu deadlocks this test.
func TestPermitLockDoesNotStallPasskeyCeremoniesOrStepUp(t *testing.T) {
	sessions, _, raw, owner, _ := stragglerFixture(t)
	sessions.SetRelyingParties(testRelyingParties)

	auth := newSoftAuthenticator(t)
	enroll(t, sessions, owner.ID, auth)
	sessionA := signedInSession(t, sessions, auth)
	// Warm sessionA in the in-memory Live cache and pre-issue a step-up token
	// before blocking SQLite writers.
	if _, reason := sessions.Live(sessionA.ID); reason.Refused() {
		t.Fatalf("Live(sessionA): %s", reason)
	}
	preStepUpCh, reason := sessions.BeginPasskeyStepUp(sessionA.ID, testRPID)
	if reason.Refused() {
		t.Fatalf("BeginPasskeyStepUp(pre): %s", reason)
	}
	preGrant, reason := sessions.FinishPasskeyStepUp(preStepUpCh.CeremonyID, sessionA.ID, auth.assert(t, preStepUpCh, testOrigin), "")
	if reason.Refused() {
		t.Fatalf("FinishPasskeyStepUp(pre): %s", reason)
	}

	// Pair and host-confirm sessB so it receives a passkey enrollment permit,
	// and begin its permit-backed registration ceremony.
	link, err := sessions.MintPairingLink(PairingRequest{
		UserID: owner.ID, DeviceClass: DeviceBrowser, BindingClass: BindingDeviceBound,
		Scopes: Scopes,
	})
	if err != nil {
		t.Fatalf("MintPairingLink: %v", err)
	}
	redemption, reason := sessions.RedeemPairing(RedemptionRequest{
		Token: link.Token, Proof: bearerProof("thumb-permit-gate"), Label: "Browser",
	})
	if reason.Refused() {
		t.Fatalf("RedeemPairing: %s", reason)
	}
	confirmed, err := sessions.ConfirmPairingAsOwner(redemption.PairingID, true)
	if err != nil {
		t.Fatalf("ConfirmPairingAsOwner: %v", err)
	}
	sessB := confirmed.SessionID
	row := store.Passkey{
		ID:           "pk-permit-gate",
		UserID:       owner.ID,
		Label:        "Permit Key",
		CredentialID: []byte("cred-permit-gate"),
		PublicKey:    []byte("pubkey-permit-gate"),
		RPID:         testRPID,
		CreatedAt:    sessions.now().UnixMilli(),
	}

	// Hold SQLite's write lock on raw so commitPasskeyRegistration blocks inside
	// s.store.CreatePasskey while holding permitMu (calling commitPasskeyRegistration
	// directly avoids any preliminary HasPasskeyEnrollmentPermit TryLock ambiguity).
	tx, err := raw.Begin()
	if err != nil {
		t.Fatalf("raw.Begin: %v", err)
	}
	if _, err := tx.Exec(`UPDATE users SET display_name = display_name WHERE id = ?`, owner.ID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("acquire SQLite write lock: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	regDone := make(chan Reason, 1)
	go func() {
		regDone <- sessions.commitPasskeyRegistration(row, passkeyCeremony{
			userID:               owner.ID,
			forSessionID:         sessB,
			usesEnrollmentPermit: true,
		}, sessB, sessions.now().UnixMilli())
	}()

	// Wait until commitPasskeyRegistration has acquired permitMu (and is now
	// blocked inside s.store.CreatePasskey waiting on SQLite's write lock).
	deadline := time.Now().Add(3 * time.Second)
	for sessions.permitMu.TryLock() {
		sessions.permitMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("commitPasskeyRegistration never acquired permitMu")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// While commitPasskeyRegistration is blocked on SQLite, resolver reads,
	// ceremony creation (with warm Live cache), and spending a pre-issued
	// step-up token must all complete without blocking.
	opsDone := make(chan error, 1)
	go func() {
		if rps := sessions.PasskeyRelyingParties(); len(rps) == 0 {
			opsDone <- errTest("PasskeyRelyingParties returned empty")
			return
		}
		if _, reason := sessions.BeginPasskeyStepUp(sessionA.ID, testRPID); reason.Refused() {
			opsDone <- errTest("BeginPasskeyStepUp: " + reason.Code())
			return
		}
		if !sessions.SpendStepUpToken(sessionA.ID, preGrant.Token) {
			opsDone <- errTest("SpendStepUpToken returned false")
			return
		}
		opsDone <- nil
	}()

	select {
	case err := <-opsDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("passkey ceremonies or step-up blocked while commitPasskeyRegistration was blocked on SQLite")
	}

	// Release SQLite's write lock and confirm the blocked commit completes
	// cleanly and consumes the enrollment permit.
	if err := tx.Rollback(); err != nil {
		t.Fatalf("raw rollback: %v", err)
	}
	select {
	case reason := <-regDone:
		if reason.Refused() {
			t.Fatalf("commitPasskeyRegistration after releasing write lock: %s", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("commitPasskeyRegistration did not complete after releasing SQLite write lock")
	}
	if sessions.HasPasskeyEnrollmentPermit(sessB) {
		t.Fatal("permit survived commitPasskeyRegistration")
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
