package app

import (
	"fmt"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccountapp"
	"agent-overflow/internal/providerstatus"
	"agent-overflow/internal/store"
)

// ProviderSessionAccountEvent is the account a live provider process is
// currently using for one thread. It is deliberately separate from the
// provider-global selected account: an active Codex process can keep using the
// old account while the newly selected account waits for its safe reconnect.
type ProviderSessionAccountEvent struct {
	ThreadID   string               `json:"threadId"`
	Provider   string               `json:"provider"`
	AccountID  string               `json:"accountId,omitempty"`
	Account    provider.AccountInfo `json:"account"`
	Generation uint64               `json:"generation,omitempty"`
	Connected  bool                 `json:"connected"`
}

// providerSessionMatchesAccount reports whether a live session is already
// running under the account a new turn would be sent as.
//
// Both fields are load-bearing. The generation moves on every credential write
// (a re-login, a refreshed slot) even when the account id does not, and the
// account id changes without the generation ever going backwards, so either one
// alone admits a session serving the wrong credentials.
func providerSessionMatchesAccount(sess session, selection providerAccountSelection) bool {
	return sess.CredentialGeneration == selection.Generation &&
		sess.CredentialAccountID == selection.AccountID
}

// ensureProviderAccountReadyForSendLocked applies a provider account switch
// at the last safe moment before a new user turn. The caller holds the
// thread-action lock. Auto-switch decides after an outside login is
// reconciled, so it evaluates the reconciled selection. A canonical login
// reconciliation could not attribute refuses the send before anything is
// dispatched.
func (a *App) ensureProviderAccountReadyForSendLocked(thread store.Thread, extraModels ...string) error {
	use, err := a.holdThreadAccount(thread.ProviderRef())
	if err != nil {
		return err
	}
	if use != nil {
		defer use.Release()
		return a.ensureProviderAccountSelectionReadyForSendLocked(thread, use.Selection)
	}
	if err := a.reconcileProviderAccountBeforeSend(thread.Provider); err != nil {
		return fmt.Errorf("check %s account before send: %w", thread.Provider, err)
	}
	a.accountSwitchBeforeSend(thread.ID, thread.Provider, a.threadRunningModel(thread), extraModels...)
	selection := a.captureProviderAccountSelection(thread.Provider)
	return a.ensureProviderAccountSelectionReadyForSendLocked(thread, selection)
}

func (a *App) ensureProviderAccountSelectionReadyForSendLocked(
	thread store.Thread,
	selection providerAccountSelection,
) error {
	generation := selection.Generation
	sess, ok := a.sessionManager().get(thread.ID)
	if !ok || providerSessionMatchesAccount(sess, selection) {
		return nil
	}

	switch thread.Provider {
	case string(provider.Claude):
		// Claude re-reads the shared native credential store. This is the same
		// behavior as completing /login in another Claude process, so no
		// process interruption is needed.
		a.sessionManager().updateCredentials(
			thread.ID,
			sess.Token,
			generation,
			selection.AccountID,
			selection.Account,
		)
		a.emitProviderSessionAccount(thread.ID)
		return nil
	case string(provider.Codex), string(provider.Agy):
		label := "Codex"
		if thread.Provider == string(provider.Agy) {
			label = "Antigravity"
		}
		// The checks below read triage, which trails the wire by the events
		// still queued for it: a whole turn that started a command can be
		// waiting there. Handle what was read before deciding.
		if err := a.providerEvents.drain(thread.ID); err != nil {
			return fmt.Errorf("switch %s account for this thread: its provider events are still being handled: %w", label, err)
		}
		// The session's own counter follows the wire, so it leads triage
		// for a turn that is ending and trails it for one that is starting.
		if (sess.Liveness != nil && sess.Liveness.ActiveTurns.Load() > 0) ||
			(a.triageRouter() != nil && a.triageRouter().HasInFlightTurnOrRound(thread.ID)) {
			return fmt.Errorf("%s account switch is pending for this thread until its active turn finishes", label)
		}
		running, err := a.hasRunningBackgroundTasks(thread.ID)
		if err != nil {
			return fmt.Errorf("check %s background work before account switch: %w", label, err)
		}
		if running {
			return fmt.Errorf("%s account switch is pending for this thread until its background work finishes", label)
		}
		if err := a.reconnectSessionPreservingQueueLocked(a.lifeCtx(), thread.ID); err != nil {
			return fmt.Errorf("switch %s account for this thread: %w", label, err)
		}
		current, exists := a.sessionManager().get(thread.ID)
		if !exists || !providerSessionMatchesAccount(current, selection) {
			return fmt.Errorf("%s account did not switch for this thread; retry after its reconnect finishes", label)
		}
		return nil
	default:
		return nil
	}
}

