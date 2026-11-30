package provideraccountapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provideraccounts"
)

// RefreshProviderAccountUsage probes one saved account without changing the
// provider-wide selection.
//
// An inactive Codex or Antigravity account is probed from a short-lived home
// seeded with only its credential; a Codex rotation reaches the canonical home
// only after selection and fingerprint validation. The selected Antigravity
// account runs `agy -p /usage --output-format json` in the canonical home so
// both Keychain and file-store logins work natively. Claude never uses a
// temporary home here: the selected account is probed in the canonical home
// (the only place its single-use rotation may happen, see
// probeSelectedClaudeRateLimits) and an inactive one is read over HTTP without
// refreshing at all (see probeInactiveClaudeRateLimits).
//
// This manual path deliberately bypasses the usage gate's cooldown — a user
// demand should not silently coalesce away. Server-imposed 429 backoffs are
// enforced inside refreshProviderAccountUsage, scoped to the one account that
// earned them: the throttle is per-bearer, so another account's card must stay
// refreshable while the selected account waits one out.
func (m *Manager) RefreshProviderAccountUsage(providerName, accountID string) error {
	return m.refreshProviderAccountUsage(m.context(), providerName, accountID)
}

// RefreshProviderAccountUsageContext is the periodic-poll adapter; Manager
// still owns the credential transaction while root owns cadence/cancellation.
func (m *Manager) RefreshProviderAccountUsageContext(ctx context.Context, providerName, accountID string) error {
	return m.refreshProviderAccountUsage(ctx, providerName, accountID)
}

func (m *Manager) refreshProviderAccountUsage(ctx context.Context, providerName, accountID string) error {
	return m.usageTransaction(ctx, providerName, accountID, nil)
}

