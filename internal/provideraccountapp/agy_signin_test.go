package provideraccountapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/testutil/mockexec"
)

// completedAgyLogin is what `agy acp --login` leaves behind: a temporary home
// holding the new credential.
func completedAgyLogin(t *testing.T, rig agyReadingRig, credential []byte) *loginAttempt {
	t.Helper()
	agyName := string(provider.Agy)
	home, err := rig.credentials.NewEphemeralHomeWithCredential(agyName, credential, provideraccounts.EphemeralOwner{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = home.Cleanup() })
	return &loginAttempt{provider: agyName, binary: rig.manager.providerBinaryPath(agyName), home: home}
}

func agyAccountIDs(rig agyReadingRig) []string {
	var ids []string
	for _, account := range rig.manager.store.List(string(provider.Agy), time.Now()) {
		ids = append(ids, account.ID)
	}
	return ids
}

// Signing in again to the selected Antigravity account renews it purely from
// the local id_token_email persisted by agy, making zero outbound HTTP requests.
func TestAnAgySignInRenewsFromLocalEmailWithoutHTTP(t *testing.T) {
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
	if result.ID != rig.devID || result.Email != "dev@example.com" {
		t.Fatalf("sign-in landed on %+v, want dev renewed", result.Account)
	}
	if got := agyAccountIDs(rig); len(got) != 1 || got[0] != rig.devID {
		t.Fatalf("accounts after the renewal = %v, want only dev", got)
	}
	if got := rig.slot(t, rig.devID); got != string(renewed) {
		t.Fatalf("dev's slot = %s, want the renewed login", got)
	}
}

// A sign-in whose verification probe failed and whose teardown then failed too,
// ended as the coordinator ends every run: the person reads the verification
// error and the teardown's failure, and the audit names the teardown, since
// the temporary home it left holds the new credential.
func TestAFailedSignInWhoseTeardownFailedSaysBoth(t *testing.T) {
	rig := newAgyReadingRigAt(t, t.TempDir())
	audit := filepath.Join(t.TempDir(), "audit.log")
	rig.manager.auditPath = audit
	failingProbe := mockexec.Write(t, filepath.Join(t.TempDir(), "failing-agy"), "#!/bin/bash\nexit 1\n")
	rig.manager.deps.ProviderBinary = func(string) string { return failingProbe }
	// A sign-in's temporary home is made in the temp directory, which every
	// test process of a run shares: this one is the test's own to make
	// read-only.
	own := t.TempDir()
	t.Setenv("TMPDIR", own)
	attempt := completedAgyLogin(t, rig, agyCredential("dev-new", "dev@example.com"))
	run := &loginRun{provider: string(provider.Agy), attempt: attempt, done: make(chan struct{}), cancel: func() {}}
	rig.manager.registerLoginRun(run)

	_, err := rig.manager.adoptLogin(context.Background(), attempt)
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
	rig.manager.finishLoginRun(run, err, down)

	state := rig.manager.ProviderLoginState(string(provider.Agy))
	if state.Phase != LoginPhaseFailed || !strings.HasPrefix(state.Error, loginProse(err)) || !strings.Contains(state.Error, "remove temporary agy home") {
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
