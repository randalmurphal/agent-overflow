package provideraccountapp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/claude/claudefake"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// dedicatedSignInManager is signInManager whose Codex probe answers as
// codexEmail in whatever home it runs, and whose Claude probe also reports
// the first-party login a dedicated sign-in's check requires.
func dedicatedSignInManager(t *testing.T, codexEmail string) (*Manager, *provideraccounts.Store, *provideraccounts.Credentials) {
	t.Helper()
	manager, store, credentials, _ := signInManager(t)
	claudeProbe := writeClaudeProbeAnswering(t, `{"email":"`+staleProbeEmail+`","subscriptionType":"Claude Max","apiProvider":"firstParty"}`)
	dir := t.TempDir()
	frame := filepath.Join(dir, "account.json")
	writeAccountReadFrame(t, frame, chatgptAccountFrame(codexEmail, "team", ""))
	rateLimits := `{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"limitId":"codex","planType":"team",` +
		`"primary":{"usedPercent":10,"windowDurationMins":300,"resetsAt":4102444800}}}}`
	codexProbe := mockexec.Write(t, filepath.Join(dir, "mock-codex"), "#!/bin/bash\n"+
		"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n"+
		"cat "+stringsx.ShellQuote(frame)+"\nprintf '%s\\n' '"+rateLimits+"'\n")
	manager.deps.ProviderBinary = func(name string) string {
		if name == string(provider.Codex) {
			return codexProbe
		}
		return claudeProbe
	}
	manager.deps.HTTPClient = func() *http.Client { return &http.Client{Transport: claudefake.Transport{}} }
	return manager, store, credentials
}

// dedicatedAttempt is what a dedicated sign-in leaves behind: a temporary
// home holding credential, to be installed into target.
func dedicatedAttempt(t *testing.T, manager *Manager, credentials *provideraccounts.Credentials, providerName string, credential []byte, target *dedicatedLogin) *loginAttempt {
	t.Helper()
	home, err := credentials.NewEphemeralHomeWithCredential(providerName, credential, provideraccounts.EphemeralOwner{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = home.Cleanup() })
	return &loginAttempt{provider: providerName, binary: manager.providerBinaryPath(providerName), home: home, dedicated: target}
}

func dedicatedLoginBytes(t *testing.T, credentials *provideraccounts.Credentials, providerName, accountID string) []byte {
	t.Helper()
	login, err := credentials.ReadDedicatedCredential(t.Context(), providerName, accountID)
	if err != nil {
		t.Fatal(err)
	}
	return login.Bytes()
}