// usageTransaction reads one account's usage and commits what the reading
// brought: a rotated credential, the observed identity, the snapshot and the
// usage resets. With spend, it first spends one of the account's resets
// (usage_resets.go), so the reading describes the account after the spend.
func (m *Manager) usageTransaction(
	ctx context.Context,
	providerName,
	accountID string,
	spend *resetSpendRequest,
) (retErr error) {
	if err := ValidateProvider(providerName); err != nil {
		return err
	}
	// Refuse up front while this account's 429 backoff holds — retrying into
	// one only extends the penalty. The outcome of the probe (and only the
	// probe: a request has to have been sent for its result to say anything
	// about the throttle) is recorded on the way out so every later caller,
	// manual or automatic, is held the same way.
	backoffHold := func() error {
		if m.deps.Backoff != nil {
			if remaining := m.deps.Backoff.Remaining(providerName, accountID); remaining > 0 {
				return fmt.Errorf(
					"the usage endpoint rate limited this account; try again in %s",
					remaining.Round(time.Second),
				)
			}
		}
		return nil
	}
	if err := backoffHold(); err != nil {
		return err
	}
	if m.store == nil || m.credentials == nil {
		return errors.New("provider account storage is unavailable")
	}
	endWork, admitErr := m.beginWork(ctx)
	if admitErr != nil {
		return admitErr
	}
	defer endWork()
	refreshMu := m.reconcileMutex(providerName)
	if err := m.lockForUsage(ctx, refreshMu, providerName, accountID, spend); err != nil {
		return err
	}
	defer refreshMu.Unlock()
	// Re-checked now that this call holds the mutex: the manual path and the
	// automatic poll gate independently, so both can pass the pre-lock check,
	// serialize here, and the second would otherwise send a request straight
	// into the hold the first just earned.
	if err := backoffHold(); err != nil {
		return err
	}

	// The selected probe starts from the canonical credential, which another
	// store's boot sweep can leave on a seed whose rotation it recovered
	// into the slot. Promoting the slot first keeps the probe off a consumed
	// token. The reconcile mutex keeps the selection fixed from here on.
	if err := m.promoteActiveSlot(providerName); err != nil {
		return err
	}

	// Nothing runs here once a spend's record could exist.
	start, moved, err := m.reconciledUsageStart(ctx, providerName, accountID)
	if err != nil {
		return err
	}
	if spend != nil && moved {
		return m.resetSelectionMovedError(providerName, spend)
	}
	account, isSelected, generation, selection := start.account, start.isSelected, start.generation, start.selection
	credential, slotAtStart := start.credential, start.slotAtStart

	// The card shows an unsettled spend, so every write to it, and every
	// change of the list, republishes the listing once on the way out.
	var listingChanged bool
	defer func() {
		if listingChanged {
			m.emitProviderAccountListingChanged(providerName)
		}
	}()
	if spend != nil {
		// Refused here, before Codex starts, when it could not be admitted;
		// admitResetSpend asks the same store rule again before the write.
		if err := m.checkResetSpend(providerName, accountID, spend); err != nil {
			return err
		}
	}

	refresh := providerUsageRefresh{
		providerName: providerName,
		accountID:    accountID,
		generation:   generation,
		isSelected:   isSelected,
		probed:       credential,
		slotAtStart:  slotAtStart,
	}

	var (
		snapshot provider.RateLimitsSnapshot
		probeErr error
		probeRan bool
		// credits is the resets a Codex reading named; nil when it named
		// none. creditsRead reports that the rate-limit answer arrived.
		credits     *codex.ResetCredits
		creditsRead bool
	)
	// The ledger hears about the probe's own outcome, nothing else: a success
	// proves the throttle lifted even if the bookkeeping after it fails, and
	// an operation that never probed (a backoff refusal, an unreadable
	// credential) proved nothing in either direction.
	defer func() {
		if probeRan {
			if m.deps.Backoff != nil {
				m.deps.Backoff.Note(providerName, accountID, probeErr)
			}
		}
	}()
	// Codex always probes from a temporary home (its app-server has to run
	// to answer, and its rotation is captured out of that home below). An
	// inactive Antigravity account also runs `agy -p /usage` in a temporary
	// home seeded with its saved credential so it never touches the canonical
	// store; the selected Antigravity account runs on the canonical home so
	// Keychain and file-store logins both work natively.
	var ephemeral *provideraccounts.EphemeralHome
	if providerName == string(provider.Codex) || (providerName == string(provider.Agy) && !isSelected) {
		ephemeral, err = m.credentials.NewEphemeralHomeWithCredential(
			providerName,
			credential.Bytes(),
			provideraccounts.EphemeralOwner{AccountID: accountID, Slot: slotAtStart, Selected: isSelected},
		)
		if err != nil {
			return err
		}
		defer func() {
			if cleanupErr := ephemeral.Cleanup(); cleanupErr != nil {
				retErr = errors.Join(retErr, cleanupErr)
			}
		}()
	}

	switch providerName {
	case string(provider.Claude):
		probeRan = true
		if refresh.refreshesInCanonicalHome() {
			var rotated []byte
			snapshot, rotated, probeErr = m.probeSelectedClaudeRateLimits(
				ctx,
				selection,
				credential.Bytes(),
			)
			refresh.refreshed = provideraccounts.NewCredentialSnapshot(rotated)
			// The canonical refresh can rotate the credential and still fail:
			// the usage retry after a successful token rotation can be
			// throttled even though the token endpoint was not. Claude refresh
			// tokens are single-use, so a rotation must reach the commit even
			// when the probe's answer is an error — dropping it here would
			// leave the slot on a consumed token.
			if probeErr != nil && len(refresh.refreshed.Bytes()) == 0 {
				return mapProviderAccountLoginError(providerName, account, probeErr)
			}
		} else {
			snapshot, probeErr = m.probeInactiveClaudeRateLimits(ctx, credential.Bytes())
			if probeErr != nil {
				return mapProviderAccountLoginError(providerName, account, probeErr)
			}
		}
	case string(provider.Codex):
		probeCfg := m.codexProbeConfig(
			m.providerBinaryPath(providerName),
			map[provider.ReservedEnv]string{provider.CodexHomeEnv: ephemeral.Path},
		)
		probeCfg.OnSnapshot = func(value provider.RateLimitsSnapshot) {
			snapshot = value
		}
		probeCfg.OnResetCredits = func(value *codex.ResetCredits) {
			credits, creditsRead = value, true
		}
		probeRan = true
		var info provider.AccountInfo
		var codexErr error
		if spend == nil {
			info, codexErr = codex.ProbeAccount(ctx, probeCfg)
		} else {
			probeCfg.SendBy = spend.sendBy
			probeCfg.BeforeConsume = func(observed provider.AccountInfo) (codex.ResetSpend, error) {
				send, changed, err := m.admitResetSpend(providerName, account, observed, credential.Bytes(), spend)
				listingChanged = listingChanged || changed
				return send, err
			}
			// A fresh spend's record is published once its consume is out,
			// not before: a record the cutoff deletes unsent is never offered
			// for Finish. From here another client offers Finish instead of a
			// Use while the request is out.
			probeCfg.OnConsumeWritten = func() {
				if listingChanged {
					m.emitProviderAccountListingChanged(providerName)
					listingChanged = false
				}
			}
			// Settled on receipt, before the reading after it: Codex's answer
			// is the one fact the spend's record waits for, and nothing that
			// reading says can keep it from landing.
			probeCfg.OnConsumeAnswer = func(outcome string) {
				settled, err := m.settleAnsweredResetSpend(accountID, outcome, spend)
				listingChanged = listingChanged || settled
				spend.settleErr = err
			}
			_, info, codexErr = codex.SpendReset(ctx, probeCfg)
			if spend.outcome == "" {
				// Unanswered: nothing was read after it, and the sentence
				// that settles or keeps the record is what the person reads.
				settled, settleErr := m.settleUnansweredResetSpend(accountID, codexErr, spend)
				listingChanged = listingChanged || settled
				codexErr = settleErr
			} else if settleErr := spend.settleErr; settleErr != nil {
				defer func() { retErr = errors.Join(retErr, settleErr) }()
			}
		}
		// Whose login the app-server ran, on every exit that learned it,
		// with the workspace of the credential it ran on (account/read names
		// none): the commit attributes the reading and its reset list by it,
		// and lands nothing when it names another login.
		refresh.observed = EnrichCodexIdentity(providerName, info, credential.Bytes())
		switch {
		case codexErr != nil:
			probeErr = codexErr
		case len(snapshot.Limits) == 0:
			probeErr = errors.New("Codex did not return usage limits")
		}
		refresh.readingComplete = probeErr == nil
		// What the CLI rotated in the temporary home is settled whatever the
		// probe answered and whoever it says is signed in, before anything
		// about the reading is decided: the home holds the only successor of
		// the token it spent. Settle places it by descent alone, the one rule
		// the boot sweep uses too, and the commit below learns where it went.
		landing, settleErr := ephemeral.Settle()
		if settleErr != nil || landing.Kept {
			return errors.Join(probeErr, rotationKeptError(account), settleErr)
		}
		if landing.Unchecked != nil {
			// The rotation reached its stores and the reading goes on; the
			// home stays for the next start, and the answer says why.
			defer func() { retErr = errors.Join(retErr, rotationUncheckedError(account)) }()
		}
		refresh.landing = landing
		if landing.Rotated {
			// Only a new refresh token is a rotation; a rewrite that kept the
			// token leaves every store on the bytes the probe started from.
			refreshed, readErr := m.credentials.ReadEphemeralCredential(ephemeral)
			if readErr != nil {
				return errors.Join(probeErr, fmt.Errorf("read refreshed Codex credentials: %w", readErr))
			}
			refresh.refreshed = refreshed
		}
		// A failed probe reaches the commit only to record a rotation's
		// effects on the account, or the resets an answer without usage
		// windows still named.
		if codexErr != nil && !landing.Rotated || probeErr != nil && !landing.Rotated && !creditsRead {
			return probeErr
		}
	case string(provider.Agy):
		probeRan = true
		homeSource := m.AgyCanonicalHome
		if !isSelected {
			isolated, isoErr := agy.IsolatedHome(ephemeral.Path)
			if isoErr != nil {
				return isoErr
			}
			homeSource = isolated.Source()
		}
		snapshot, probeErr = agy.ProbeUsage(ctx, agy.UsageProbeConfig{
			Binary:  m.providerBinaryPath(providerName),
			WorkDir: providerProbeWorkDir(),
			Home:    homeSource,
			Env:     m.ProbeEnv(providerName, nil),
			Reaper:  m.deps.Reaper,
		})
		if isSelected {
			if after, present, readErr := m.readCanonicalCredentialIfPresent(providerName); readErr == nil && present &&
				!bytes.Equal(after.Bytes(), credential.Bytes()) &&
				agyLoginContinues(after.Bytes(), credential.Bytes()) {
				refresh.refreshed = after
			}
		} else {
			after, readErr := m.credentials.ReadEphemeralCredential(ephemeral)
			switch {
			case readErr != nil && !provideraccounts.IsCredentialMissing(readErr):
				err := fmt.Errorf("read refreshed Antigravity credentials: %w", readErr)
				defer func() { retErr = errors.Join(retErr, err) }()
			case readErr == nil &&
				!bytes.Equal(after.Bytes(), credential.Bytes()) &&
				agyLoginContinues(after.Bytes(), credential.Bytes()):
				replaced, replaceErr := m.credentials.ReplaceAccountCredential(providerName, accountID, slotAtStart.Bytes(), after.Bytes())
				if replaceErr != nil {
					err := fmt.Errorf("save refreshed Antigravity credentials: %w", replaceErr)
					defer func() { retErr = errors.Join(retErr, err) }()
				} else if replaced {
					refresh.refreshed = after
				}
			}
		}
		if probeErr != nil {
			probeErr = mapProviderAccountLoginError(providerName, account, probeErr)
			if len(refresh.refreshed.Bytes()) == 0 {
				return probeErr
			}
		}
	}

	m.mu.Lock()
	commit, commitErr := m.commitProviderUsageRefreshLocked(refresh)
	readingLanded := commit.snapshotDescribesAccount && probeErr == nil
	// provider:account carries the selected account alone, which every
	// client shows as the one in use; another card's change is the listing's.
	var commitIsSelected bool
	if commit.account != nil {
		active, hasActive := m.store.Active(providerName, time.Now())
		commitIsSelected = hasActive && active.ID == commit.account.ID
	}
	// The resets are the rate-limit answer's, recorded whenever the commit
	// attributed that answer to the account, usage windows or not. After
	// a spend the credit its answer says is gone is not offered again, even
	// by a reading that still lists it.
	var resetsErr error
	if providerName == string(provider.Codex) && commit.snapshotDescribesAccount && creditsRead {
		var changed bool
		changed, resetsErr = m.recordCodexUsageResetsLocked(accountID, credits, spend.goneCreditID())
		listingChanged = listingChanged || changed
	}
	m.mu.Unlock()
	if spend != nil {
		spend.result.ReadingLanded = readingLanded
	}

	// Metadata the commit enriched is already written, so publish it even when
	// a later step failed.
	switch {
	case commitIsSelected:
		m.emitProviderAccount(
			providerName,
			*commit.account,
			AccountInfo(*commit.account),
			commit.generation,
		)
	case commit.account != nil:
		listingChanged = true
	}
	// The snapshot is what the probe measured. It does not depend on the
	// credential bookkeeping around it settling, so withholding it on a commit
	// failure would blank the rings for data that was fetched successfully. A
	// failed probe measured nothing, though — its zero snapshot must not reach
	// the rings even when a rotation was worth committing.
	if readingLanded {
		snapshot.Provider = providerName
		snapshot.AccountID = accountID
		m.publishRateLimits(snapshot)
	}
	return errors.Join(probeErr, commitErr, resetsErr)
}

