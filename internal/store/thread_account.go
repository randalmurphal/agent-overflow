package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// A thread's dedicated account (threads.account_id) is the provider account
// it runs on outside the account pool; empty is the pool (Main pool). It is
// chosen while the thread is an unstarted draft and fixed once it starts, and
// it belongs to the thread's provider: v189's trigger refuses any statement
// that changes the provider of a bound row. BindThreadAccount is the one
// writer that changes it on an existing row. A fork is created with its
// source's (CreatePointerFork): the native history it continues lies in
// that account's home. No whole-row write and no other copy of a thread
// (creation, holder, import, transfer) carries it.

// dedicatedAccountProviders are the providers whose threads can take a
// dedicated account: provider.Capabilities.DedicatedAccounts, written out
// because this package stays provider-free.
// TestDedicatedAccountProvidersMatchProvider keeps the copy from drifting.
var dedicatedAccountProviders = map[string]bool{"claude": true, "codex": true}

var (
	// ErrThreadAccountLocked refuses a change of the account of a thread
	// that has started: it has history, a provider session reference, or
	// fork wiring.
	ErrThreadAccountLocked = errors.New("store: the thread has started, so its account cannot change")
	// ErrThreadAccountProvider refuses a dedicated account for a thread of a
	// provider whose threads cannot take one.
	ErrThreadAccountProvider = errors.New("store: this provider's threads cannot take a dedicated account")
	// ErrThreadAccountBound refuses a change of provider of a thread bound
	// to a dedicated account: the account is the provider's.
	ErrThreadAccountBound = errors.New("store: the thread is bound to a dedicated account, so its provider cannot change")
	// ErrThreadProviderChanged refuses a binding whose thread no longer runs
	// on the provider it was read with.
	ErrThreadProviderChanged = errors.New("store: the thread's provider changed")
	// ErrThreadAccountStaysHere refuses sending a thread bound to a
	// dedicated account to another computer: the account and the home its
	// conversation runs in stay on this one.
	ErrThreadAccountStaysHere = errors.New("This conversation runs on a dedicated account, which stays on this computer, so it cannot be sent to another computer.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
)

// BindThreadAccount sets the dedicated account of thread, or returns it to
// the account pool with an empty accountID, and reports whether the row
// changed. It is refused while a delete claims the thread, for a provider
// whose threads cannot take one (ErrThreadAccountProvider), once the thread
// has started (ErrThreadAccountLocked), when the thread no longer runs on
// thread's provider (ErrThreadProviderChanged), and while a transfer holds
// the thread or after this computer moved it away (ThreadTransferError), as
// every other door refuses it. The caller decides that accountID is a
// dedicated account of that provider.
func (s *Store) BindThreadAccount(thread ThreadProviderRef, accountID string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("store: begin binding the account of thread %s: %w", thread.ID(), err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkThreadNotDeleting(tx, thread.ID()); err != nil {
		return false, err
	}
	if err := checkThreadTransferAccess(tx, thread.ID()); err != nil {
		return false, err
	}
	var providerName string
	var started bool
	err = tx.QueryRow(`SELECT provider, EXISTS(SELECT 1 FROM timeline_items WHERE thread_id = threads.id LIMIT 1)
		  OR COALESCE(session_ref, '') <> '' OR COALESCE(pending_fork_session_ref, '') <> ''
		  OR fork_source_thread_id <> '' OR fork_preparing <> 0
		  FROM threads WHERE id = ?`, thread.ID()).Scan(&providerName, &started)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, ErrThreadGone
	case err != nil:
		return false, fmt.Errorf("store: read thread %s to bind its account: %w", thread.ID(), err)
	case providerName != thread.Provider():
		return false, fmt.Errorf("%w: thread %s runs on %s, not %s", ErrThreadProviderChanged, thread.ID(), providerName, thread.Provider())
	case accountID != "" && !dedicatedAccountProviders[providerName]:
		return false, fmt.Errorf("thread %s runs on %s: %w", thread.ID(), providerName, ErrThreadAccountProvider)
	case started:
		return false, fmt.Errorf("thread %s: %w", thread.ID(), ErrThreadAccountLocked)
	}
	result, err := tx.Exec(`UPDATE threads SET account_id = ?2 WHERE id = ?1 AND account_id IS NOT ?2`, thread.ID(), accountID)
	if err != nil {
		return false, fmt.Errorf("store: bind the account of thread %s: %w", thread.ID(), err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: bind the account of thread %s: rows affected: %w", thread.ID(), err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store: commit the account of thread %s: %w", thread.ID(), err)
	}
	return rows != 0, nil
}

// ThreadAccount reads a thread's provider, as its reference, and its
// dedicated account id, empty for the account pool. A thread that does not
// exist is ErrThreadGone.
func (s *Store) ThreadAccount(threadID string) (ThreadProviderRef, string, error) {
	var providerName, accountID string
	err := s.reader().QueryRow(`SELECT provider, account_id FROM threads WHERE id = ?`, threadID).Scan(&providerName, &accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return ThreadProviderRef{}, "", fmt.Errorf("store: read the account of thread %s: %w", threadID, ErrThreadGone)
	}
	if err != nil {
		return ThreadProviderRef{}, "", fmt.Errorf("store: read the account of thread %s: %w", threadID, err)
	}
	return ThreadProviderRef{id: threadID, provider: providerName}, accountID, nil
}

// AccountNamedByThreads reports whether any thread, archived or a holder
// included and whatever its provider, names the dedicated account
// accountID. An empty accountID names no account.
func (s *Store) AccountNamedByThreads(accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	var named bool
	err := s.reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM threads
		 WHERE account_id = ? AND account_id <> '' LIMIT 1)`, accountID).Scan(&named)
	if err != nil {
		return false, fmt.Errorf("store: find the threads of account %s: %w", accountID, err)
	}
	return named, nil
}