// A finished dedicated sign-in becomes a new dedicated account whose home
// holds the login, named by the identity the login itself carries; the
// pool, the canonical login and the selection are untouched, and the
// temporary home is gone.
func TestADedicatedSignInAddsAnAccountOutsideThePool(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	for _, tc := range []struct {
		providerName string
		login        []byte
		orgID        string
	}{
		{"claude", claudeLoginAs("dedicated@example.com", "a", time.Now().Add(30*24*time.Hour)), testClaudeOrgID},
		{"codex", codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d1", time.Now()), "ws-d"},
	} {
		attempt := dedicatedAttempt(t, manager, credentials, tc.providerName, tc.login, &dedicatedLogin{label: "Work"})
		if err := manager.landLogin(t.Context(), attempt); err != nil {
			t.Fatalf("%s: %v", tc.providerName, err)
		}
		accounts := store.LiveDedicated(tc.providerName)
		if len(accounts) != 1 {
			t.Fatalf("%s dedicated accounts = %+v, want the one signed in", tc.providerName, accounts)
		}
		account := accounts[0]
		if account.Email != "dedicated@example.com" || account.OrgID != tc.orgID || account.Label != "Work" {
			t.Fatalf("%s account = %+v, want the login's identity and its label", tc.providerName, account)
		}
		if got := dedicatedLoginBytes(t, credentials, tc.providerName, account.ID); !bytes.Equal(got, tc.login) {
			t.Fatalf("%s home holds another login", tc.providerName)
		}
		if got := store.List(tc.providerName, time.Now()); len(got) != 0 {
			t.Fatalf("%s pool = %+v, want it untouched", tc.providerName, got)
		}
		if _, err := credentials.ReadCredential(tc.providerName, "", true); !provideraccounts.IsCredentialMissing(err) {
			t.Fatalf("%s canonical login = %v, want none", tc.providerName, err)
		}
		if homeExists(t, attempt.home.Path) {
			t.Fatalf("%s sign-in home survived", tc.providerName)
		}
	}
}

// A dedicated Claude sign-in whose CLI reports a login other than its own
// subscription login adds nothing.
func TestADedicatedClaudeSignInOnAnotherLoginAddsNothing(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	probe := writeClaudeProbeAnswering(t, `{"email":"dedicated@example.com","apiProvider":"firstParty","tokenSource":"ANTHROPIC_AUTH_TOKEN"}`)
	manager.deps.ProviderBinary = func(string) string { return probe }
	login := claudeLoginAs("dedicated@example.com", "a", time.Now().Add(30*24*time.Hour))
	attempt := dedicatedAttempt(t, manager, credentials, "claude", login, &dedicatedLogin{label: "Work"})
	if err := manager.landLogin(t.Context(), attempt); !errors.Is(err, claude.ErrDedicatedLogin) {
		t.Fatalf("landLogin = %v, want the login refused", err)
	}
	if got := store.LiveDedicated("claude"); len(got) != 0 {
		t.Fatalf("dedicated accounts = %+v, want none", got)
	}
	homes, _ := credentials.DedicatedHomeDir("claude", "x")
	if entries, err := os.ReadDir(filepath.Dir(homes)); err == nil && len(entries) != 0 {
		t.Fatalf("dedicated homes = %v, want none", entries)
	}
}

// adoptLogin refuses a dedicated account's sign-in: nothing reaches the pool.
func TestADedicatedSignInIsNeverAdopted(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	login := claudeLoginAs("dedicated@example.com", "a", time.Now().Add(30*24*time.Hour))
	attempt := dedicatedAttempt(t, manager, credentials, "claude", login, &dedicatedLogin{label: "Work"})
	if _, err := manager.adoptLogin(t.Context(), attempt); !errors.Is(err, errDedicatedAttemptAdopted) {
		t.Fatalf("adoptLogin of a dedicated sign-in = %v, want errDedicatedAttemptAdopted", err)
	}
	if got := store.List("claude", time.Now()); len(got) != 0 {
		t.Fatalf("pool = %+v, want it untouched", got)
	}
}

// A login that names no workspace, or an identity a dedicated account has,
// adds nothing: no reservation, no home.
func TestADedicatedSignInWithoutAKnownNewIdentityAddsNothing(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	blank := codexWorkspaceLogin(t, "dedicated@example.com", "", "rt-b1", time.Now())
	err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", blank, &dedicatedLogin{}))
	if err == nil || !strings.Contains(err.Error(), "no email or no workspace") {
		t.Fatalf("a login with no workspace = %v, want the refusal", err)
	}
	login := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d1", time.Now())
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", login, &dedicatedLogin{})); err != nil {
		t.Fatal(err)
	}
	again := codexWorkspaceLogin(t, "DEDICATED@example.com", "ws-d", "rt-d2", time.Now())
	err = manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", again, &dedicatedLogin{}))
	if err == nil || !strings.Contains(err.Error(), "already a dedicated") {
		t.Fatalf("a second account of one identity = %v, want the refusal", err)
	}
	if got := store.LiveDedicated("codex"); len(got) != 1 {
		t.Fatalf("dedicated accounts = %+v, want the one", got)
	}
	homes, _ := credentials.DedicatedHomeDir("codex", "x")
	if entries, err := os.ReadDir(filepath.Dir(homes)); err != nil || len(entries) != 1 {
		t.Fatalf("dedicated homes = %v, %v; want the one", entries, err)
	}
}