// usageStart is what a usage reading starts from: the account, whether it is
// selected, and the credential its probe runs on (the canonical one for the
// selected account, its slot otherwise).
type usageStart struct {
	account     provideraccounts.Account
	isSelected  bool
	generation  uint64
	selection   Selection
	credential  provideraccounts.CredentialSnapshot
	slotAtStart provideraccounts.CredentialSnapshot
}

// reconciledUsageStart reads the usageStart of a reading of accountID. A
// selected reading starts from the canonical credential, which an outside
// sign-in can replace, so it is reconciled first: a recorded credential
// costs nothing more, another one is identified, which may move the
// selection. The reading then runs on exactly the credential reconciliation
// decided on, never on a later read of the canonical store, and only when
// that is the selected account's login; moved reports that reconciliation
// moved the selection off accountID, which is then read from its slot. A
// canonical login reconciliation refuses is the reading's answer while the
// account stays selected. A slot is read only while nothing its credential
// carries names another account (savedLoginOfAnotherAccount), refused
// before any provider process or request runs on it. Caller holds the
// provider's reconcile lock and no Manager lock.
func (m *Manager) reconciledUsageStart(ctx context.Context, providerName, accountID string) (start usageStart, moved bool, err error) {
	start, err = m.readUsageStart(providerName, accountID, nil)
	if err != nil {
		return usageStart{}, false, err
	}
	if !start.isSelected {
		return slotUsageStart(providerName, start, false)
	}
	state, err := m.reconcileCanonicalWithMutexHeld(ctx, providerName, start.credential)
	if err != nil {
		return usageStart{}, false, err
	}
	if state.identified {
		if start, err = m.readUsageStart(providerName, accountID, &state.credential); err != nil {
			return usageStart{}, false, err
		}
	}
	if !start.isSelected {
		return slotUsageStart(providerName, start, true)
	}
	if state.refusal != nil {
		return usageStart{}, false, mapProviderAccountLoginError(providerName, start.account, state.refusal)
	}
	return start, false, nil
}

