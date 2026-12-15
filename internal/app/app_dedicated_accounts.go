package app

import (
	"context"
	"errors"
	"fmt"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccountapp"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/store"
)

// Dedicated accounts: a thread bound to one runs on that login in its own
// home, outside the account pool (provideraccounts/dedicated.go). They are
// off: App.dedicatedAccountsOn is set by no production code, and
// dedicatedAccounts is its only reader
// (TestDedicatedAccountsAreOffOutsideTests). While they are off every
// thread runs in the canonical home and nothing binds one.

// errDedicatedAccountsOff refuses a binding while dedicated accounts are off.
var errDedicatedAccountsOff = errors.New("dedicated accounts are not available")

// dedicatedAccounts reports whether dedicated accounts are on: the only
// reader of dedicatedAccountsOn.
func (a *App) dedicatedAccounts() bool {
	return a.dedicatedAccountsOn
}

// threadAccountID is the dedicated account thread runs on: empty for the
// pool, and for every thread while dedicated accounts are off, which reads
// nothing. A thread that no longer runs on thread's provider is refused.
func (a *App) threadAccountID(thread store.ThreadProviderRef) (string, error) {
	if !a.dedicatedAccounts() {
		return "", nil
	}
	row, accountID, err := a.store.ThreadAccount(thread.ID())
	if err != nil {
		return "", fmt.Errorf("resolve the account of thread %s: %w", thread.ID(), err)
	}
	if accountID != "" && row.Provider() != thread.Provider() {
		return "", fmt.Errorf("resolve the account of thread %s: %w: it runs on %s, not %s",
			thread.ID(), store.ErrThreadProviderChanged, row.Provider(), thread.Provider())
	}
	return accountID, nil
}

// dedicatedThreadHome is the home of accountID, the dedicated account
// thread runs on. An account that was removed, or is not a dedicated
// account of the thread's provider, is refused with the reason; nothing
// falls back to the pool.
func (a *App) dedicatedThreadHome(thread store.ThreadProviderRef, accountID string) (provider.Home, error) {
	home, err := a.providerAccounts.DedicatedHome(thread.Provider(), accountID)
	if err != nil {
		return provider.Home{}, fmt.Errorf("thread %s is bound to %s account %s, %s: %w",
			thread.ID(), thread.Provider(), accountID, dedicatedRefusal(err), err)
	}
	return home, nil
}

// transferHistoryHome is the home a transfer installs thread's history into
// on accountID: the canonical home for the pool, or its dedicated account's
// home, retained while the thread names it even after the account was
// removed (RetainedDedicatedHome), so a move whose account was removed after
// its plan still lands. A session on the thread still refuses a removed
// account (dedicatedThreadHome).
func (a *App) transferHistoryHome(thread store.ThreadProviderRef, accountID string) (provider.Home, error) {
	if accountID == "" {
		return a.threadHomeFor(thread, "")
	}
	home, err := a.providerAccounts.RetainedDedicatedHome(thread.Provider(), accountID)
	if err != nil {
		return provider.Home{}, fmt.Errorf("thread %s is bound to %s account %s, %s: %w",
			thread.ID(), thread.Provider(), accountID, dedicatedRefusal(err), err)
	}
	return home, nil
}

// transferAccountChoice is the account a transfer's target runs on here: a
// returning target keeps its own binding, and a new one starts in the pool.
// The plan records it, and activation refuses a target whose account
// changed since.
func (a *App) transferAccountChoice(target store.Thread) (string, error) {
	accountID, err := a.threadAccountID(target.ProviderRef())
	if errors.Is(err, store.ErrThreadGone) {
		return "", nil
	}
	return accountID, err
}

// dedicatedRefusal says why a bound thread's account gives no home.
func dedicatedRefusal(err error) string {
	switch {
	case errors.Is(err, provideraccountapp.ErrDedicatedAccountRemoved):
		return "which was removed"
	case errors.Is(err, provideraccountapp.ErrDedicatedAccountMissing):
		return "which is not a dedicated account of this provider"
	case errors.Is(err, provideraccounts.ErrNoDedicatedAccounts):
		return "but this provider's threads cannot take a dedicated account"
	default:
		return "whose home cannot be resolved"
	}
}

// checkTransferAccount refuses activating plan when its target's account
// here is no longer the one the plan was prepared on.
func (a *App) checkTransferAccount(plan transferInstallPlan) error {
	accountID, err := a.transferAccountChoice(plan.Thread)
	if err != nil {
		return err
	}
	if accountID != plan.AccountID {
		return errors.New("The destination conversation's account changed while it was transferring.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	return nil
}

// errThreadAccountChanging is what a session start that joins a binding's
// hold of the thread's start slot gets.
var errThreadAccountChanging = errors.New("the thread's account is changing; try again")

// bindThreadAccount binds threadID, an unstarted draft, to accountID, a
// dedicated account of its provider, or returns it to the pool when
// accountID is empty. It is refused while dedicated accounts are off. It
// holds the thread's session start slot, so no session starts while it
// decides, and a session live or starting refuses it. Lock order: the
// thread's action lock, then the start slot, then the provider's dedicated
// lock (provideraccountapp/dedicated.go), then the store's writer.
func (a *App) bindThreadAccount(ctx context.Context, threadID, accountID string) error {
	if !a.dedicatedAccounts() {
		return errDedicatedAccountsOff
	}
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	start, leader := a.sessionManager().beginStart(threadID)
	if !leader {
		return fmt.Errorf("thread %s has a provider session starting: %w", threadID, store.ErrThreadAccountLocked)
	}
	start.Err = errThreadAccountChanging
	defer a.sessionManager().finishStart(threadID, start)
	if _, live := a.sessionManager().get(threadID); live {
		return fmt.Errorf("thread %s has a provider session: %w", threadID, store.ErrThreadAccountLocked)
	}
	thread, _, err := a.store.ThreadAccount(threadID)
	if err != nil {
		return err
	}
	return a.providerAccounts.BindThreadAccount(ctx, thread.Provider(), accountID, func() error {
		_, err := a.store.BindThreadAccount(thread, accountID)
		return err
	})
}

// settleDedicatedHomes is the boot step that deletes the dedicated homes
// this data root reserved and never saved, and the homes of removed
// dedicated accounts no thread names, archived threads and the history
// holders of deleted ones included.
func (a *App) settleDedicatedHomes() error {
	return a.providerAccounts.SettleDedicatedHomes(a.lifeCtx(), func(_, accountID string) (bool, error) {
		return a.store.AccountNamedByThreads(accountID)
	})
}
