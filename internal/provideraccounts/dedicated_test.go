package provideraccounts

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

func newDedicatedFixture(t *testing.T) (*Store, *Credentials) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := NewCredentialsWithFileKeychain(t.TempDir(), Policy{})
	if err != nil {
		t.Fatal(err)
	}
	return store, credentials
}

// addDedicated reserves a home, writes a file in it, and saves the account.
func addDedicated(t *testing.T, store *Store, credentials *Credentials, providerName, email string) DedicatedAccount {
	t.Helper()
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir(providerName, id) }
	id, err := store.ReserveDedicatedHome(providerName, homeOf)
	if err != nil {
		t.Fatal(err)
	}
	writeDedicatedHome(t, credentials, providerName, id)
	account, err := store.AddDedicated(providerName, DedicatedAccount{ID: id, Email: email, OrgID: "org-1"})
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func writeDedicatedHome(t *testing.T, credentials *Credentials, providerName, id string) string {
	t.Helper()
	dir, err := credentials.DedicatedHomeDir(providerName, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"test":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func dirExists(t *testing.T, dir string) bool {
	t.Helper()
	_, err := os.Stat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// No reader of the pool returns a dedicated account: the account cards, the
// selection, the auto-switch pool, identity matching, and the scans of
// saved slots that the rotation settle walks.
func TestADedicatedAccountIsNeverInThePool(t *testing.T) {
	for _, providerName := range []string{"claude", "codex"} {
		t.Run(providerName, func(t *testing.T) {
			store, credentials := newDedicatedFixture(t)
			pooled, err := store.Add(Account{ID: "pooled", Provider: providerName, Email: "pooled@example.com"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Activate(providerName, pooled.ID); err != nil {
				t.Fatal(err)
			}
			dedicated := addDedicated(t, store, credentials, providerName, "dedicated@example.com")

			now := time.Now()
			if got := store.List(providerName, now); len(got) != 1 || got[0].ID != pooled.ID {
				t.Errorf("List = %+v, want only the pooled account", got)
			}
			if active, ok := store.Active(providerName, now); !ok || active.ID != pooled.ID {
				t.Errorf("Active = %+v, %v; want the pooled account", active, ok)
			}
			if _, ok := store.Get(providerName, dedicated.ID, now); ok {
				t.Error("Get returned the dedicated account")
			}
			pool := store.Pool(providerName)
			if len(pool.Accounts) != 1 || pool.Accounts[0].ID != pooled.ID {
				t.Errorf("Pool = %+v, want only the pooled account", pool)
			}
			if store.AutoSwitch(providerName, dedicated.ID) {
				t.Error("AutoSwitch counts the dedicated account in the pool")
			}
			if found, ok, err := store.FindByIdentity(providerName, Identity{Email: dedicated.Email, OrgID: dedicated.OrgID}); err != nil || ok {
				t.Errorf("FindByIdentity = %+v, %v, %v; want no match", found, ok, err)
			}
			slots, err := credentials.savedSlotIDs(providerName)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(slots, dedicated.ID) {
				t.Errorf("saved slots %v include the dedicated home", slots)
			}
			if got, ok := store.Dedicated(providerName, dedicated.ID); !ok || got.Email != dedicated.Email {
				t.Errorf("Dedicated = %+v, %v; want the account", got, ok)
			}
		})
	}
}

// Only Claude and Codex threads can take a dedicated account, so no other
// provider can reserve a home or save one.
func TestOnlyClaudeAndCodexHaveDedicatedAccounts(t *testing.T) {
	store, credentials := newDedicatedFixture(t)
	for _, providerName := range []string{"agy", "claude-tui", "unknown"} {
		homeOf := func(string) (string, error) { return filepath.Join(t.TempDir(), "home"), nil }
		if _, err := store.ReserveDedicatedHome(providerName, homeOf); !errors.Is(err, ErrNoDedicatedAccounts) {
			t.Errorf("ReserveDedicatedHome(%s) = %v, want ErrNoDedicatedAccounts", providerName, err)
		}
		if _, err := store.AddDedicated(providerName, DedicatedAccount{ID: "acct"}); !errors.Is(err, ErrNoDedicatedAccounts) {
			t.Errorf("AddDedicated(%s) = %v, want ErrNoDedicatedAccounts", providerName, err)
		}
		if _, err := credentials.DedicatedHome(providerName, "acct"); !errors.Is(err, ErrNoDedicatedAccounts) {
			t.Errorf("DedicatedHome(%s) = %v, want ErrNoDedicatedAccounts", providerName, err)
		}
	}
}

// A settle deletes the home of a reservation no record names and keeps the
// home of one a record names, removed or not; it leaves another data root's
// reservation, and one that names another home, alone.
func TestSettlingDedicatedReservationsKeepsEveryHomeWithARecord(t *testing.T) {
	store, credentials := newDedicatedFixture(t)
	const providerName = "codex"
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir(providerName, id) }

	kept := addDedicated(t, store, credentials, providerName, "kept@example.com")
	tombstoned := addDedicated(t, store, credentials, providerName, "removed@example.com")
	if err := store.MarkDedicatedRemoved(providerName, tombstoned.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	unsaved, err := store.ReserveDedicatedHome(providerName, homeOf)
	if err != nil {
		t.Fatal(err)
	}
	unsavedDir := writeDedicatedHome(t, credentials, providerName, unsaved)
	otherRoot := "other-root"
	otherRootDir := writeDedicatedHome(t, credentials, providerName, otherRoot)
	otherHome := "other-home"
	otherHomeDir := writeDedicatedHome(t, credentials, providerName, otherHome)

	// A crash between saving a record and clearing its reservation cannot
	// happen (AddDedicated does both in one write); a reservation beside a
	// record is still settled as listed, as are the others here.
	store.mu.Lock()
	state := cloneProviderState(store.state.Providers[providerName])
	for _, id := range []string{kept.ID, tombstoned.ID} {
		dir, _ := homeOf(id)
		state.DedicatedReservations[id] = ReservedSlot{Root: store.root, Home: dir}
	}
	state.DedicatedReservations[otherRoot] = ReservedSlot{Root: filepath.Join(t.TempDir(), "elsewhere"), Home: otherRootDir}
	state.DedicatedReservations[otherHome] = ReservedSlot{Root: store.root, Home: filepath.Join(t.TempDir(), "moved")}
	store.state.Providers[providerName] = state
	store.mu.Unlock()

	settlements, err := store.SettleDedicatedReservations(providerName, homeOf, func(id string) error {
		return credentials.RemoveDedicatedHome(providerName, id)
	})
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]SettlementOutcome{}
	for _, settlement := range settlements {
		outcomes[settlement.AccountID] = settlement.Outcome
	}
	want := map[string]SettlementOutcome{kept.ID: SettlementListed, tombstoned.ID: SettlementListed, unsaved: SettlementRemoved}
	if len(outcomes) != len(want) {
		t.Fatalf("settlements = %v, want %v", outcomes, want)
	}
	for id, outcome := range want {
		if outcomes[id] != outcome {
			t.Errorf("settlement of %s = %q, want %q", id, outcomes[id], outcome)
		}
	}
	for _, id := range []string{kept.ID, tombstoned.ID} {
		if dir, _ := homeOf(id); !dirExists(t, dir) {
			t.Errorf("the home of %s, which has a record, was deleted", id)
		}
	}
	if dirExists(t, unsavedDir) {
		t.Error("the home of a reservation with no record was kept")
	}
	if !dirExists(t, otherRootDir) || !dirExists(t, otherHomeDir) {
		t.Error("a reservation of another data root or another home was settled")
	}
	store.mu.RLock()
	left := store.state.Providers[providerName].DedicatedReservations
	store.mu.RUnlock()
	if len(left) != 2 || left[otherRoot] == (ReservedSlot{}) || left[otherHome] == (ReservedSlot{}) {
		t.Errorf("reservations left = %v, want only the other root's and the other home's", left)
	}
}

// Only an id this data root reserved can be saved, only once, and only with
// its email.
func TestADedicatedAccountNeedsItsReservation(t *testing.T) {
	store, credentials := newDedicatedFixture(t)
	if _, err := store.AddDedicated("codex", DedicatedAccount{ID: "never-reserved", Email: "a@example.com"}); !errors.Is(err, ErrDedicatedHomeNotReserved) {
		t.Fatalf("saving an id never reserved = %v, want ErrDedicatedHomeNotReserved", err)
	}
	account := addDedicated(t, store, credentials, "codex", "a@example.com")
	if _, err := store.AddDedicated("codex", DedicatedAccount{ID: account.ID, Email: "a@example.com"}); err == nil {
		t.Fatal("saving a saved account again succeeded")
	}
	if _, ok := store.Dedicated("codex", "never-reserved"); ok {
		t.Fatal("a refused id was saved")
	}
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir("codex", id) }
	id, err := store.ReserveDedicatedHome("codex", homeOf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddDedicated("codex", DedicatedAccount{ID: id}); err == nil {
		t.Fatal("an account with no email was saved")
	}
}

// Removal keeps the record, marked removed, until its home is deleted and the
// record dropped; a record in use cannot be dropped.
func TestARemovedDedicatedAccountKeepsItsRecordUntilDropped(t *testing.T) {
	store, credentials := newDedicatedFixture(t)
	const providerName = "claude"
	account := addDedicated(t, store, credentials, providerName, "a@example.com")
	if err := store.DropDedicated(providerName, account.ID); err == nil {
		t.Fatal("DropDedicated dropped an account in use")
	}
	if err := store.MarkDedicatedRemoved(providerName, account.ID, time.UnixMilli(1000)); err != nil {
		t.Fatal(err)
	}
	if got, ok := store.Dedicated(providerName, account.ID); !ok || got.RemovedAt != 1000 {
		t.Fatalf("Dedicated = %+v, %v; want the removed record", got, ok)
	}
	if got := store.RemovedDedicated(providerName); len(got) != 1 || got[0].ID != account.ID {
		t.Fatalf("RemovedDedicated = %+v", got)
	}
	if err := store.MarkDedicatedRemoved(providerName, "missing", time.Now()); !errors.Is(err, ErrDedicatedAccountMissing) {
		t.Fatalf("MarkDedicatedRemoved(missing) = %v", err)
	}
	// A dedicated Claude home links directories of the main home; removing
	// the home removes the link and keeps what it points to.
	dir, err := credentials.DedicatedHomeDir(providerName, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(t.TempDir(), "skills")
	for _, made := range []string{dir, shared} {
		if err := os.MkdirAll(made, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(shared, "kept"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(dir, "skills")); err != nil {
		t.Fatal(err)
	}
	if err := credentials.RemoveDedicatedHome(providerName, account.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, "kept")); err != nil {
		t.Fatalf("removing the dedicated home removed what its link points to: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the dedicated home outlived its removal: %v", err)
	}
	if err := store.DropDedicated(providerName, account.ID); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewStore(store.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.Dedicated(providerName, account.ID); ok {
		t.Fatal("the dropped record is still on disk")
	}
}

// A dedicated home lies in its provider's main home, apart from the pool's
// slots, and each provider's state copy owns its dedicated records.
func TestDedicatedHomesAndRecords(t *testing.T) {
	store, credentials := newDedicatedFixture(t)
	dir, err := credentials.DedicatedHomeDir("claude", "acct-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(credentials.userHome, ".claude", "agent-overflow-homes", "acct-1"); dir != want {
		t.Fatalf("DedicatedHomeDir = %q, want %q", dir, want)
	}
	if _, err := credentials.DedicatedHomeDir("codex", "../x"); err == nil {
		t.Fatal("DedicatedHomeDir took an id that is not a path element")
	}
	account := addDedicated(t, store, credentials, "codex", "a@example.com")
	clone := cloneProviderState(store.state.Providers["codex"])
	clone.Dedicated[0].Label = "changed"
	if got, _ := store.Dedicated("codex", account.ID); got.Label != "" {
		t.Fatal("cloneProviderState shares the dedicated records")
	}
}

// Deleting a dedicated Claude home deletes its login first, under the CLI's
// own credential locks for that home: a CLI holding them is waited for, and
// the home is gone, its login with it, once it lets go.
func TestRemovingADedicatedClaudeHomeDeletesItsLoginUnderTheCLIsLocks(t *testing.T) {
	store, credentials := newDedicatedFixture(t)
	account := addDedicated(t, store, credentials, "claude", "dedicated@example.com")
	dir, err := credentials.DedicatedHomeDir("claude", account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, claudeCredentialFileName), []byte(`{"claudeAiOauth":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, storageLock := lockPaths(t, dir)
	takeLockLikeTheCLI(t, storageLock, 0)
	waited := false
	lockHeldForTest = func(path string) {
		if path == storageLock && !waited {
			waited = true
			if err := os.Remove(storageLock); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { lockHeldForTest = nil })

	if err := credentials.RemoveDedicatedHome("claude", account.ID); err != nil {
		t.Fatal(err)
	}
	if !waited {
		t.Fatal("the home was deleted without taking the CLI's credential locks for it")
	}
	if dirExists(t, dir) {
		t.Fatal("the home survived its removal")
	}
	assertLocksReleased(t, dir)
}

// A dedicated login is deleted whether or not its home still exists, and
// deleting one that is gone succeeds.
func TestRemovingADedicatedLoginIsIdempotent(t *testing.T) {
	store, credentials := newDedicatedFixture(t)
	for _, providerName := range []string{"claude", "codex"} {
		account := addDedicated(t, store, credentials, providerName, providerName+"@example.com")
		dir, err := credentials.DedicatedHomeDir(providerName, account.ID)
		if err != nil {
			t.Fatal(err)
		}
		home, err := credentials.DedicatedHome(providerName, account.ID)
		if err != nil {
			t.Fatal(err)
		}
		login, err := home.CredentialFile(provider.ProviderKind(providerName))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(login, []byte(`{"login":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := credentials.RemoveDedicatedCredential(providerName, account.ID); err != nil {
				t.Fatalf("%s: %v", providerName, err)
			}
		}
		if _, err := os.Lstat(login); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s login survived its removal: %v", providerName, err)
		}
		if !dirExists(t, dir) {
			t.Fatalf("removing the %s login deleted its home", providerName)
		}
		if err := credentials.RemoveDedicatedHome(providerName, account.ID); err != nil {
			t.Fatal(err)
		}
		if err := credentials.RemoveDedicatedCredential(providerName, account.ID); err != nil {
			t.Fatalf("%s: removing the login of a deleted home: %v", providerName, err)
		}
	}
}

// A home names the credential file the canonical store uses, so a dedicated
// home's login is the file its provider reads.
func TestAHomeNamesTheProvidersCredentialFile(t *testing.T) {
	_, credentials := newDedicatedFixture(t)
	canonical, err := provider.CanonicalHome(credentials.userHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, providerName := range []string{"claude", "codex"} {
		got, err := canonical.CredentialFile(provider.ProviderKind(providerName))
		if err != nil {
			t.Fatal(err)
		}
		want, err := credentials.ActiveCredentialPath(providerName)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s credential file = %s, want %s", providerName, got, want)
		}
	}
	if _, err := canonical.CredentialFile(provider.Agy); !errors.Is(err, provider.ErrNotInHome) {
		t.Errorf("an Antigravity credential file = %v, want ErrNotInHome", err)
	}
}

// A dedicated Claude login is written under the CLI's own credential locks
// for its home, and reads back as written; a signed-out credential is
// refused.
func TestWritingADedicatedClaudeLoginTakesTheCLIsLocks(t *testing.T) {
	store, _ := newDedicatedFixture(t)
	credentials := newHuskAwareCredentials(t)
	homeOf := func(id string) (string, error) { return credentials.DedicatedHomeDir("claude", id) }
	id, err := store.ReserveDedicatedHome("claude", homeOf)
	if err != nil {
		t.Fatal(err)
	}
	if err := credentials.WriteDedicatedCredential("claude", id, []byte(`{"claudeAiOauth":{}}`)); err == nil {
		t.Fatal("a login was written into a home that does not exist")
	}
	if err := credentials.CreateDedicatedHome("claude", id); err != nil {
		t.Fatal(err)
	}
	if err := credentials.WriteDedicatedCredential("claude", id, []byte("husk")); !errors.Is(err, ErrSignedOutCredential) {
		t.Fatalf("writing a signed-out credential = %v, want ErrSignedOutCredential", err)
	}
	dir, _ := homeOf(id)
	_, _, storageLock := lockPaths(t, dir)
	takeLockLikeTheCLI(t, storageLock, 0)
	waited := false
	lockHeldForTest = func(path string) {
		if path == storageLock && !waited {
			waited = true
			if err := os.Remove(storageLock); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { lockHeldForTest = nil })
	login := []byte(`{"claudeAiOauth":{"accessToken":"a"}}`)
	if err := credentials.WriteDedicatedCredential("claude", id, login); err != nil {
		t.Fatal(err)
	}
	if !waited {
		t.Fatal("the login was written without taking the CLI's credential locks for its home")
	}
	assertLocksReleased(t, dir)
	got, err := credentials.ReadDedicatedCredential(t.Context(), "claude", id)
	if err != nil || string(got.Bytes()) != string(login) {
		t.Fatalf("read back %v, want the login written", err)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("home mode = %v, %v; want 0700", info.Mode().Perm(), err)
	}
}

func TestDedicatedHomeRefusesSymlinkInManagedPath(t *testing.T) {
	for _, component := range []string{"parent", "home"} {
		t.Run(component, func(t *testing.T) {
			_, c := newDedicatedFixture(t)
			dir, err := c.DedicatedHomeDir("codex", "one")
			if err != nil {
				t.Fatal(err)
			}
			link, outside := dir, t.TempDir()
			victim := outside
			if component == "parent" {
				link = filepath.Dir(dir)
				victim = filepath.Join(outside, "one")
			}
			for _, p := range []string{filepath.Dir(link), victim} {
				if err := os.MkdirAll(p, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(victim, "auth.json")
			if err := os.WriteFile(file, []byte("private"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := c.CreateDedicatedHome("codex", "one"); err == nil {
				t.Error("created through symlink")
			}
			if _, err := c.ReadDedicatedCredential(t.Context(), "codex", "one"); err == nil {
				t.Error("read through symlink")
			}
			if err := c.RemoveDedicatedHome("codex", "one"); err == nil {
				t.Error("removed through symlink")
			}
			assertFileContents(t, file, "private")
		})
	}
}