// credentialsChangedWhileRefreshing is the retryable answer to a reading
// whose credential was replaced by another login before it could commit.
func credentialsChangedWhileRefreshing(providerName string) error {
	return fmt.Errorf("%s credentials changed while refreshing usage; retry", providerName)
}

// slotUsageStart admits the reading of an account that is not selected,
// which runs on its slot, only while the slot's credential names nobody else.
func slotUsageStart(providerName string, start usageStart, moved bool) (usageStart, bool, error) {
	if err := savedLoginOfAnotherAccount(providerName, start.account, start.credential.Bytes()); err != nil {
		return usageStart{}, false, err
	}
	return start, moved, nil
}

// readUsageStart reads one account's usageStart. canonical, when set, is the
// canonical credential reconciliation decided on, used instead of reading the
// canonical store again. Caller holds the provider's reconcile lock and no
// Manager lock.
func (m *Manager) readUsageStart(providerName, accountID string, canonical *provideraccounts.CredentialSnapshot) (usageStart, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	account, exists := m.store.Get(providerName, accountID, time.Now())
	if !exists {
		return usageStart{}, fmt.Errorf("%s account %q is not saved", providerName, accountID)
	}
	active, isActive := m.store.Active(providerName, time.Now())
	start := usageStart{
		account:    account,
		isSelected: isActive && active.ID == accountID,
		generation: m.store.Generation(providerName),
	}
	start.selection = Selection{Generation: start.generation, AccountID: accountID, Account: AccountInfo(account)}
	var err error
	if start.isSelected {
		start.selection = m.selectionLocked(providerName)
		if canonical != nil {
			start.credential = *canonical
		} else {
			start.credential, err = m.credentials.ReadCredentialSnapshot(providerName, "", true)
		}
		if err == nil {
			start.slotAtStart, err = m.credentials.ReadCredentialSnapshot(providerName, accountID, false)
			if provideraccounts.IsCredentialMissing(err) {
				err = nil
			}
		}
	} else {
		// An inactive account's probe runs on its slot, so the slot as it
		// stood is the seed itself.
		start.credential, err = m.credentials.ReadCredentialSnapshot(providerName, accountID, false)
		start.slotAtStart = start.credential
	}
	if err != nil {
		return usageStart{}, fmt.Errorf("read saved %s credentials for usage refresh: %w", providerName, err)
	}
	return start, nil
}