// A sign-in that ended before the commit point saves nothing: neither a new
// account nor another login for one signing in again.
func TestADedicatedSignInThatEndedSavesNothing(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	login := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d1", time.Now())
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", login, &dedicatedLogin{})); err != nil {
		t.Fatal(err)
	}
	account := store.LiveDedicated("codex")[0]
	identity := provideraccounts.Identity{Email: "other@example.com", OrgID: "ws-o"}
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("the person cancelled")
	cancel(cause)
	verifyFailed := func(err error) (provideraccounts.DedicatedAccount, error) {
		return provideraccounts.DedicatedAccount{}, errors.Join(context.Cause(ctx), err)
	}
	if _, err := manager.addDedicatedLogin(ctx, "codex", "", identity, login, verifyFailed); !errors.Is(err, cause) {
		t.Fatalf("an ended sign-in of a new account = %v, want its cause", err)
	}
	if got := store.LiveDedicated("codex"); len(got) != 1 {
		t.Fatalf("dedicated accounts = %+v, want only the first", got)
	}
	fresh := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d2", time.Now())
	same := provideraccounts.Identity{Email: "dedicated@example.com", OrgID: "ws-d"}
	if _, err := manager.replaceDedicatedLogin(ctx, "codex", account.ID, same, fresh, verifyFailed); !errors.Is(err, cause) {
		t.Fatalf("an ended sign-in of an account signing in again = %v, want its cause", err)
	}
	if got := dedicatedLoginBytes(t, credentials, "codex", account.ID); !bytes.Equal(got, login) {
		t.Fatal("an ended sign-in replaced the account's login")
	}
}

// A new account whose home cannot be made leaves no home and no
// reservation; one interrupted after writing its login is removed, login
// and all, by the boot settle.
func TestAFailedFirstInstallLeavesNothing(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	homes, _ := credentials.DedicatedHomeDir("codex", "x")
	if err := os.MkdirAll(filepath.Dir(homes), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(homes), 0o500); err != nil {
		t.Fatal(err)
	}
	login := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d1", time.Now())
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", login, &dedicatedLogin{})); err == nil {
		t.Fatal("an install whose home could not be made succeeded")
	}
	if got := store.LiveDedicated("codex"); len(got) != 0 {
		t.Fatalf("dedicated accounts = %+v, want none", got)
	}
	if settled, err := store.SettleDedicatedReservations("codex", func(id string) (string, error) {
		return credentials.DedicatedHomeDir("codex", id)
	}, func(string) error { return nil }); err != nil || len(settled) != 0 {
		t.Fatalf("reservations left = %+v, %v; want none", settled, err)
	}
	if entries, err := os.ReadDir(filepath.Dir(homes)); err != nil || len(entries) != 0 {
		t.Fatalf("dedicated homes = %v, %v; want none", entries, err)
	}
	if err := os.Chmod(filepath.Dir(homes), 0o700); err != nil {
		t.Fatal(err)
	}

	// The crash: reserved, created and written, never saved.
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir("codex", id) }
	id, err := store.ReserveDedicatedHome("codex", homeOf)
	if err != nil {
		t.Fatal(err)
	}
	if err := credentials.CreateDedicatedHome("codex", id); err != nil {
		t.Fatal(err)
	}
	if err := credentials.WriteDedicatedCredential("codex", id, login); err != nil {
		t.Fatal(err)
	}
	dir, _ := homeOf(id)
	if err := manager.SettleDedicatedHomes(t.Context(), func(string, string) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	if homeExists(t, dir) {
		t.Fatal("the home of an install that never saved its account survived the boot")
	}
}

