package provideraccountapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/testutil/mockexec"
)

// completedAgyLogin is what canonical `agy acp --login` leaves behind: the
// new credential persisted by agy in the canonical native store.
func completedAgyLogin(t *testing.T, rig agyReadingRig, credential []byte) *loginAttempt {
	t.Helper()
	agyName := string(provider.Agy)
	if err := rig.credentials.WriteNativeCredentialForTest(agyName, credential); err != nil {
		t.Fatal(err)
	}
	return &loginAttempt{provider: agyName, binary: rig.manager.providerBinaryPath(agyName), canonical: true}
}

func agyAccountIDs(rig agyReadingRig) []string {
	var ids []string
	for _, account := range rig.manager.store.List(string(provider.Agy), time.Now()) {
		ids = append(ids, account.ID)
	}
	return ids
}

// Signing in to Antigravity runs against the canonical home, reads identity
// locally from id_token_email with zero outbound HTTP requests, and creates
// zero saved credential slots.
func TestAnAgySignInAdoptsCanonicalLoginWithoutSlotsOrHTTP(t *testing.T) {
	dir := t.TempDir()
	rig := newAgyReadingRigAt(t, dir)
	rig.quota.allRequests()

	renewed := agyCredential("devr-1", "dev@example.com")
	result, err := rig.manager.adoptLogin(context.Background(), completedAgyLogin(t, rig, renewed))
	if err != nil {
		t.Fatalf("sign-in with local id_token_email: %v", err)
	}
	if reqs := rig.quota.allRequests(); len(reqs) != 0 {
		t.Fatalf("unexpected HTTP requests during Agy sign-in: %+v", reqs)
	}
	if result.ID != rig.devID || result.Email != "dev@example.com" || result.AutoSwitch {
		t.Fatalf("sign-in landed on %+v, want dev active with AutoSwitch=false", result)
	}
	if got := agyAccountIDs(rig); len(got) != 1 || got[0] != rig.devID {
		t.Fatalf("accounts after sign-in = %v, want only dev", got)
	}
	rig.noSlotFile(t, rig.devID)
}

// StartProviderLogin refuses to start an Antigravity login when a valid native
// login is already active, and allows it when no valid login is detected.
func TestSingleAccountAgyStartLoginOnlyWhenUnauthenticated(t *testing.T) {
	rig := newAgyReadingRig(t)
	agyName := string(provider.Agy)

	if _, err := rig.manager.StartProviderLogin(agyName, LoginMethodRemote); err == nil {
		t.Fatal("StartProviderLogin succeeded while a valid Antigravity login was active")
	} else if code, _, _ := errorsx.PublicDetails(err); code != "provider_already_signed_in" {
		t.Fatalf("StartProviderLogin err = %v (code %q), want provider_already_signed_in", err, code)
	}

	// Once usage probing reports auth required, StartProviderLogin is allowed.
	rig.manager.setSingleAccountAuthRequired(agyName, true)
	accounts, err := rig.manager.ListProviderAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || !accounts[0].NeedsLogin {
		t.Fatalf("ListProviderAccounts after auth required = %+v, want NeedsLogin=true", accounts)
	}

	fresh := agyCredential("fresh-1", "dev@example.com")
	binary, _ := agyCanonicalLoginThenHoldingProbe(t, rig.credentials, fresh)
	rig.manager.deps.ProviderBinary = func(string) string { return binary }
	started, err := rig.manager.StartProviderLogin(agyName, LoginMethodRemote)
	if err != nil {
		t.Fatalf("StartProviderLogin when auth required = %v, want login started", err)
	}
	if started.Phase != LoginPhaseAwaitingCode {
		t.Fatalf("started phase = %q, want awaiting_code", started.Phase)
	}
	rig.manager.CancelProviderLogin(agyName)
}