// providerUsageRefresh is one usage probe awaiting commit.
type providerUsageRefresh struct {
	providerName string
	accountID    string
	generation   uint64
	isSelected   bool
	// probed is the credential the probe started from.
	probed provideraccounts.CredentialSnapshot
	// slotAtStart is the account's slot as it stood before the probe, empty
	// when absent; a selected commit replaces only this.
	slotAtStart provideraccounts.CredentialSnapshot
	// refreshed is the credential the probe ended on, empty when nothing
	// rotated. Selected Claude and Antigravity probes can refresh in the
	// canonical home, and Codex or inactive Antigravity probes can refresh in
	// their temporary home. An inactive Claude account never rotates.
	refreshed provideraccounts.CredentialSnapshot
	// landing is where a Codex probe's rotation went (EphemeralHome.Settle),
	// already written by the time the commit runs.
	landing provideraccounts.RotationLanding
	// observed is the identity the provider reported during the probe, when
	// it reports one at all. Stays zero otherwise.
	observed provider.AccountInfo
	// readingComplete reports a Codex reading that answered with usage
	// windows. Any other reading reaches the commit only for a rotation or a
	// reset list, and its reset list lands only under proof of whose login
	// it ran (commitProviderUsageRefreshLocked).
	readingComplete bool
}