// Signing in again replaces the login only with one of the account's own
// user and organization; another user's or organization's login is refused
// and the old login stays.
func TestSigningInAgainTakesOnlyTheAccountsOwnLogin(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	first := claudeLoginAs("dedicated@example.com", "a", time.Now().Add(30*24*time.Hour))
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "claude", first, &dedicatedLogin{})); err != nil {
		t.Fatal(err)
	}
	account := store.LiveDedicated("claude")[0]
	target := &dedicatedLogin{accountID: account.ID}
	for name, login := range map[string][]byte{
		"another user":         claudeLoginAs("other@example.com", "b", time.Now().Add(30*24*time.Hour)),
		"another organization": claudeLogin(claudefake.AccessToken("dedicated@example.com", "org-2", "c"), time.Now().Add(30*24*time.Hour)),
	} {
		err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "claude", login, target))
		if err == nil || !strings.Contains(err.Error(), "the dedicated account signing in again") {
			t.Errorf("%s: %v, want the refusal", name, err)
		}
	}
	if got := dedicatedLoginBytes(t, credentials, "claude", account.ID); !bytes.Equal(got, first) {
		t.Fatal("a refused sign-in replaced the account's login")
	}
	fresh := claudeLoginAs("dedicated@example.com", "d", time.Now().Add(40*24*time.Hour))
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "claude", fresh, target)); err != nil {
		t.Fatal(err)
	}
	if got := dedicatedLoginBytes(t, credentials, "claude", account.ID); !bytes.Equal(got, fresh) {
		t.Fatal("signing in again did not install the new login")
	}
}

