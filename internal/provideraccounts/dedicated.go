package provideraccounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/provider"
)

// Dedicated accounts: a login that only the threads bound to it use.
//
// A dedicated account lives in its own provider home
// (provider.UserHome.DedicatedHomeOf), never in the pool's slots, and its
// record is a DedicatedAccount in ProviderState.Dedicated, never an Account in
// ProviderState.Accounts. Every reader of the pool (List, Active, Get, Pool,
// AutoSwitch, FindByIdentity, the slot and rotation scans) reads Accounts or
// the slot directory, so none of them can return one.
//
// A home is reserved before it exists (ReserveDedicatedHome), the same rule
// as a slot (reserved_slots.go): only the data root that reserved it settles
// it, only under the home it names, and a home whose record exists is never
// deleted by a settle. A removed account whose threads still name it keeps
// its record, marked removed, so those threads can say why they refuse; its
// home is deleted when no thread names it (DropDedicated).

// DedicatedAccount is the metadata of one dedicated account. Credential
// material is absent, as on Account.
type DedicatedAccount struct {
	ID    string `json:"id"`
	Email string `json:"email,omitempty"`
	OrgID string `json:"orgId,omitempty"`
	// Label is the name the person gave the account.
	Label   string `json:"label,omitempty"`
	AddedAt int64  `json:"addedAt"`
	// RemovedAt is when the account was removed, in epoch milliseconds; 0
	// while it is in use. A removed account binds no thread and starts no
	// session; its record stays while a thread names it.
	RemovedAt int64 `json:"removedAt,omitempty"`
}

// Removed reports that the account was removed.
func (a DedicatedAccount) Removed() bool { return a.RemovedAt != 0 }

// ErrNoDedicatedAccounts refuses a dedicated account for a provider whose
// threads cannot take one (provider.Capabilities.DedicatedAccounts).
var ErrNoDedicatedAccounts = errors.New("this provider's threads cannot take a dedicated account")

// ErrDedicatedHomeNotReserved refuses saving a dedicated account whose id
// this data root did not reserve.
var ErrDedicatedHomeNotReserved = errors.New("no dedicated home was reserved for this id here")

// ErrDedicatedAccountMissing reports a dedicated account id this store has
// no record of.
var ErrDedicatedAccountMissing = errors.New("no dedicated account has this id")

func dedicatedProvider(providerName string) (provider.ProviderKind, error) {
	kind := provider.ProviderKind(providerName)
	if !provider.CapabilitiesForProvider(providerName).DedicatedAccounts {
		return "", fmt.Errorf("provideraccounts: %s: %w", providerName, ErrNoDedicatedAccounts)
	}
	return kind, nil
}

// dedicatedUserHome is the user's home these credentials run against, and
// providerName's kind, for a dedicated account accountID.
func (c *Credentials) dedicatedUserHome(providerName, accountID string) (provider.UserHome, provider.ProviderKind, error) {
	kind, err := dedicatedProvider(providerName)
	if err != nil {
		return provider.UserHome{}, "", err
	}
	if !safeAccountID.MatchString(accountID) {
		return provider.UserHome{}, "", fmt.Errorf("provideraccounts: invalid dedicated account id %q", accountID)
	}
	user, err := provider.NewUserHome(c.userHome)
	if err != nil {
		return provider.UserHome{}, "", err
	}
	dir, err := user.DedicatedHomeDir(kind, accountID)
	if err != nil {
		return provider.UserHome{}, "", err
	}
	if err := validateDirectoryIfPresent(filepath.Dir(dir), "dedicated homes directory"); err != nil {
		return provider.UserHome{}, "", err
	}
	if err := validateDirectoryIfPresent(dir, "dedicated account directory"); err != nil {
		return provider.UserHome{}, "", err
	}
	return user, kind, nil
}

// DedicatedHome is the home of providerName's dedicated account accountID
// under the user's home these credentials run against: the one place a
// dedicated home is resolved.
func (c *Credentials) DedicatedHome(providerName, accountID string) (provider.Home, error) {
	user, kind, err := c.dedicatedUserHome(providerName, accountID)
	if err != nil {
		return provider.Home{}, err
	}
	return user.DedicatedHomeOf(kind, accountID)
}