// refreshesInCanonicalHome reports that this account's token refresh, if the
// probe turns out to need one, happens in the canonical home. Selected Claude
// and selected Antigravity accounts run in the canonical home; inactive Claude
// accounts are read-only, and inactive Antigravity and Codex accounts run in
// temporary homes.
func (r providerUsageRefresh) refreshesInCanonicalHome() bool {
	return r.isSelected && (r.providerName == string(provider.Claude) || r.providerName == string(provider.Agy))
}

// canonicalCredential is the value the canonical native store must still hold
// for this probe's outcome to be committable. A rotation performed in the
// canonical home is already published there; every other outcome leaves
// canonical holding exactly what the probe started from.
//
// Both halves of that condition are load-bearing. Deriving this from "would
// refresh in the canonical home" alone claimed a publish on every selected
// Claude probe — including the common one where the token was still valid and
// nothing rotated at all, which then compared the canonical file against an
// empty expectation that can never match.
func (r providerUsageRefresh) canonicalCredential() []byte {
	if r.refreshesInCanonicalHome() && len(r.refreshed.Bytes()) > 0 {
		return r.refreshed.Bytes()
	}
	return r.probed.Bytes()
}

type providerUsageCommit struct {
	account    *provideraccounts.Account
	generation uint64
	// snapshotDescribesAccount reports that this probe provably measured
	// refresh.accountID on a credential that is the account's, so its
	// snapshot and reset list stay recordable even when the credential
	// bookkeeping underneath failed. It is false only where the attribution
	// itself is in doubt: a selection that moved under the probe, a selected
	// probe that started from a credential AO never recorded for the account,
	// or a provider that authenticated as somebody else.
	snapshotDescribesAccount bool
}