// A failed sign-in again says whether the login was written: a write that
// left the old login reports that nothing was written, one that replaced
// the login and failed after it (its directory sync) reports that the login
// was written and could not be confirmed, and one in a home that cannot be
// read reports that whether it was written is not known.
func TestAFailedSignInAgainSaysWhetherTheLoginWasWritten(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	first := claudeLoginAs("dedicated@example.com", "a", time.Now().Add(30*24*time.Hour))
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "claude", first, &dedicatedLogin{})); err != nil {
		t.Fatal(err)
	}
	account := store.LiveDedicated("claude")[0]
	target := &dedicatedLogin{accountID: account.ID}
	home, err := credentials.DedicatedHome("claude", account.ID)
	if err != nil {
		t.Fatal(err)
	}
	file, err := home.CredentialFile(provider.Claude)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(file)

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if probe, err := os.CreateTemp(dir, "probe"); err == nil {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		t.Skip("this user writes in a directory it may not write in")
	}
	refused := claudeLoginAs("dedicated@example.com", "b", time.Now().Add(30*24*time.Hour))
	err = manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "claude", refused, target))
	if !errors.Is(err, ErrDedicatedLoginNotWritten) {
		t.Fatalf("a sign-in again whose write failed = %v, want ErrDedicatedLoginNotWritten", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := dedicatedLoginBytes(t, credentials, "claude", account.ID); !bytes.Equal(got, first) {
		t.Fatal("a sign-in again whose write failed changed the login")
	}

	testutil.UnsyncableDir(t, dir)
	unsynced := claudeLoginAs("dedicated@example.com", "c", time.Now().Add(30*24*time.Hour))
	err = manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "claude", unsynced, target))
	if !errors.Is(err, ErrDedicatedLoginUnconfirmed) {
		t.Fatalf("a sign-in again whose write failed after replacing the login = %v, want ErrDedicatedLoginUnconfirmed", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := dedicatedLoginBytes(t, credentials, "claude", account.ID); !bytes.Equal(got, unsynced) {
		t.Fatal("the login a write replaced before it failed is not in the home")
	}

	// A home that can be neither written nor read.
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	unread := claudeLoginAs("dedicated@example.com", "d", time.Now().Add(30*24*time.Hour))
	err = manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "claude", unread, target))
	if !errors.Is(err, ErrDedicatedLoginUnknown) {
		t.Fatalf("a sign-in again whose write failed in a home that cannot be read = %v, want ErrDedicatedLoginUnknown", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

// Signing in again holds the account: it waits for the uses in flight, and
// a use asked for meanwhile is refused with the reason.
func TestSigningInAgainWaitsForTheUsesOfItsAccount(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	first := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d1", time.Now())
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", first, &dedicatedLogin{})); err != nil {
		t.Fatal(err)
	}
	account := store.LiveDedicated("codex")[0]
	use, err := manager.UseDedicatedHome("codex", account.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer use.Release()
	fresh := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d2", time.Now())
	identity := provideraccounts.Identity{Email: "dedicated@example.com", OrgID: "ws-d"}
	verifyFailed := func(err error) (provideraccounts.DedicatedAccount, error) {
		return provideraccounts.DedicatedAccount{}, err
	}
	probe := &waitProbe{Context: t.Context(), waiting: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := manager.replaceDedicatedLogin(probe, "codex", account.ID, identity, fresh, verifyFailed)
		done <- err
	}()
	select {
	case <-probe.waiting:
	case err := <-done:
		t.Fatalf("signing in again finished (%v) while a use of its account was in flight", err)
	}
	if _, err := manager.UseDedicatedHome("codex", account.ID); !errors.Is(err, ErrDedicatedAccountSigningIn) {
		t.Fatalf("a use while the account signs in again = %v, want ErrDedicatedAccountSigningIn", err)
	}
	if got := dedicatedLoginBytes(t, credentials, "codex", account.ID); !bytes.Equal(got, first) {
		t.Fatal("the login was replaced while a use of it was in flight")
	}
	use.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := dedicatedLoginBytes(t, credentials, "codex", account.ID); !bytes.Equal(got, fresh) {
		t.Fatal("signing in again did not install the new login")
	}
	again, err := manager.UseDedicatedHome("codex", account.ID)
	if err != nil {
		t.Fatalf("a use after signing in again: %v", err)
	}
	again.Release()
}

// Antigravity and Claude terminal threads take no dedicated account: their
// dedicated sign-in is refused before a temporary home or a process exists.
func TestOnlyClaudeAndCodexSignInADedicatedAccount(t *testing.T) {
	manager, _, _ := newTestManager(t)
	sink := &loginFrameSink{}
	manager.deps.Accounts = sink
	ran := false
	manager.deps.ProviderBinary = func(string) string { ran = true; return "" }
	if _, err := manager.StartDedicatedLogin("agy", "Work", LoginMethodRemote); !errors.Is(err, provideraccounts.ErrNoDedicatedAccounts) {
		t.Errorf("StartDedicatedLogin(agy) = %v, want ErrNoDedicatedAccounts", err)
	}
	if _, err := manager.SignInDedicatedAgain("agy", "acct", LoginMethodRemote); !errors.Is(err, provideraccounts.ErrNoDedicatedAccounts) {
		t.Errorf("SignInDedicatedAgain(agy) = %v, want ErrNoDedicatedAccounts", err)
	}
	// Claude terminal mode is no account provider at all.
	if _, err := manager.StartDedicatedLogin("claude-tui", "Work", LoginMethodRemote); err == nil {
		t.Error("StartDedicatedLogin(claude-tui) succeeded")
	}
	if ran {
		t.Fatal("a refused dedicated sign-in prepared a sign-in")
	}
	if got := manager.ProviderLoginState("agy"); got.Phase != IdleLoginState("agy").Phase {
		t.Fatalf("agy sign-in state = %+v, want idle", got)
	}
	if n := sink.count(); n != 0 {
		t.Fatalf("refused dedicated sign-ins published %d sign-in states, want none", n)
	}
}

// A dedicated sign-in that replaces another and is cancelled while it waits
// for that one to end prepares nothing, and the cancel leaves the provider
// idle.
func TestADedicatedSignInCancelledWhileItWaitsPreparesNothing(t *testing.T) {
	manager, _ := seededClaudeManager(t)
	var lookups atomic.Int32
	missing := filepath.Join(t.TempDir(), "missing-claude")
	manager.deps.ProviderBinary = func(string) string {
		lookups.Add(1)
		return missing
	}
	claudeName := string(provider.Claude)
	synctest.Test(t, func(t *testing.T) {
		manager.deps.Context = t.Context
		end := awaitingRun(t, manager)
		started := make(chan error, 1)
		go func() {
			_, err := manager.StartDedicatedLogin(claudeName, "Work", LoginMethodRemote)
			started <- err
		}()
		synctest.Wait()
		cancelled := make(chan LoginState, 1)
		go func() { cancelled <- manager.CancelProviderLogin(claudeName) }()
		synctest.Wait()
		end()
		if err := <-started; !errors.Is(err, context.Canceled) {
			t.Fatalf("the dedicated start cancelled while it waited = %v, want it cancelled", err)
		}
		if state := <-cancelled; state.Phase != LoginPhaseIdle {
			t.Fatalf("state after the cancel = %+v, want idle", state)
		}
		if n := lookups.Load(); n != 0 {
			t.Fatalf("the cancelled dedicated start prepared its sign-in (%d binary lookups), want nothing prepared", n)
		}
	})
}

// A dedicated sign-in prepares only its temporary home: the canonical login
// is not adopted into the pool, and a preparation that fails is the failure
// its own sign-in shows.
func TestADedicatedSignInsFailedPreparationIsItsOwnState(t *testing.T) {
	manager := emptyClaudeRig(t)
	sink := &loginFrameSink{}
	manager.deps.Accounts = sink
	claudeName := string(provider.Claude)
	// No temporary home can be made.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

	if _, err := manager.StartDedicatedLogin(claudeName, "Work", LoginMethodRemote); err == nil {
		t.Fatal("a dedicated sign-in with no temporary home started")
	}
	if accounts := manager.store.List(claudeName, time.Now()); len(accounts) != 0 {
		t.Fatalf("pool accounts after a dedicated sign-in = %+v, want none", accounts)
	}
	sink.mu.Lock()
	frames := append([]LoginState(nil), sink.frames...)
	sink.mu.Unlock()
	if len(frames) != 2 || frames[0].Phase != LoginPhaseStarting || frames[1].Phase != LoginPhaseFailed {
		t.Fatalf("frames = %+v, want the sign-in starting, then its failure", frames)
	}
	if state := manager.ProviderLoginState(claudeName); state.Phase != LoginPhaseFailed || state.Seq != frames[1].Seq {
		t.Fatalf("state = %+v, want the sign-in's own failure", state)
	}
}

// A dedicated sign-in cancelled while it installs its login installs
// nothing, and only the sign-in itself shows the provider idle.
func TestADedicatedSignInCancelledWhileItInstallsSavesNothing(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	sink := &loginFrameSink{}
	manager.deps.Accounts = sink
	codexName := string(provider.Codex)
	login := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d1", time.Now())
	attempt := dedicatedAttempt(t, manager, credentials, codexName, login, &dedicatedLogin{label: "Work"})

	lock := manager.dedicatedMutex(codexName)
	lock <- struct{}{}
	release := sync.OnceFunc(func() { <-lock })
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := &loginRun{provider: codexName, attempt: attempt, done: make(chan struct{}), cancel: cancel}
	manager.registerLoginRun(run)
	landed := make(chan error, 1)
	go func() {
		defer close(run.done)
		err := manager.landLogin(ctx, attempt)
		landed <- err
		manager.finishLoginRun(run, err, run.teardown())
	}()
	// The install removes the temporary home just before it takes the lock.
	waitfor.Until(t, "the install to reach the dedicated lock", func() bool {
		_, err := os.Stat(attempt.home.Path)
		return os.IsNotExist(err)
	})
	framesBefore := sink.count()
	if state := manager.CancelProviderLogin(codexName); state.Phase != LoginPhaseIdle {
		t.Fatalf("state after the cancel = %+v, want idle", state)
	}
	release()

	if err := <-landed; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled install = %v, want it cancelled", err)
	}
	if got := store.LiveDedicated(codexName); len(got) != 0 {
		t.Fatalf("dedicated accounts = %+v, want none", got)
	}
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir(codexName, id) }
	if settled, err := store.SettleDedicatedReservations(codexName, homeOf, func(string) error { return nil }); err != nil || len(settled) != 0 {
		t.Fatalf("reservations left = %+v, %v; want none", settled, err)
	}
	homes, _ := homeOf("x")
	if entries, err := os.ReadDir(filepath.Dir(homes)); (err != nil && !os.IsNotExist(err)) || len(entries) != 0 {
		t.Fatalf("dedicated homes = %v, %v; want none", entries, err)
	}
	sink.mu.Lock()
	frames := append([]LoginState(nil), sink.frames[framesBefore:]...)
	sink.mu.Unlock()
	if len(frames) != 1 || frames[0].Phase != LoginPhaseIdle {
		t.Fatalf("frames after the cancel = %+v, want the sign-in's own idle", frames)
	}
}

