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

// sessionThreadHome is the home a session of thread starts in: the
// thread's home (threadHomeFor), with use, a use of a bound thread's
// dedicated account held until release, so a change of the account's login
// waits for the session to be registered and then finds it; use is nil for
// a thread in the pool. A Claude session's process keeps the account held
// until it exits (holdAccountUntilExit). held is a use the
// caller already holds for the thread's account (a checkout's restart); it
// is taken as it is and never released here.
func (a *App) sessionThreadHome(thread store.ThreadProviderRef, held *provideraccountapp.DedicatedUse) (home provider.Home, use *provideraccountapp.DedicatedUse, release func(), err error) {
	accountID, err := a.threadAccountID(thread)
	if err != nil {
		return provider.Home{}, nil, nil, err
	}
	if accountID == "" {
		home, err := a.threadHomeFor(thread, "")
		return home, nil, func() {}, err
	}
	if held != nil && held.Provider == thread.Provider() && held.AccountID == accountID {
		return held.Home, held, func() {}, nil
	}
	use, err = a.useThreadAccount(thread, accountID)
	if err != nil {
		return provider.Home{}, nil, nil, err
	}
	return use.Home, use, use.Release, nil
}

// holdThreadAccount is a use of the dedicated account thread is bound to,
// for work that must finish on the login it started on; nil for a thread in
// the pool.
func (a *App) holdThreadAccount(thread store.ThreadProviderRef) (*provideraccountapp.DedicatedUse, error) {
	accountID, err := a.threadAccountID(thread)
	if err != nil || accountID == "" {
		return nil, err
	}
	return a.useThreadAccount(thread, accountID)
}

// useThreadAccount is a use of accountID, the dedicated account thread is
// bound to, refused with the reason while the account is changing or when
// it gives no home.
func (a *App) useThreadAccount(thread store.ThreadProviderRef, accountID string) (*provideraccountapp.DedicatedUse, error) {
	use, err := a.providerAccounts.UseDedicatedHome(thread.Provider(), accountID)
	if err != nil {
		return nil, fmt.Errorf("thread %s is bound to %s account %s, %s: %w",
			thread.ID(), thread.Provider(), accountID, dedicatedRefusal(err), err)
	}
	return use, nil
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
	case errors.Is(err, provideraccountapp.ErrDedicatedAccountRemoving):
		return "which is being removed"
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

// removeDedicatedAccount removes providerName's dedicated account accountID
// and returns the threads whose sessions it ended, a running turn included
// (provideraccountapp's RemoveDedicatedAccount). It is refused while
// dedicated accounts are off.
func (a *App) removeDedicatedAccount(ctx context.Context, providerName, accountID string) ([]string, error) {
	if !a.dedicatedAccounts() {
		return nil, errDedicatedAccountsOff
	}
	return a.providerAccounts.RemoveDedicatedAccount(ctx, providerName, accountID, provideraccountapp.DedicatedRemovalPorts{
		EndSessions: func(context.Context) ([]string, error) { return a.endDedicatedSessions(providerName, accountID) },
		Named:       func() (bool, error) { return a.store.AccountNamedByThreads(accountID) },
	})
}

func dedicatedConnectionPrefix(providerName, accountID string) string {
	return providerName + "-dedicated|" + accountID + "|"
}

// endDedicatedSessions ends the session of every thread bound to
// providerName's dedicated account accountID, each under its thread's lock,
// and returns those threads. A removal calls it while it holds the account,
// so none of them is starting. Nobody asked the thread to stop, so its
// queued and unconfirmed messages go back to its composer, as on any stop
// nobody asked for.
func (a *App) endDedicatedSessions(providerName, accountID string) ([]string, error) {
	var ended []string
	var errs []error
	for _, threadID := range a.sessionManager().threadIDsForProviderOrStarting(providerName) {
		_, bound, err := a.store.ThreadAccount(threadID)
		if errors.Is(err, store.ErrThreadGone) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if bound != accountID {
			continue
		}
		if err := a.stopSessionUnasked(threadID); err != nil {
			errs = append(errs, fmt.Errorf("end the session of thread %s: %w", threadID, err))
			continue
		}
		ended = append(ended, threadID)
	}
	if a.sessionRuntime != nil {
		a.sessionRuntime.Connections().DrainPrefix(dedicatedConnectionPrefix(providerName, accountID))
	}
	return ended, errors.Join(errs...)
}

// holdAccountUntilExit ends sess's hold on its dedicated account, release,
// once its provider process has exited, however it ended and whoever
// closed it: its output closing is not the end of the process.
func (a *App) holdAccountUntilExit(sess session, release func()) {
	a.holdConnectionUntilExit(sess.ProviderSession().Connection(), release)
}

func (a *App) holdConnectionUntilExit(conn provider.Connection, release func()) {
	if conn == nil {
		// A session with no process holds nothing.
		release()
		return
	}
	exited := conn.Exited()
	if !a.sessionAccountHolds.Go(func() {
		<-exited
		release()
	}) {
		// Shutdown has closed every session and joined the holds.
		release()
	}
}
