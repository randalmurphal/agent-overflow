package provideraccountapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// writeDedicatedLogin puts a providerName login in the home at dir and
// returns its path.
func writeDedicatedLogin(t *testing.T, providerName, dir string) string {
	t.Helper()
	name := map[string]string{"claude": ".credentials.json", "codex": "auth.json"}[providerName]
	login := filepath.Join(dir, name)
	if err := os.WriteFile(login, []byte(`{"login":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return login
}

func fileExists(t *testing.T, path string) bool {
	t.Helper()
	return homeExists(t, path)
}

// A removal waits for the uses of its account in flight, and refuses new
// ones with its reason while it does; another account's use goes on. Once
// it has marked the account removed, a use is refused for that.
func TestARemovalWaitsForTheUsesOfItsAccount(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	const providerName = "codex"
	account, dir := addDedicatedAccount(t, store, credentials, providerName)
	other, _ := addDedicatedAccount(t, store, credentials, providerName)

	use, err := manager.UseDedicatedHome(providerName, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := credentials.DedicatedHome(providerName, account.ID); use.Home != want {
		t.Fatalf("use home = %v, want %v", use.Home, want)
	}
	probe := &waitProbe{Context: t.Context(), waiting: make(chan struct{})}
	removeDone := make(chan error, 1)
	go func() {
		_, err := manager.RemoveDedicatedAccount(probe, providerName, account.ID, removal(func() (bool, error) { return false, nil }))
		removeDone <- err
	}()
	select {
	case <-probe.waiting:
	case err := <-removeDone:
		t.Fatalf("the removal finished (%v) while a use of its account was in flight", err)
	}
	if _, err := manager.UseDedicatedHome(providerName, account.ID); !errors.Is(err, ErrDedicatedAccountRemoving) {
		t.Fatalf("a use while the account is being removed = %v, want ErrDedicatedAccountRemoving", err)
	}
	otherUse, err := manager.UseDedicatedHome(providerName, other.ID)
	if err != nil {
		t.Fatalf("a use of another account during the removal: %v", err)
	}
	otherUse.Release()
	if _, ok := store.Dedicated(providerName, account.ID); !ok || !homeExists(t, dir) {
		t.Fatal("the removal went ahead while a use of its account was in flight")
	}

	use.Release()
	use.Release()
	if err := <-removeDone; err != nil {
		t.Fatal(err)
	}
	if homeExists(t, dir) {
		t.Fatal("the home of a removed account no thread names was kept")
	}
	if _, err := manager.UseDedicatedHome(providerName, account.ID); !errors.Is(err, ErrDedicatedAccountMissing) {
		t.Fatalf("a use after the removal = %v, want ErrDedicatedAccountMissing", err)
	}
}

// A removal whose context ends while it waits for a use marks nothing and
// lets the account be used again.
func TestARemovalThatStopsWaitingChangesNothing(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	const providerName = "claude"
	account, _ := addDedicatedAccount(t, store, credentials, providerName)
	use, err := manager.UseDedicatedHome(providerName, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer use.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	ports := DedicatedRemovalPorts{
		Named: func() (bool, error) { return false, nil },
		EndSessions: func(context.Context) ([]string, error) {
			t.Fatal("sessions ended by a removal that never held the account")
			return nil, nil
		},
	}
	if _, err := manager.RemoveDedicatedAccount(ctx, providerName, account.ID, ports); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("removal = %v, want its context's end", err)
	}
	if got, ok := store.Dedicated(providerName, account.ID); !ok || got.Removed() {
		t.Fatalf("record = %+v, %v; want it unchanged", got, ok)
	}
	again, err := manager.UseDedicatedHome(providerName, account.ID)
	if err != nil {
		t.Fatalf("a use after the removal stopped: %v", err)
	}
	again.Release()
}

// endsWithTheUse is a context that ends when the test says, without waking
// a caller that waits on it: what a removal sees when its context ends as
// the last use of its account is released and it wakes for the release.
type endsWithTheUse struct {
	waitProbe
	ended atomic.Bool
}

func (c *endsWithTheUse) Done() <-chan struct{} {
	c.waitProbe.Done()
	return nil
}

func (c *endsWithTheUse) Err() error {
	if c.ended.Load() {
		return context.Canceled
	}
	return nil
}

// A removal whose context ends as the last use of its account is released
// marks nothing.
func TestARemovalWhoseContextEndsAsItsLastUseEndsMarksNothing(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	const providerName = "codex"
	account, _ := addDedicatedAccount(t, store, credentials, providerName)
	ports := DedicatedRemovalPorts{
		Named: func() (bool, error) { return false, nil },
		EndSessions: func(context.Context) ([]string, error) {
			t.Error("sessions ended by a removal whose context had ended")
			return nil, nil
		},
	}
	use, err := manager.UseDedicatedHome(providerName, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &endsWithTheUse{waitProbe: waitProbe{Context: t.Context(), waiting: make(chan struct{})}}
	done := make(chan error, 1)
	go func() {
		_, err := manager.RemoveDedicatedAccount(ctx, providerName, account.ID, ports)
		done <- err
	}()
	select {
	case <-ctx.waiting:
	case err := <-done:
		t.Fatalf("the removal finished (%v) while a use of its account was in flight", err)
	}
	ctx.ended.Store(true)
	use.Release()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("removal = %v, want its context's end", err)
	}
	if got, ok := store.Dedicated(providerName, account.ID); !ok || got.Removed() {
		t.Fatalf("record = %+v, %v; want it unchanged", got, ok)
	}
}

// A removal ends the sessions on its account once nothing can start one,
// returns the threads it ended, and deletes the login; the home of an
// account a thread still names stays.
func TestARemovalEndsItsAccountsSessionsAndDeletesTheLogin(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	const providerName = "codex"
	account, dir := addDedicatedAccount(t, store, credentials, providerName)
	login := writeDedicatedLogin(t, providerName, dir)

	ports := DedicatedRemovalPorts{
		Named: func() (bool, error) { return true, nil },
		EndSessions: func(context.Context) ([]string, error) {
			if got, ok := store.Dedicated(providerName, account.ID); !ok || !got.Removed() {
				t.Error("sessions were ended before the account was marked removed")
			}
			if _, err := manager.UseDedicatedHome(providerName, account.ID); err == nil {
				t.Error("a use was admitted while the removal ended the sessions")
			}
			return []string{"thread-1", "thread-2"}, nil
		},
	}
	ended, err := manager.RemoveDedicatedAccount(t.Context(), providerName, account.ID, ports)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ended, []string{"thread-1", "thread-2"}) {
		t.Fatalf("ended = %v, want the threads whose sessions ended", ended)
	}
	if fileExists(t, login) {
		t.Fatal("the login of a removed account survived")
	}
	if !homeExists(t, dir) {
		t.Fatal("the home of an account a thread names was deleted")
	}
}

// A removal whose sessions did not all end keeps the login, since a
// session may still run on it, reports the failure, and leaves the account
// marked removed; calling it again finishes it. A removal that stopped after
// its mark leaves what the boot settle finishes: the login deleted, and the
// home and record of an account no thread names.
func TestTheBootFinishesARemovalThatStoppedAfterItsMark(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	const providerName = "claude"
	failed, failedDir := addDedicatedAccount(t, store, credentials, providerName)
	failedLogin := writeDedicatedLogin(t, providerName, failedDir)
	endErr := errors.New("a session did not close")
	ports := DedicatedRemovalPorts{
		Named:       func() (bool, error) { return true, nil },
		EndSessions: func(context.Context) ([]string, error) { return []string{"thread-1"}, endErr },
	}
	ended, err := manager.RemoveDedicatedAccount(t.Context(), providerName, failed.ID, ports)
	if !errors.Is(err, endErr) || !slices.Equal(ended, []string{"thread-1"}) {
		t.Fatalf("removal = %v, %v; want the threads it ended and the failure", ended, err)
	}
	if !fileExists(t, failedLogin) {
		t.Fatal("a removal whose sessions did not all end deleted the login")
	}
	if got, ok := store.Dedicated(providerName, failed.ID); !ok || !got.Removed() {
		t.Fatalf("record = %+v, %v; want it marked removed", got, ok)
	}
	ports.EndSessions = removal(nil).EndSessions
	if _, err := manager.RemoveDedicatedAccount(t.Context(), providerName, failed.ID, ports); err != nil {
		t.Fatalf("removing the account again: %v", err)
	}
	if fileExists(t, failedLogin) {
		t.Fatal("removing the account again kept the login")
	}

	stopped, stoppedDir := addDedicatedAccount(t, store, credentials, providerName)
	stoppedLogin := writeDedicatedLogin(t, providerName, stoppedDir)
	ports.EndSessions = func(context.Context) ([]string, error) { return nil, endErr }
	if _, err := manager.RemoveDedicatedAccount(t.Context(), providerName, stopped.ID, ports); !errors.Is(err, endErr) {
		t.Fatalf("removal = %v, want the failure", err)
	}
	named, namedDir := addDedicatedAccount(t, store, credentials, providerName)
	namedLogin := writeDedicatedLogin(t, providerName, namedDir)
	unnamed, unnamedDir := addDedicatedAccount(t, store, credentials, providerName)
	writeDedicatedLogin(t, providerName, unnamedDir)
	for _, id := range []string{named.ID, unnamed.ID} {
		if err := store.MarkDedicatedRemoved(providerName, id, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.SettleDedicatedHomes(t.Context(), func(_, accountID string) (bool, error) {
		return accountID == named.ID || accountID == failed.ID || accountID == stopped.ID, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{namedLogin, stoppedLogin} {
		if fileExists(t, login) {
			t.Fatal("the boot kept the login of a removed account")
		}
	}
	if !homeExists(t, namedDir) {
		t.Fatal("the boot deleted the home of a removed account a thread names")
	}
	if homeExists(t, unnamedDir) {
		t.Fatal("the boot kept the home of a removed account no thread names")
	}
	if _, ok := store.Dedicated(providerName, unnamed.ID); ok {
		t.Fatal("the boot kept the record of a removed account no thread names")
	}
}