// A new dedicated Codex account is named by the login it installs, not by
// what the probe of the temporary home answered.
func TestANewDedicatedCodexAccountIsNamedByItsOwnLogin(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	login := codexWorkspaceLogin(t, "other@example.com", "ws-d", "rt-o1", time.Now())
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", login, &dedicatedLogin{label: "Work"})); err != nil {
		t.Fatal(err)
	}
	accounts := store.LiveDedicated("codex")
	if len(accounts) != 1 || accounts[0].Email != "other@example.com" || accounts[0].OrgID != "ws-d" {
		t.Fatalf("dedicated accounts = %+v, want the one the login names", accounts)
	}
}

// Signing a dedicated Codex account in again refuses another user's login
// even when the probe of the temporary home answers with the account's own
// email.
func TestSigningInAgainRefusesAnotherUsersCodexLogin(t *testing.T) {
	manager, store, credentials := dedicatedSignInManager(t, "dedicated@example.com")
	first := codexWorkspaceLogin(t, "dedicated@example.com", "ws-d", "rt-d1", time.Now())
	if err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", first, &dedicatedLogin{})); err != nil {
		t.Fatal(err)
	}
	account := store.LiveDedicated("codex")[0]
	other := codexWorkspaceLogin(t, "other@example.com", "ws-d", "rt-o1", time.Now())
	err := manager.landLogin(t.Context(), dedicatedAttempt(t, manager, credentials, "codex", other, &dedicatedLogin{accountID: account.ID}))
	if err == nil || !strings.Contains(err.Error(), "the dedicated account signing in again") {
		t.Fatalf("another user's login = %v, want the refusal", err)
	}
	if got := dedicatedLoginBytes(t, credentials, "codex", account.ID); !bytes.Equal(got, first) {
		t.Fatal("another user's login replaced the account's")
	}
}

