package provideraccountapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"agent-overflow/internal/provideraccounts"
)

// addDedicatedAccount saves a dedicated account of providerName whose home
// holds one file, and returns it with that home's directory.
func addDedicatedAccount(t *testing.T, store *provideraccounts.Store, credentials *provideraccounts.Credentials, providerName string) (provideraccounts.DedicatedAccount, string) {
	t.Helper()
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir(providerName, id) }
	id, err := store.ReserveDedicatedHome(providerName, homeOf)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := homeOf(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"test":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	account, err := store.AddDedicated(providerName, provideraccounts.DedicatedAccount{ID: id, Email: "dedicated@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	return account, dir
}

// removal is the ports of a removal whose account named reports on and
// which has no session to end.
func removal(named func() (bool, error)) DedicatedRemovalPorts {
	return DedicatedRemovalPorts{Named: named, EndSessions: func(context.Context) ([]string, error) { return nil, nil }}
}

func homeExists(t *testing.T, dir string) bool {
	t.Helper()
	_, err := os.Stat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// waitProbe is a context that reports when a caller first waits on it.
type waitProbe struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (p *waitProbe) Done() <-chan struct{} {
	p.once.Do(func() { close(p.waiting) })
	return p.Context.Done()
}

// A removal that starts while a bind is between its check and its write
// waits for the bind, sees the thread it bound, and keeps the account's home.
func TestARemovalWaitsForABindInFlight(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	const providerName = "codex"
	account, dir := addDedicatedAccount(t, store, credentials, providerName)

	var mu sync.Mutex
	bound := false
	inBind := make(chan struct{})
	release := make(chan struct{})
	bindDone := make(chan error, 1)
	go func() {
		bindDone <- manager.BindThreadAccount(t.Context(), providerName, account.ID, func() error {
			close(inBind)
			<-release
			mu.Lock()
			bound = true
			mu.Unlock()
			return nil
		})
	}()
	<-inBind

	probe := &waitProbe{Context: t.Context(), waiting: make(chan struct{})}
	removeDone := make(chan error, 1)
	go func() {
		_, err := manager.RemoveDedicatedAccount(probe, providerName, account.ID, removal(func() (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return bound, nil
		}))
		removeDone <- err
	}()
	select {
	case <-probe.waiting:
	case err := <-removeDone:
		t.Fatalf("the removal finished (%v) while a bind of its account was in flight", err)
	}
	close(release)
	if err := <-bindDone; err != nil {
		t.Fatal(err)
	}
	if err := <-removeDone; err != nil {
		t.Fatal(err)
	}
	if !homeExists(t, dir) {
		t.Fatal("the home of an account a thread is bound to was deleted")
	}
	if got, ok := store.Dedicated(providerName, account.ID); !ok || !got.Removed() {
		t.Fatalf("record = %+v, %v; want it kept, marked removed", got, ok)
	}
}

// A removed account binds no thread and gives no home; nothing falls back to
// the pool.
func TestARemovedDedicatedAccountIsRefused(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	const providerName = "claude"
	named, _ := addDedicatedAccount(t, store, credentials, providerName)
	unnamed, unnamedDir := addDedicatedAccount(t, store, credentials, providerName)

	home, err := manager.DedicatedHome(providerName, named.ID)
	if err != nil {
		t.Fatal(err)
	}
	want, err := credentials.DedicatedHome(providerName, named.ID)
	if err != nil || home != want {
		t.Fatalf("DedicatedHome = %v, %v; want %v", home, err, want)
	}

	if _, err := manager.RemoveDedicatedAccount(t.Context(), providerName, named.ID, removal(func() (bool, error) { return true, nil })); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.RemoveDedicatedAccount(t.Context(), providerName, unnamed.ID, removal(func() (bool, error) { return false, nil })); err != nil {
		t.Fatal(err)
	}
	if homeExists(t, unnamedDir) {
		t.Fatal("the home of a removed account no thread names was kept")
	}
	if _, ok := store.Dedicated(providerName, unnamed.ID); ok {
		t.Fatal("the record of a removed account no thread names was kept")
	}

	bind := func() error { t.Fatal("bind ran for a refused account"); return nil }
	for id, wantErr := range map[string]error{named.ID: ErrDedicatedAccountRemoved, unnamed.ID: ErrDedicatedAccountMissing} {
		if _, err := manager.DedicatedHome(providerName, id); !errors.Is(err, wantErr) {
			t.Errorf("DedicatedHome(%s) = %v, want %v", id, err, wantErr)
		}
		if err := manager.BindThreadAccount(t.Context(), providerName, id, bind); !errors.Is(err, wantErr) {
			t.Errorf("BindThreadAccount(%s) = %v, want %v", id, err, wantErr)
		}
	}
}

// Returning a thread to the pool takes the same path as a binding: the
// write runs under the dedicated lock, whatever accounts exist.
func TestAThreadReturnsToThePoolThroughTheBind(t *testing.T) {
	manager, _, _ := newTestManager(t)
	ran := false
	if err := manager.BindThreadAccount(t.Context(), "codex", "", func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("returning a thread to the pool = %v (write ran: %v), want the write", err, ran)
	}
}

// Neither an Antigravity thread nor a Claude terminal thread can be bound.
func TestOnlyClaudeAndCodexThreadsBind(t *testing.T) {
	manager, _, _ := newTestManager(t)
	for _, providerName := range []string{"agy", "claude-tui"} {
		err := manager.BindThreadAccount(t.Context(), providerName, "acct", func() error {
			t.Fatalf("bind ran for %s", providerName)
			return nil
		})
		if !errors.Is(err, provideraccounts.ErrNoDedicatedAccounts) {
			t.Errorf("BindThreadAccount(%s) = %v, want ErrNoDedicatedAccounts", providerName, err)
		}
		if _, err := manager.DedicatedHome(providerName, "acct"); !errors.Is(err, provideraccounts.ErrNoDedicatedAccounts) {
			t.Errorf("DedicatedHome(%s) = %v, want ErrNoDedicatedAccounts", providerName, err)
		}
	}
}

// The boot settle deletes the home of a reservation never saved and of a
// removed account no thread names any more, and keeps every other home.
func TestSettleDedicatedHomes(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	live, liveDir := addDedicatedAccount(t, store, credentials, "claude")
	stillNamed, stillNamedDir := addDedicatedAccount(t, store, credentials, "codex")
	released, releasedDir := addDedicatedAccount(t, store, credentials, "codex")
	for _, id := range []string{stillNamed.ID, released.ID} {
		if _, err := manager.RemoveDedicatedAccount(t.Context(), "codex", id, removal(func() (bool, error) { return true, nil })); err != nil {
			t.Fatal(err)
		}
	}
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir("claude", id) }
	unsaved, err := store.ReserveDedicatedHome("claude", homeOf)
	if err != nil {
		t.Fatal(err)
	}
	unsavedDir, _ := homeOf(unsaved)
	if err := os.MkdirAll(unsavedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	named := func(providerName, accountID string) (bool, error) {
		return accountID == stillNamed.ID || accountID == live.ID, nil
	}
	if err := manager.SettleDedicatedHomes(t.Context(), named); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{liveDir: true, stillNamedDir: true, releasedDir: false, unsavedDir: false} {
		if got := homeExists(t, dir); got != want {
			t.Errorf("home %s exists = %t, want %t", dir, got, want)
		}
	}
	if _, ok := store.Dedicated("codex", released.ID); ok {
		t.Error("the record of a removed account no thread names was kept")
	}
	if got, ok := store.Dedicated("codex", stillNamed.ID); !ok || !got.Removed() {
		t.Errorf("record = %+v, %v; want it kept, marked removed", got, ok)
	}
}