// commitProviderUsageRefreshLocked publishes the outcome of one usage probe:
// it re-checks that the selection the probe was made under still holds, then
// brings every copy of that account's credential up to the probed value. The
// caller holds mu for the whole call.
func (m *Manager) commitProviderUsageRefreshLocked(
	refresh providerUsageRefresh,
) (providerUsageCommit, error) {
	commit := providerUsageCommit{generation: refresh.generation}
	if err := m.validateProviderUsageRefreshSelectionLocked(
		refresh.providerName,
		refresh.accountID,
		refresh.generation,
		refresh.isSelected,
	); err != nil {
		return commit, err
	}
	// The probed credential is the account's: an inactive account's came from
	// its own slot, and a selected account's is the canonical credential only
	// while it is the one AO recorded for the selected account. Anything else
	// is another login that reached the canonical store since, and none of it
	// (slot, fingerprint, snapshot, reset list) is the account's.
	if refresh.isSelected && !m.canonicalRecordedLocked(refresh.providerName, refresh.probed.Bytes()) {
		return commit, credentialsChangedWhileRefreshing(refresh.providerName)
	}
	// Past here the credential is the account's. The reading is the
	// account's only when the provider's observation says so. A Codex
	// reading without usage windows is attributed only when the observation
	// proves its login is the account's: the attribution below accepts an
	// observation that names no workspace, which two saved accounts sharing
	// one email both satisfy. An unattributed reading lands neither its
	// snapshot nor its reset list, and an observation that names another
	// login lands nothing: the login saved for the account is somebody
	// else's. A Codex rotation is already settled by descent either way.
	readingAttributed := refresh.providerName != string(provider.Codex) ||
		refresh.readingComplete || m.observationProvesAccountLocked(refresh)
	if !readingAttributed && m.observationContradictsAccountLocked(refresh) {
		return commit, m.savedLoginIsAnotherLocked(refresh, refresh.observed)
	}
	if refresh.providerName == string(provider.Codex) && readingAttributed {
		observedAccountID, updated, err := m.accountIDForObservedIdentity(
			refresh.providerName,
			refresh.accountID,
			refresh.observed,
		)
		if err != nil {
			return commit, err
		}
		// Already written to the account the observation names, so the
		// caller publishes it even when that is not the refreshed account.
		commit.account = updated
		if observedAccountID != refresh.accountID {
			return commit, m.savedLoginIsAnotherLocked(refresh, refresh.observed)
		}
	}
	// Everything above decides whether this probe measured refresh.accountID at
	// all; the identity checks come first for that reason. Past this line the
	// attribution holds, so the caller may publish the snapshot even if the
	// credential work below fails.
	commit.snapshotDescribesAccount = readingAttributed

	// latest is the value every copy of this account must end up holding.
	latest := refresh.refreshed.Bytes()
	if len(latest) == 0 {
		latest = refresh.probed.Bytes()
	}
	// Those bytes are also the freshest statement of when this login's session
	// ends — and for an account saved before the deadline was captured, the
	// first one. Recorded before the credential copies are reconciled, so an
	// account whose usage refresh is the only thing that ever touches it (an
	// inactive one, which rotates nothing and returns early below) still gets
	// its countdown. A change republishes the card; for Codex the republish
	// below re-reads this same row, so the ordering keeps both in one frame.
	if updated, changed := m.recordLoginExpiry(
		refresh.providerName,
		refresh.accountID,
		latest,
	); changed {
		commit.account = &updated
	}
	if !refresh.isSelected {
		return commit, nil
	}

	if refresh.landing.Rotated {
		// A selected Codex rotation replaced the canonical credential only
		// while it still held the recorded one it descends from. If it did
		// not, another login reached the canonical store during the probe:
		// the account's slot took the rotation, and the canonical login is
		// left to reconciliation.
		if !refresh.landing.Canonical {
			m.forgetCanonicalLocked(refresh.providerName)
			return commit, credentialsChangedWhileRefreshing(refresh.providerName)
		}
		advanced, err := m.store.AdvanceActiveCredential(refresh.providerName, refresh.accountID)
		if err != nil {
			m.forgetCanonicalLocked(refresh.providerName)
			return commit, fmt.Errorf("record refreshed %s credentials: %w", refresh.providerName, err)
		}
		commit.generation = m.store.Generation(refresh.providerName)
		commit.account = &advanced
		m.recordCanonicalLocked(refresh.providerName, latest)
		return commit, nil
	}

	// The canonical store holds latest: the probe's starting credential, or
	// the rotation the selected Claude refresh published there itself.
	if err := m.verifyCanonicalProviderCredentialLocked(
		refresh.providerName,
		refresh.canonicalCredential(),
	); err != nil {
		return commit, err
	}
	// Only the saved slot needs to catch up; rewriting the file the provider
	// watches for its own rotations would be a needless race with it. The
	// slot catches up only from what it held before the probe: another
	// process may have saved a later credential there since.
	if _, err := m.credentials.ReplaceAccountCredential(
		refresh.providerName,
		refresh.accountID,
		refresh.slotAtStart.Bytes(),
		latest,
	); err != nil {
		return commit, fmt.Errorf(
			"save current %s credentials: %w",
			refresh.providerName,
			err,
		)
	}
	m.recordCanonicalLocked(refresh.providerName, latest)
	return commit, nil
}