// Attaching a store with legacy multi-account Antigravity rows and saved slots
// collapses to the single active row with AutoSwitch disabled and removes the
// legacy slot files without touching the native credential.
func TestSingleAccountAgyBootCollapsesLegacyAccountsAndCleansSlots(t *testing.T) {
	dir := t.TempDir()
	store, err := provideraccounts.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	agyName := string(provider.Agy)
	if _, err := store.UpsertAndActivate(provideraccounts.Account{
		ID: "acct-a", Provider: agyName, Email: "a@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(provideraccounts.Account{
		ID: "acct-b", Provider: agyName, Email: "b@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	creds, err := provideraccounts.NewCredentialsWithFileKeychain(t.TempDir(), CredentialPolicy())
	if err != nil {
		t.Fatal(err)
	}
	native := agyCredential("a-1", "a@example.com")
	if err := creds.WriteNativeCredentialForTest(agyName, native); err != nil {
		t.Fatal(err)
	}
	paths, err := creds.Paths(agyName)
	if err != nil {
		t.Fatal(err)
	}
	legacySlot := filepath.Join(paths.SharedHome, "agent-overflow-accounts", "acct-b")
	if err := os.MkdirAll(legacySlot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacySlot, paths.CredentialFile), agyCredential("b-1", "b@example.com"), 0o600); err != nil {
		t.Fatal(err)
	}

	manager := NewManager(Deps{Context: t.Context})
	if err := manager.Attach(store, creds, ""); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	listed, err := manager.ListProviderAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != "acct-a" || !listed[0].Active || listed[0].AutoSwitch {
		t.Fatalf("listed agy accounts after boot collapse = %+v, want only active acct-a with AutoSwitch=false", listed)
	}
	if _, err := os.Stat(filepath.Join(paths.SharedHome, "agent-overflow-accounts")); !os.IsNotExist(err) {
		t.Fatalf("legacy agy slots directory survived Attach: %v", err)
	}
	gotNative, err := creds.ReadCredential(agyName, "", true)
	if err != nil || string(gotNative) != string(native) {
		t.Fatalf("native agy credential = %q, %v; want untouched", gotNative, err)
	}
}

// A sign-in whose verification probe failed and whose teardown then failed too,
// ended as the coordinator ends every run: the person reads the verification
// error and the teardown's failure, and the audit names the teardown, since
// the temporary home it left holds the new credential.
func TestAFailedSignInWhoseTeardownFailedSaysBoth(t *testing.T) {
	manager, _, credentials := newTestManager(t)
	codexName := string(provider.Codex)
	audit := filepath.Join(t.TempDir(), "audit.log")
	manager.auditPath = audit
	failingProbe := mockexec.Write(t, filepath.Join(t.TempDir(), "failing-codex"), "#!/bin/bash\nexit 1\n")
	manager.deps.ProviderBinary = func(string) string { return failingProbe }
	// A sign-in's temporary home is made in the temp directory, which every
	// test process of a run shares: this one is the test's own to make
	// read-only.
	own := t.TempDir()
	t.Setenv("TMPDIR", own)
	home, err := credentials.NewEphemeralHomeWithCredential(codexName, []byte(`{"tokens":{"access_token":"a","refresh_token":"r"}}`), provideraccounts.EphemeralOwner{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = home.Cleanup() })
	attempt := &loginAttempt{provider: codexName, binary: failingProbe, home: home}
	run := &loginRun{provider: codexName, attempt: attempt, done: make(chan struct{}), cancel: func() {}}
	manager.registerLoginRun(run)

	_, err = manager.adoptLogin(context.Background(), attempt)
	if err == nil {
		t.Fatal("adoptLogin succeeded despite failing verification probe")
	}
	parent := filepath.Dir(attempt.home.Path)
	if parent != own {
		t.Fatalf("the temporary home's parent is %s, not this test's %s: read-only, it would fail every other test's temporary directory", parent, own)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	down := run.teardown()
	if down.homeErr == nil {
		t.Fatal("the teardown removed the temporary home from a read-only directory")
	}
	manager.finishLoginRun(run, err, down)

	state := manager.ProviderLoginState(codexName)
	if state.Phase != LoginPhaseFailed || !strings.HasPrefix(state.Error, loginProse(err)) || !strings.Contains(state.Error, "remove temporary codex home") {
		t.Fatalf("sign-in state = %s %q, want the verification error and the teardown's failure", state.Phase, state.Error)
	}
	logged, readErr := os.ReadFile(audit)
	if readErr != nil || !strings.Contains(string(logged), "temporary home could not be removed") || strings.Contains(string(logged), "did not close") {
		t.Fatalf("audit = %q, %v; want the home's removal failure and nothing else", logged, readErr)
	}
}

// A sign-in error longer than its bound still leaves the teardown failure
// visible after it, and a process that did not close is audited as that, not
// as a temporary home left behind.
func TestALongSignInErrorKeepsItsTeardownFailureVisible(t *testing.T) {
	manager, _, _ := newTestManager(t)
	audit := filepath.Join(t.TempDir(), "audit.log")
	manager.auditPath = audit
	run := &loginRun{provider: string(provider.Agy), done: make(chan struct{}), cancel: func() {}}
	manager.registerLoginRun(run)
	long := errors.New(strings.Repeat("the provider said something long. ", 20))
	if n := len([]rune(long.Error())); n <= loginProseRunes {
		t.Fatalf("the sign-in error is %d runes, want more than %d", n, loginProseRunes)
	}

	manager.finishLoginRun(run, long, loginTeardown{closeErr: errors.New("close the agy sign-in process: broken pipe")})

	state := manager.ProviderLoginState(string(provider.Agy))
	if state.Phase != LoginPhaseFailed || !strings.HasPrefix(state.Error, "the provider said something long.") || !strings.HasSuffix(state.Error, "close the agy sign-in process: broken pipe") {
		t.Fatalf("sign-in state = %s %q, want the bounded sign-in error and then the teardown failure", state.Phase, state.Error)
	}
	logged, err := os.ReadFile(audit)
	if err != nil || !strings.Contains(string(logged), "process did not close cleanly") || strings.Contains(string(logged), "temporary home") {
		t.Fatalf("audit = %q, %v; want the process close failure and no home", logged, err)
	}
}

// Every failed sign-in shows its own sentence and then its teardown's
// failure; the generic one reads as it always has.
func TestEveryFailedSignInShowsItsTeardownFailure(t *testing.T) {
	cleanup := errors.New("clean temporary agy login home: busy")
	for name, err := range map[string]error{
		"timeout": context.DeadlineExceeded,
		"cancel":  context.Canceled,
		"generic": errors.New("agy login exited"),
	} {
		got := loginFailureProse(err, cleanup)
		if !strings.HasPrefix(got, loginProse(err)) || !strings.HasSuffix(got, cleanup.Error()) {
			t.Errorf("%s: failure reads %q, want %q followed by the teardown's failure", name, got, loginProse(err))
		}
		if loginFailureProse(err, nil) != loginProse(err) {
			t.Errorf("%s: failure without a teardown failure reads %q", name, loginFailureProse(err, nil))
		}
	}
	generic := errors.New("agy login exited")
	if got, was := loginFailureProse(generic, cleanup), loginProse(errors.Join(generic, cleanup)); got != was {
		t.Errorf("generic failure reads %q, was %q", got, was)
	}
}