// DedicatedHomeDir is the configuration directory of that home: the
// directory a reservation records and RemoveDedicatedHome deletes.
func (c *Credentials) DedicatedHomeDir(providerName, accountID string) (string, error) {
	user, kind, err := c.dedicatedUserHome(providerName, accountID)
	if err != nil {
		return "", err
	}
	return user.DedicatedHomeDir(kind, accountID)
}

// CreateDedicatedHome creates the configuration directory of
// providerName's dedicated account accountID, and the directory of
// dedicated homes it lives in, mode 0700. The caller reserved the id
// (ReserveDedicatedHome) first. A directory that exists is kept; a symlink
// in its place is refused.
func (c *Credentials) CreateDedicatedHome(providerName, accountID string) error {
	dir, err := c.DedicatedHomeDir(providerName, accountID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("provideraccounts: create the %s dedicated homes: %w", providerName, err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("provideraccounts: create the %s dedicated home %s: %w", providerName, accountID, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("provideraccounts: inspect the %s dedicated home %s: %w", providerName, accountID, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("provideraccounts: the %s dedicated home %s is not a directory", providerName, accountID)
	}
	return nil
}

// dedicatedLogin is where providerName's dedicated account accountID keeps
// its login: the home's configuration directory, which names a macOS
// Keychain item, and the credential file inside it.
func (c *Credentials) dedicatedLogin(providerName, accountID string) (dir, file string, err error) {
	home, err := c.DedicatedHome(providerName, accountID)
	if err != nil {
		return "", "", err
	}
	kind := provider.ProviderKind(providerName)
	if dir, err = home.ConfigDir(kind); err != nil {
		return "", "", err
	}
	if file, err = home.CredentialFile(kind); err != nil {
		return "", "", err
	}
	return dir, file, nil
}

// ReadDedicatedCredential reads the login of providerName's dedicated
// account accountID from its home. A Keychain read ends when ctx ends.
func (c *Credentials) ReadDedicatedCredential(ctx context.Context, providerName, accountID string) (CredentialSnapshot, error) {
	dir, file, err := c.dedicatedLogin(providerName, accountID)
	if err != nil {
		return CredentialSnapshot{}, err
	}
	if kc, ok := c.keychainFor(providerName); ok {
		data, err := kc.readContext(ctx, dir, false)
		return NewCredentialSnapshot(data), err
	}
	return readCredentialSnapshot(file)
}

// WriteDedicatedCredential installs data as the login of providerName's
// dedicated account accountID, in the home CreateDedicatedHome made, under
// the CLI's credential locks for that home. A signed-out credential is
// refused, as every credential write refuses one.
func (c *Credentials) WriteDedicatedCredential(providerName, accountID string, data []byte) error {
	if c.credentialSignedOut(providerName, data) {
		return fmt.Errorf("%w (%s)", ErrSignedOutCredential, providerName)
	}
	if len(data) == 0 || len(data) > maxCredentialBytes {
		return errors.New("provideraccounts: a dedicated login must be a non-empty credential within the size limit")
	}
	dir, file, err := c.dedicatedLogin(providerName, accountID)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("provideraccounts: the %s dedicated home %s is not a directory: %v", providerName, accountID, err)
	}
	release, err := c.lockCredentialWrite(providerName, dir)
	if err != nil {
		return err
	}
	defer release()
	if kc, ok := c.keychainFor(providerName); ok {
		return kc.write(dir, false, data)
	}
	if info, err := os.Lstat(file); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("provideraccounts: the %s dedicated login %s must not be a symlink", providerName, accountID)
	}
	return atomicfile.Write(file, data)
}

// RemoveDedicatedCredential deletes the login of providerName's dedicated
// account accountID: its credential file, and on macOS its Keychain item,
// which lives outside the home and is named from the home's configuration
// directory (claudeKeychainIdentity), the directory the provider is started
// with. A Claude login is deleted under the CLI's own credential locks for
// that home, as every write of a Claude credential is. A login that does not
// exist is deleted.
func (c *Credentials) RemoveDedicatedCredential(providerName, accountID string) error {
	dir, file, err := c.dedicatedLogin(providerName, accountID)
	if err != nil {
		return err
	}
	kc, keychain := c.keychainFor(providerName)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		// Nothing in the home to lock or delete; a Keychain item can
		// outlive it.
		if keychain {
			return kc.remove(dir, false)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("provideraccounts: inspect the %s dedicated home %s: %w", providerName, accountID, err)
	}
	release, err := c.lockCredentialWrite(providerName, dir)
	if err != nil {
		return err
	}
	defer release()
	if keychain {
		return kc.remove(dir, false)
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("provideraccounts: remove the %s dedicated login %s: %w", providerName, accountID, err)
	}
	return nil
}

// RemoveDedicatedHome deletes the home of providerName's dedicated account
// accountID, its login first (RemoveDedicatedCredential), and makes the
// removal durable before it returns, so the caller may then clear the record
// of it. A home that does not exist is removed.
func (c *Credentials) RemoveDedicatedHome(providerName, accountID string) (retErr error) {
	if err := c.RemoveDedicatedCredential(providerName, accountID); err != nil {
		return err
	}
	dir, err := c.DedicatedHomeDir(providerName, accountID)
	if err != nil {
		return err
	}
	parent := filepath.Dir(dir)
	root, err := os.OpenRoot(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("provideraccounts: open the %s dedicated homes: %w", providerName, err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("provideraccounts: close the %s dedicated homes: %w", providerName, err))
		}
	}()
	if err := root.RemoveAll(filepath.Base(dir)); err != nil {
		return fmt.Errorf("provideraccounts: remove the %s dedicated home %s: %w", providerName, accountID, err)
	}
	if err := atomicfile.SyncRootDir(root, "."); err != nil {
		return fmt.Errorf("provideraccounts: make the removal of the %s dedicated home %s durable: %w", providerName, accountID, err)
	}
	return nil
}