// The pool keeps the email the probe answered and takes only a missing
// workspace from a Codex login's bytes.
func TestEnrichCodexIdentityTakesOnlyTheWorkspace(t *testing.T) {
	login := codexWorkspaceLogin(t, "other@example.com", "ws-o", "rt-o1", time.Now())
	for name, tc := range map[string]struct{ in, want provider.AccountInfo }{
		"probed email":     {provider.AccountInfo{Email: "probe@example.com"}, provider.AccountInfo{Email: "probe@example.com", OrgID: "ws-o"}},
		"no email":         {provider.AccountInfo{}, provider.AccountInfo{OrgID: "ws-o"}},
		"probed workspace": {provider.AccountInfo{Email: "probe@example.com", OrgID: "ws-p"}, provider.AccountInfo{Email: "probe@example.com", OrgID: "ws-p"}},
	} {
		if got := EnrichCodexIdentity(string(provider.Codex), tc.in, login); got != tc.want {
			t.Errorf("%s: EnrichCodexIdentity = %+v, want %+v", name, got, tc.want)
		}
	}
	if got := EnrichCodexIdentity(string(provider.Claude), provider.AccountInfo{}, login); got != (provider.AccountInfo{}) {
		t.Errorf("EnrichCodexIdentity(claude) = %+v, want nothing taken", got)
	}
}
