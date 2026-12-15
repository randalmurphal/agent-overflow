package provideraccountapp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
)

// Dedicated accounts (provideraccounts/dedicated.go): a login only the
// threads bound to it use, in its own home.
//
// One lock per provider (dedicatedMutex) orders every change of which
// threads a dedicated account has and whether its home exists: binding a
// thread, removing an account, and settling homes at boot. Under it a
// removal sees every bind that landed before it, and a bind sees every
// removal, so no thread is bound to an account whose home is deleted.
//
// Lock order: the caller's thread locks, then BeginWork, then the dedicated
// lock, then the metadata store's lock and the SQLite writer, which the
// caller's callbacks take. The dedicated lock is never held with the
// reconcile lock or Manager.mu, and nothing under it takes a thread lock.

// ErrDedicatedAccountRemoved refuses a dedicated account that was removed.
var ErrDedicatedAccountRemoved = errors.New("this dedicated account was removed")

// ErrDedicatedAccountMissing refuses a dedicated account id the metadata
// store has no record of.
var ErrDedicatedAccountMissing = provideraccounts.ErrDedicatedAccountMissing

// dedicatedMutex is providerName's dedicated lock, a one-slot channel.
func (m *Manager) dedicatedMutex(providerName string) chan struct{} {
	m.dedicatedLocksMu.Lock()
	defer m.dedicatedLocksMu.Unlock()
	if m.dedicatedLocks == nil {
		m.dedicatedLocks = make(map[string]chan struct{}, len(ManagedAccountProviders))
	}
	lock, ok := m.dedicatedLocks[providerName]
	if !ok {
		lock = make(chan struct{}, 1)
		m.dedicatedLocks[providerName] = lock
	}
	return lock
}

// lockDedicated begins work and takes providerName's dedicated lock, or
// returns ctx's error. The release ends both.
func (m *Manager) lockDedicated(ctx context.Context, providerName string) (func(), error) {
	if !provider.CapabilitiesForProvider(providerName).DedicatedAccounts {
		return nil, fmt.Errorf("%s: %w", providerName, provideraccounts.ErrNoDedicatedAccounts)
	}
	if !m.available() {
		return nil, errors.New("provider account storage is unavailable")
	}
	endWork, err := m.beginWork(ctx)
	if err != nil {
		return nil, err
	}
	lock := m.dedicatedMutex(providerName)
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		endWork()
		return nil, ctx.Err()
	}
	return func() {
		<-lock
		endWork()
	}, nil
}

// liveDedicated is providerName's dedicated account accountID, refused when
// it does not exist or was removed.
func (m *Manager) liveDedicated(providerName, accountID string) (provideraccounts.DedicatedAccount, error) {
	account, ok := m.store.Dedicated(providerName, accountID)
	if !ok {
		return provideraccounts.DedicatedAccount{}, fmt.Errorf("%s dedicated account %s: %w", providerName, accountID, ErrDedicatedAccountMissing)
	}
	if account.Removed() {
		return provideraccounts.DedicatedAccount{}, fmt.Errorf("%s dedicated account %s: %w", providerName, accountID, ErrDedicatedAccountRemoved)
	}
	return account, nil
}

// DedicatedHome is the home a thread bound to providerName's dedicated
// account accountID runs in. An account that does not exist or was removed
// is refused; nothing falls back to the pool. It takes no lock: a home is
// deleted only when no thread names its account, and the asking thread
// does.
func (m *Manager) DedicatedHome(providerName, accountID string) (provider.Home, error) {
	if !provider.CapabilitiesForProvider(providerName).DedicatedAccounts {
		return provider.Home{}, fmt.Errorf("%s: %w", providerName, provideraccounts.ErrNoDedicatedAccounts)
	}
	if !m.available() {
		return provider.Home{}, errors.New("provider account storage is unavailable")
	}
	if _, err := m.liveDedicated(providerName, accountID); err != nil {
		return provider.Home{}, err
	}
	return m.credentials.DedicatedHome(providerName, accountID)
}

// RetainedDedicatedHome is the home of providerName's dedicated account
// accountID, removed or not, for writing a thread's history only: a transfer
// that installs a returning thread whose account was removed after its plan
// was made. A removed account's home stays while a thread names it, and the
// thread being installed does. Nothing starts a session in it: DedicatedHome
// refuses a removed account.
func (m *Manager) RetainedDedicatedHome(providerName, accountID string) (provider.Home, error) {
	if !provider.CapabilitiesForProvider(providerName).DedicatedAccounts {
		return provider.Home{}, fmt.Errorf("%s: %w", providerName, provideraccounts.ErrNoDedicatedAccounts)
	}
	if !m.available() {
		return provider.Home{}, errors.New("provider account storage is unavailable")
	}
	if _, ok := m.store.Dedicated(providerName, accountID); !ok {
		return provider.Home{}, fmt.Errorf("%s dedicated account %s: %w", providerName, accountID, ErrDedicatedAccountMissing)
	}
	return m.credentials.DedicatedHome(providerName, accountID)
}