// ReserveDedicatedHome mints the id of a new dedicated account and persists
// it as reserved, with this data root and the home homeOf names for it,
// before returning; the caller creates the home only after. It is the only
// source of a dedicated account id.
func (s *Store) ReserveDedicatedHome(providerName string, homeOf func(accountID string) (string, error)) (string, error) {
	if _, err := dedicatedProvider(providerName); err != nil {
		return "", err
	}
	accountID := uuid.NewString()
	home, err := homeOf(accountID)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(home) {
		return "", fmt.Errorf("provideraccounts: reserve a %s dedicated home that is not absolute: %q", providerName, home)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	state := cloneProviderState(previous)
	if state.DedicatedReservations == nil {
		state.DedicatedReservations = make(map[string]ReservedSlot)
	}
	state.DedicatedReservations[accountID] = ReservedSlot{Root: s.root, Home: filepath.Clean(home)}
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return "", fmt.Errorf("provideraccounts: reserve a %s dedicated home: %w", providerName, err)
	}
	return accountID, nil
}

// SettleDedicatedReservations settles every dedicated-home reservation this
// data root made, by the rules of SettleReservations: a reservation whose
// record exists, removed or not, is cleared and its home kept; any other has
// its home deleted by remove and is then cleared. homeOf is where an id's
// home is now; a reservation that names another home is not this call's.
// remove must not call back into the store.
func (s *Store) SettleDedicatedReservations(
	providerName string,
	homeOf func(accountID string) (string, error),
	remove func(accountID string) error,
) ([]Settlement, error) {
	book := reservationBook{
		what: "dedicated home",
		held: func(state *ProviderState) map[string]ReservedSlot { return state.DedicatedReservations },
		clear: func(state *ProviderState, accountID string) {
			delete(state.DedicatedReservations, accountID)
			if len(state.DedicatedReservations) == 0 {
				state.DedicatedReservations = nil
			}
		},
		listed: func(state *ProviderState, accountID string) bool {
			return indexOfDedicated(state.Dedicated, accountID) >= 0
		},
		home:   homeOf,
		remove: remove,
	}
	return s.settle(providerName, book, func(string) bool { return true })
}