// applyProviderAccountSelectionToSessions projects a successful provider-wide
// account activation onto live sessions whose credential behavior changes
// immediately. Claude rereads the canonical native store without a process
// restart; Codex app-servers intentionally retain their cached account until
// the safe reconnect-on-send gate.
func (a *App) applyProviderAccountSelectionToSessions(
	providerName string,
	generation uint64,
	accountID string,
) {
	if providerName == string(provider.Codex) {
		a.drainCodexConnections()
		return
	}
	if providerName == string(provider.Agy) {
		a.drainAgyConnections()
		return
	}
	if providerName != string(provider.Claude) {
		return
	}
	var accountInfo provider.AccountInfo
	if accountID != "" && a.providerAccounts != nil {
		if account, ok := a.providerAccounts.Get(providerName, accountID, time.Now()); ok {
			accountInfo = providerAccountInfo(account)
		}
	}
	for _, threadID := range a.sessionManager().updateProviderCredentials(
		providerName,
		generation,
		accountID,
		accountInfo,
	) {
		if accountID == "" {
			a.emitProviderSessionDisconnected(threadID, providerName)
		} else {
			a.emitProviderSessionAccount(threadID)
		}
	}
}

// lockProviderAccountForSendLocked returns a session whose credential
// generation matches a provider selection held stable by a read lock. The
// caller must invoke the returned unlock immediately after the provider write.
// Account switches take the write side of the same mutex, so a turn can be
// unambiguously ordered before or after a settings-side switch.
func (a *App) lockProviderAccountForSendLocked(thread store.Thread, extraModels ...string) (session, func(), error) {
	for {
		if err := a.ensureProviderAccountReadyForSendLocked(thread, extraModels...); err != nil {
			return session{}, nil, err
		}

		use, err := a.holdThreadAccount(thread.ProviderRef())
		if err != nil {
			return session{}, nil, err
		}
		var lease *provideraccountapp.SelectionLease
		if use != nil {
			lease = provideraccountapp.NewSelectionLease(use.Selection, use.Release)
		} else {
			lease = a.providerAccountSelectionLease(thread.Provider)
		}
		sess, ok := a.sessionManager().get(thread.ID)
		if !ok {
			lease.Release()
			return session{}, nil, fmt.Errorf("no active session for thread %s", thread.ID)
		}
		if providerSessionMatchesAccount(sess, lease.Selection) {
			return sess, lease.Release, nil
		}
		// A switch landed between the readiness check and the read lock.
		// Release and retry so the switch is applied before dispatch.
		lease.Release()
	}
}

func (a *App) providerSessionAccount(threadID string) *ProviderSessionAccountEvent {
	projection, ok := a.providerLifecycleService().SessionAccount(threadID)
	if !ok {
		return nil
	}
	return &ProviderSessionAccountEvent{
		ThreadID: projection.ThreadID, Provider: projection.Provider,
		AccountID: projection.AccountID, Account: projection.Account,
		Generation: projection.Generation, Connected: true,
	}
}

func (a *App) emitProviderSessionAccount(threadID string) {
	if event := a.providerSessionAccount(threadID); event != nil {
		a.emit(providerSessionAccountChannel.With(*event))
	}
}

func (a *App) emitProviderSessionDisconnected(threadID, providerName string) {
	a.providerBinaries.forgetStale(threadID)
	a.promptStale.ended(a, threadID, providerstatus.KindPromptStale)
	a.contextPending.ended(a, threadID, providerstatus.KindContextPending)
	a.emit(providerSessionAccountChannel.With(ProviderSessionAccountEvent{
		ThreadID:  threadID,
		Provider:  providerName,
		Connected: false,
	}))
}