// observationProvesAccountLocked reports that the login the probe observed
// is certainly the refreshed account's (provideraccounts.Identity.Proves).
// Caller holds mu.
func (m *Manager) observationProvesAccountLocked(refresh providerUsageRefresh) bool {
	saved, ok := m.store.Get(refresh.providerName, refresh.accountID, time.Now())
	return ok && provideraccounts.AccountIdentity(saved).Proves(provideraccounts.IdentityFromInfo(refresh.observed))
}

// observationContradictsAccountLocked reports that the login the probe
// observed is provably not the refreshed account's
// (provideraccounts.Identity.Contradicts). Caller holds mu.
func (m *Manager) observationContradictsAccountLocked(refresh providerUsageRefresh) bool {
	saved, ok := m.store.Get(refresh.providerName, refresh.accountID, time.Now())
	return ok && provideraccounts.AccountIdentity(saved).Contradicts(provideraccounts.IdentityFromInfo(refresh.observed))
}

// savedLoginIsAnotherLocked is the answer to a reading whose provider named
// another login than the refreshed account's: the credential saved or
// recorded for the account is somebody else's. Caller holds mu.
func (m *Manager) savedLoginIsAnotherLocked(refresh providerUsageRefresh, observed provider.AccountInfo) error {
	name := refresh.accountID
	if saved, ok := m.store.Get(refresh.providerName, refresh.accountID, time.Now()); ok {
		name = describeProviderAccount(saved)
	}
	return errorsx.Public("account_login_mismatch",
		fmt.Sprintf("The login saved for %s is %s's. Sign in to %s again.", name, DescribeObservedAccount(observed), name), nil)
}

// rotationKeptError is the answer to a reading whose rotation no durable
// store took (provideraccounts.RotationLanding.Kept): its temporary home is
// kept for the boot sweep instead of being deleted.
func rotationKeptError(account provideraccounts.Account) error {
	return errorsx.Public("account_login_kept", fmt.Sprintf(
		"Codex refreshed the login for %s and the app could not save it, so it is kept for the app's next start.",
		describeProviderAccount(account)), nil)
}

// rotationUncheckedError is the answer to a reading whose rotation was
// saved while another saved slot could not be inspected for the token the
// rotation replaced.
func rotationUncheckedError(account provideraccounts.Account) error {
	return errorsx.Public("account_login_unchecked", fmt.Sprintf(
		"Codex refreshed the login for %s and the app saved it, but could not read another saved Codex login to see whether it holds the one replaced. The app checks again at its next start.",
		describeProviderAccount(account)), nil)
}

func (m *Manager) validateProviderUsageRefreshSelectionLocked(
	providerName string,
	accountID string,
	generation uint64,
	wasSelected bool,
) error {
	if m.store.Generation(providerName) != generation {
		return fmt.Errorf("%s account changed while refreshing usage; retry", providerName)
	}
	if _, exists := m.store.Get(providerName, accountID, time.Now()); !exists {
		return fmt.Errorf("%s account %q was removed while refreshing usage", providerName, accountID)
	}
	active, hasActive := m.store.Active(providerName, time.Now())
	isSelected := hasActive && active.ID == accountID
	if isSelected != wasSelected {
		return fmt.Errorf("%s account selection changed while refreshing usage; retry", providerName)
	}
	return nil
}