// AddDedicated saves a dedicated account of providerName whose home the
// caller has written, and clears its reservation. The id must be one this
// data root reserved (ReserveDedicatedHome), so no record names a home that
// was not reserved first. The account names its email, which a session in
// its home checks the login against.
func (s *Store) AddDedicated(providerName string, account DedicatedAccount) (DedicatedAccount, error) {
	if _, err := dedicatedProvider(providerName); err != nil {
		return DedicatedAccount{}, err
	}
	if !safeAccountID.MatchString(account.ID) {
		return DedicatedAccount{}, fmt.Errorf("provideraccounts: invalid dedicated account id %q", account.ID)
	}
	if account.Email == "" {
		return DedicatedAccount{}, fmt.Errorf("provideraccounts: dedicated account %q names no email", account.ID)
	}
	account.RemovedAt = 0
	if account.AddedAt == 0 {
		account.AddedAt = time.Now().UnixMilli()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	if indexOfDedicated(previous.Dedicated, account.ID) >= 0 || indexOfAccount(previous.Accounts, account.ID) >= 0 {
		return DedicatedAccount{}, fmt.Errorf("provideraccounts: %s account %q is already saved", providerName, account.ID)
	}
	if _, ok := previous.DedicatedReservations[account.ID]; !ok {
		return DedicatedAccount{}, fmt.Errorf("provideraccounts: %s dedicated account %q: %w", providerName, account.ID, ErrDedicatedHomeNotReserved)
	}
	state := cloneProviderState(previous)
	state.Dedicated = append(state.Dedicated, account)
	delete(state.DedicatedReservations, account.ID)
	if len(state.DedicatedReservations) == 0 {
		state.DedicatedReservations = nil
	}
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return DedicatedAccount{}, err
	}
	return account, nil
}

// Dedicated returns providerName's dedicated account accountID, removed or
// not.
func (s *Store) Dedicated(providerName, accountID string) (DedicatedAccount, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	accounts := s.state.Providers[providerName].Dedicated
	if i := indexOfDedicated(accounts, accountID); i >= 0 {
		return accounts[i], true
	}
	return DedicatedAccount{}, false
}

// LiveDedicated lists providerName's dedicated accounts that were not
// removed.
func (s *Store) LiveDedicated(providerName string) []DedicatedAccount {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var live []DedicatedAccount
	for _, account := range s.state.Providers[providerName].Dedicated {
		if !account.Removed() {
			live = append(live, account)
		}
	}
	return live
}

// RemovedDedicated lists providerName's removed dedicated accounts whose
// records remain.
func (s *Store) RemovedDedicated(providerName string) []DedicatedAccount {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var removed []DedicatedAccount
	for _, account := range s.state.Providers[providerName].Dedicated {
		if account.Removed() {
			removed = append(removed, account)
		}
	}
	return removed
}

// MarkDedicatedRemoved marks providerName's dedicated account accountID
// removed at now. Marking a removed account again changes nothing.
func (s *Store) MarkDedicatedRemoved(providerName, accountID string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	i := indexOfDedicated(previous.Dedicated, accountID)
	if i < 0 {
		return fmt.Errorf("provideraccounts: %s %q: %w", providerName, accountID, ErrDedicatedAccountMissing)
	}
	if previous.Dedicated[i].Removed() {
		return nil
	}
	state := cloneProviderState(previous)
	state.Dedicated[i].RemovedAt = now.UnixMilli()
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return err
	}
	return nil
}

// DropDedicated forgets providerName's removed dedicated account accountID,
// once the caller has deleted its home. An account that is not marked
// removed is refused, so no record in use is dropped; one already gone is a
// no-op.
func (s *Store) DropDedicated(providerName, accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.state.Providers[providerName]
	i := indexOfDedicated(previous.Dedicated, accountID)
	if i < 0 {
		return nil
	}
	if !previous.Dedicated[i].Removed() {
		return fmt.Errorf("provideraccounts: %s dedicated account %q is in use and was not removed", providerName, accountID)
	}
	state := cloneProviderState(previous)
	state.Dedicated = slices.Delete(state.Dedicated, i, i+1)
	if len(state.Dedicated) == 0 {
		state.Dedicated = nil
	}
	s.state.Providers[providerName] = state
	if err := s.saveLocked(); err != nil {
		restoreProviderState(s.state.Providers, providerName, previous, existed)
		return err
	}
	return nil
}

func indexOfDedicated(accounts []DedicatedAccount, accountID string) int {
	for i := range accounts {
		if accounts[i].ID == accountID {
			return i
		}
	}
	return -1
}