// BindThreadAccount runs bind, the caller's write of a thread's binding to
// providerName's dedicated account accountID, or of its return to the pool
// when accountID is empty, under the dedicated lock. A dedicated account is
// checked first: it must exist and not be removed. The one path that sets a
// thread's account.
func (m *Manager) BindThreadAccount(ctx context.Context, providerName, accountID string, bind func() error) error {
	unlock, err := m.lockDedicated(ctx, providerName)
	if err != nil {
		return err
	}
	defer unlock()
	if accountID != "" {
		if _, err := m.liveDedicated(providerName, accountID); err != nil {
			return err
		}
	}
	return bind()
}

// RemoveDedicatedAccount removes providerName's dedicated account accountID.
// The record is marked removed first; when named reports that no thread
// names the account, its home is deleted and the record dropped. Otherwise
// the record stays, marked removed, so the threads that name it say why
// they refuse, and a later boot settle deletes the home once none does.
func (m *Manager) RemoveDedicatedAccount(ctx context.Context, providerName, accountID string, named func() (bool, error)) error {
	unlock, err := m.lockDedicated(ctx, providerName)
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.store.MarkDedicatedRemoved(providerName, accountID, time.Now()); err != nil {
		return err
	}
	m.audit("marked %s dedicated account %s removed", providerName, accountID)
	return m.dropUnnamedDedicated(providerName, accountID, named)
}

// dropUnnamedDedicated deletes the home of a removed account no thread
// names and drops its record. The caller holds the dedicated lock.
func (m *Manager) dropUnnamedDedicated(providerName, accountID string, named func() (bool, error)) error {
	inUse, err := named()
	if err != nil {
		return fmt.Errorf("check which threads name %s dedicated account %s: %w", providerName, accountID, err)
	}
	if inUse {
		return nil
	}
	// A power failure can lose the commit that left the account unnamed (a
	// thread delete or rebind) after this deletion is durable, leaving a
	// thread that names an account with no record and no home; such a thread
	// is refused a start with the reason, can be deleted or rebound, and does
	// not stop the boot (the LostAccount tests in app_dedicated_accounts_test.go).
	if err := m.credentials.RemoveDedicatedHome(providerName, accountID); err != nil {
		return err
	}
	if err := m.store.DropDedicated(providerName, accountID); err != nil {
		return err
	}
	m.audit("deleted the home of removed %s dedicated account %s: no thread names it", providerName, accountID)
	return nil
}

// SettleDedicatedHomes settles, for each provider with dedicated accounts,
// the dedicated homes this data root reserved and never saved, and deletes
// the home of each removed account that named reports no thread names. Every
// provider is settled whatever another reports; the error joins every
// failure.
func (m *Manager) SettleDedicatedHomes(ctx context.Context, named func(providerName, accountID string) (bool, error)) error {
	var errs []error
	for _, providerName := range ManagedAccountProviders {
		if !provider.CapabilitiesForProvider(providerName).DedicatedAccounts {
			continue
		}
		if err := m.settleDedicatedHomes(ctx, providerName, named); err != nil {
			errs = append(errs, fmt.Errorf("settle the %s dedicated homes: %w", providerName, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) settleDedicatedHomes(ctx context.Context, providerName string, named func(providerName, accountID string) (bool, error)) error {
	unlock, err := m.lockDedicated(ctx, providerName)
	if err != nil {
		return err
	}
	defer unlock()
	homeOf := func(accountID string) (string, error) { return m.credentials.DedicatedHomeDir(providerName, accountID) }
	remove := func(accountID string) error { return m.credentials.RemoveDedicatedHome(providerName, accountID) }
	settlements, err := m.store.SettleDedicatedReservations(providerName, homeOf, remove)
	for _, settlement := range settlements {
		m.audit("settled %s dedicated home reservation %s: %s (cleared %t)", providerName, settlement.AccountID, settlement.Outcome, settlement.Cleared)
	}
	errs := []error{err}
	for _, account := range m.store.RemovedDedicated(providerName) {
		errs = append(errs, m.dropUnnamedDedicated(providerName, account.ID, func() (bool, error) {
			return named(providerName, account.ID)
		}))
	}
	return errors.Join(errs...)
}
