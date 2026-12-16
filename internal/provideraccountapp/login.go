package provideraccountapp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/providerstatus"
)

// This file owns the two halves of the native-login saga that surround the
// provider's own sign-in: the PREPARATION that has to happen before a provider
// process runs, and the ADOPTION that verifies what it produced and lands it
// in a slot and the canonical store — with a rollback for every step that can
// fail partway. What happens between them is driven by loginsession.go, which
// owns one live sign-in per provider and the state the UI reads.

// loginAttempt is one sign-in's preparation, carried from beginLogin to
// adoptLogin. The temporary home is the whole point: the provider CLI writes
// whatever it produces there, so nothing it does can disturb the account the
// user is signed in as until adoption decides to switch.
type loginAttempt struct {
	provider  string
	binary    string
	home      *provideraccounts.EphemeralHome
	canonical bool
	// dedicated, when set, is the dedicated account the login is installed
	// into (installDedicatedLogin); adoptLogin refuses such an attempt.
	dedicated *dedicatedLogin
}

// beginLogin prepares a sign-in. Multi-account providers preserve the current
// canonical login and cut a temporary home; single-account providers (agy)
// verify that no valid native login is already active and run the CLI sign-in
// directly against the canonical home with no temporary copy. A dedicated
// account's sign-in only cuts the temporary home: the pool is not its
// concern.
func (m *Manager) beginLogin(providerName string, dedicated *dedicatedLogin) (*loginAttempt, error) {
	if m.store == nil || m.credentials == nil {
		return nil, errors.New("provider account storage is unavailable")
	}

	binary := m.providerBinaryPath(providerName)
	if dedicated != nil {
		home, err := m.credentials.NewEphemeralHome(providerName)
		if err != nil {
			return nil, fmt.Errorf("prepare %s login: %w", providerName, err)
		}
		return &loginAttempt{provider: providerName, binary: binary, home: home, dedicated: dedicated}, nil
	}
	if IsSingleAccountProvider(providerName) {
		return m.beginSingleAccountLogin(providerName, binary)
	}
	reconcileMu := m.reconcileMutex(providerName)
	reconcileMu.Lock()
	m.mu.Lock()
	adopted, err := m.adoptCanonicalProviderAccountLocked(providerName, binary)
	m.mu.Unlock()
	reconcileMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("preserve current %s account: %w", providerName, err)
	}
	m.emitReconciledSignIn(adopted)

	home, err := m.credentials.NewEphemeralHome(providerName)
	if err != nil {
		return nil, fmt.Errorf("prepare %s login: %w", providerName, err)
	}
	return &loginAttempt{provider: providerName, binary: binary, home: home}, nil
}

func (m *Manager) beginSingleAccountLogin(providerName, binary string) (*loginAttempt, error) {
	state, err := m.credentials.InspectCredential(providerName, "", true)
	if err != nil {
		return nil, fmt.Errorf("check current %s login: %w", providerName, err)
	}
	if state.Usable && !m.isSingleAccountAuthRequired(providerName) {
		if _, probeErr := m.probeCanonicalAgy(m.context(), binary, m.providerCustomEnv(providerName)); probeErr == nil {
			return nil, errSingleAccountAlreadySignedIn(providerName)
		}
	}
	return &loginAttempt{provider: providerName, binary: binary, canonical: true}, nil
}

// claudeHome is the Claude home of the attempt's temporary directory: a
// dedicated account's sign-in runs under that account's sessions' rule
// (provider.DedicatedHome), a pool sign-in keeps the configured environment
// (provider.ClaudeSignInHome). The sign-in and the probe of its login both
// launch in it.
func (a *loginAttempt) claudeHome() (provider.Home, error) {
	if a.home == nil {
		return provider.Home{}, provider.ErrNoHome
	}
	if a.dedicated != nil {
		return provider.DedicatedHome(provider.Claude, a.home.Path)
	}
	return provider.ClaudeSignInHome(a.home.Path)
}

// cleanup removes the temporary home. Adoption cleans up as soon as it has
// read everything it needs, so the coordinator's own teardown call is usually
// a no-op — which is exactly why it is safe on every exit path.
func (a *loginAttempt) cleanup() error {
	if a == nil || a.home == nil {
		return nil
	}
	if err := a.home.Cleanup(); err != nil {
		return fmt.Errorf("clean temporary %s login home: %w", a.provider, err)
	}
	return nil
}

func (m *Manager) adoptCanonicalSingleAccountLogin(ctx context.Context, attempt *loginAttempt) (ManagedAccount, error) {
	providerName := attempt.provider
	binary := attempt.binary
	verifyFailed := func(err error) (ManagedAccount, error) {
		if ctx.Err() != nil {
			return ManagedAccount{}, context.Cause(ctx)
		}
		return ManagedAccount{}, err
	}
	info, err := m.probeCanonicalAgy(ctx, binary, m.providerCustomEnv(providerName))
	if err != nil {
		return verifyFailed(fmt.Errorf("verify %s login: %w", providerName, err))
	}
	cred, err := m.credentials.ReadCredentialSnapshot(providerName, "", true)
	if err != nil {
		return verifyFailed(fmt.Errorf("read %s login credentials: %w", providerName, err))
	}
	info = enrichAgyIdentity(info, cred.Bytes())

	reconcileMu := m.reconcileMutex(providerName)
	reconcileMu.Lock()
	reconcileLocked := true
	defer func() {
		if reconcileLocked {
			reconcileMu.Unlock()
		}
	}()
	if ctx.Err() != nil {
		return verifyFailed(nil)
	}

	m.mu.Lock()
	previous, _ := m.store.Active(providerName, time.Now())
	account, signIn, _, err := m.reconcileSingleAccountLocked(providerName, info, cred)
	if err != nil {
		m.mu.Unlock()
		return ManagedAccount{}, err
	}
	m.recordCanonicalLocked(providerName, cred.Bytes())
	generation := m.store.Generation(providerName)
	m.mu.Unlock()
	reconcileMu.Unlock()
	reconcileLocked = false

	m.invalidateProviderAccountProbe(providerName, binary)
	m.emitProviderAccount(providerName, account, AccountInfo(account), generation)
	m.emitProviderAccountsChanged(providerName)
	m.emitSignIn(signIn)
	m.applySelection(providerName, generation, previous.ID, account.ID)
	if err := m.RefreshProviderAccountUsage(providerName, account.ID); err != nil {
		m.publishUsageError(providerName, account.ID, err)
	}
	return ManagedAccount{
		Account:    account,
		Active:     true,
		Generation: generation,
		AutoSwitch: false,
	}, nil
}

// adoptLogin verifies what the provider's sign-in wrote into the temporary
// home, retains only the resulting native credential, and registers
// non-secret metadata. The login's identity decides where it lands: a saved
// account is renewed in place and a new one is appended. Only a login for the
// selected account, or the first login when nothing is selected, replaces
// the canonical credential; a sign-in never switches accounts.
//
// ctx is the sign-in's: the probe of the temporary home and the identity
// lookups run on it, so a Cancel or the sign-in's time limit stops them, and
// a step that failed because the sign-in ended reports that end. ctx is
// checked once more under the reconcile lock, before anything is ended or
// written, the commit point: a sign-in that ended before it saves nothing,
// and one past it is saved whole.
func (m *Manager) adoptLogin(ctx context.Context, attempt *loginAttempt) (_ ManagedAccount, retErr error) {
	if attempt.dedicated != nil {
		return ManagedAccount{}, errDedicatedAttemptAdopted
	}
	if attempt.canonical {
		return m.adoptCanonicalSingleAccountLogin(ctx, attempt)
	}
	providerName := attempt.provider
	binary := attempt.binary
	reconcileMu := m.reconcileMutex(providerName)
	verifyFailed := func(err error) (ManagedAccount, error) {
		if ctx.Err() != nil {
			return ManagedAccount{}, context.Cause(ctx)
		}
		return ManagedAccount{}, err
	}

	info, err := m.probeSignInHome(ctx, attempt)
	if err != nil {
		return verifyFailed(err)
	}
	loginCredential, err := m.credentials.ReadEphemeralCredential(attempt.home)
	if err != nil {
		return ManagedAccount{}, fmt.Errorf("capture %s login credentials: %w", providerName, err)
	}
	info, err = m.signInIdentity(ctx, providerName, info, loginCredential.Bytes())
	if err != nil {
		return verifyFailed(fmt.Errorf("verify %s login: %w", providerName, err))
	}
	if err := attempt.cleanup(); err != nil {
		return ManagedAccount{}, err
	}
	reconcileMu.Lock()
	reconcileLocked := true
	defer func() {
		if reconcileLocked {
			reconcileMu.Unlock()
		}
	}()
	// The commit point: from here the sign-in is saved whole.
	if ctx.Err() != nil {
		return verifyFailed(nil)
	}
	// A sign-in selects its account only when none is selected; signing in
	// to the selected one keeps the account and its uses.
	if _, hasCurrent := m.store.Active(providerName, time.Now()); !hasCurrent {
		m.selectionChanging(providerName)
	}
	state, err := m.reconcileSelectedLoginWithMutexHeld(m.context(), providerName)
	if err != nil {
		return ManagedAccount{}, fmt.Errorf(
			"check current %s account before activation: %w",
			providerName,
			err,
		)
	}

	m.mu.Lock()
	accountLocked := true
	defer func() {
		if accountLocked {
			m.mu.Unlock()
		}
	}()

	m.backfillCodexOrgIDs(providerName, info.Email)
	existing, found, err := m.findAccountByObservedIdentity(providerName, info)
	if err != nil {
		return ManagedAccount{}, fmt.Errorf(
			"resolve %s login %s against saved accounts: %w",
			providerName,
			DescribeObservedAccount(info),
			err,
		)
	}
	targetID := existing.ID
	if !found {
		reservation, err := m.reserveAccount(providerName)
		if err != nil {
			return ManagedAccount{}, err
		}
		defer reservation.settleOnFailure(&retErr)
		targetID = reservation.ID()
	}
	current, hasCurrent := m.store.Active(providerName, time.Now())
	currentID := ""
	if hasCurrent {
		currentID = current.ID
	}
	if hasCurrent && currentID != targetID {
		account, err := m.saveLoginBesideActiveLocked(
			providerName,
			targetID,
			found,
			info,
			loginCredential.Bytes(),
		)
		if err != nil {
			return ManagedAccount{}, err
		}
		generation := m.store.Generation(providerName)
		m.mu.Unlock()
		accountLocked = false
		reconcileMu.Unlock()
		reconcileLocked = false
		m.emitProviderAccountsChanged(providerName)
		m.emitSignIn(SignIn{Provider: providerName, Account: account, Added: !found, Renewed: found})
		if err := m.RefreshProviderAccountUsage(providerName, account.ID); err != nil {
			m.publishUsageError(providerName, account.ID, err)
		}
		return ManagedAccount{
			Account:    account,
			Generation: generation,
			AutoSwitch: m.store.AutoSwitch(providerName, account.ID),
		}, nil
	}
	// Capture before the write so a failure downstream restores exactly
	// what was here — including the case where re-logging into a saved
	// account finds its slot momentarily unreadable. Rolling that back by
	// deletion would cost the user the very account they were repairing.
	savedTarget, err := m.credentials.CaptureAccountCredential(providerName, targetID)
	if err != nil {
		return ManagedAccount{}, err
	}
	if err := m.credentials.WriteAccountCredential(
		providerName,
		targetID,
		loginCredential.Bytes(),
	); err != nil {
		return ManagedAccount{}, fmt.Errorf("save %s login credentials: %w", providerName, err)
	}
	restoreTarget := func() error {
		return m.credentials.RestoreAccountCredential(savedTarget, loginCredential.Bytes())
	}

	change := state.activation(currentID, targetID, loginCredential)
	if err := m.credentials.ApplyActivation(providerName, change); err != nil {
		if restoreErr := restoreTarget(); restoreErr != nil {
			return ManagedAccount{}, fmt.Errorf(
				"activate %s account: %w (saved credential rollback also failed: %v)",
				providerName,
				err,
				restoreErr,
			)
		}
		return ManagedAccount{}, fmt.Errorf("activate %s account: %w", providerName, err)
	}
	if err := m.verifyCanonicalProviderCredentialLocked(
		providerName,
		loginCredential.Bytes(),
	); err != nil {
		if restoreErr := restoreTarget(); restoreErr != nil {
			return ManagedAccount{}, errors.Join(err, restoreErr)
		}
		return ManagedAccount{}, err
	}

	account, err := m.store.UpsertAndActivateCredential(
		AccountFromInfo(targetID, providerName, info),
	)
	if err != nil {
		var rollbackErrs []error
		if restoreErr := restoreTarget(); restoreErr != nil {
			rollbackErrs = append(rollbackErrs, restoreErr)
		}
		if rollbackErr := m.rollbackProviderAccountActivation(providerName, change); rollbackErr != nil {
			rollbackErrs = append(rollbackErrs, rollbackErr)
		}
		if len(rollbackErrs) > 0 {
			return ManagedAccount{}, fmt.Errorf(
				"%w (credential rollback also failed: %v)",
				err,
				errors.Join(rollbackErrs...),
			)
		}
		return ManagedAccount{}, err
	}

	// A fresh sign-in is where the provider sets the session deadline this
	// account will live by, so it is the first place worth reading it.
	account = m.withRecordedLoginExpiry(account, loginCredential.Bytes())
	m.recordCanonicalLocked(providerName, loginCredential.Bytes())
	generation := m.store.Generation(providerName)
	m.mu.Unlock()
	accountLocked = false
	reconcileMu.Unlock()
	reconcileLocked = false
	m.invalidateProviderAccountProbe(providerName, binary)
	m.emitProviderAccount(providerName, account, info, generation)
	// A sign-in adds a card, which no per-account frame can express.
	m.emitProviderAccountsChanged(providerName)
	m.applySelection(providerName, generation, currentID, account.ID)
	m.emitSignIn(SignIn{
		Provider: providerName, Account: account, Added: !found, Renewed: found, Active: true,
	})
	if err := m.RefreshProviderAccountUsage(providerName, account.ID); err != nil {
		// Login and activation succeeded. Quota refresh is independently
		// retryable from Settings and must not roll the account back.
		m.publishUsageError(providerName, account.ID, err)
	}
	return ManagedAccount{
		Account:    account,
		Active:     true,
		Generation: generation,
		AutoSwitch: m.store.AutoSwitch(providerName, account.ID),
	}, nil
}

// probeSignInHome is the account the provider reports in a finished
// sign-in's temporary home, refused when it is no signed-in account.
func (m *Manager) probeSignInHome(ctx context.Context, attempt *loginAttempt) (provider.AccountInfo, error) {
	providerName := attempt.provider
	info, err := m.probeProviderAccountAtHome(ctx, attempt)
	if err != nil {
		return info, fmt.Errorf("verify %s login: %w", providerName, err)
	}
	if providerName == string(provider.Claude) && providerstatus.ClaudeUnauthenticated(info) {
		return info, errors.New("Claude login completed without an authenticated account") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	return info, nil
}

// signInIdentity is the account a finished sign-in's login belongs to: info,
// what the provider reported in the sign-in's temporary home, read from the
// captured credential itself. Codex carries the workspace id inside the
// bytes, Antigravity its email, and Claude's identity comes from the API for
// the credential's own access token.
func (m *Manager) signInIdentity(ctx context.Context, providerName string, info provider.AccountInfo, credential []byte) (provider.AccountInfo, error) {
	info = EnrichCodexIdentity(providerName, info, credential)
	if providerName == string(provider.Claude) {
		return m.identifyClaudeCredential(ctx, info, credential)
	}
	if providerName == string(provider.Agy) {
		info = enrichAgyIdentity(info, credential)
	}
	return info, nil
}

// saveLoginBesideActiveLocked lands a login for an account other than the
// selected one in that account's slot, renewing a saved account or appending
// a new one. The canonical credential, the selection and its generation are
// untouched, so nothing running on the selected account notices. The caller
// holds mu.
func (m *Manager) saveLoginBesideActiveLocked(
	providerName string,
	accountID string,
	saved bool,
	info provider.AccountInfo,
	credential []byte,
) (provideraccounts.Account, error) {
	previous, err := m.credentials.CaptureAccountCredential(providerName, accountID)
	if err != nil {
		return provideraccounts.Account{}, err
	}
	if err := m.credentials.WriteAccountCredential(providerName, accountID, credential); err != nil {
		return provideraccounts.Account{}, fmt.Errorf("save %s login credentials: %w", providerName, err)
	}
	metadata := AccountFromInfo(accountID, providerName, info)
	var account provideraccounts.Account
	if saved {
		account, err = m.store.UpdateMetadata(metadata)
	} else {
		account, err = m.store.Add(metadata)
	}
	if err != nil {
		if restoreErr := m.credentials.RestoreAccountCredential(previous, credential); restoreErr != nil {
			return provideraccounts.Account{}, fmt.Errorf(
				"%w (saved credential rollback also failed: %v)",
				err,
				restoreErr,
			)
		}
		return provideraccounts.Account{}, err
	}
	return m.withRecordedLoginExpiry(account, credential), nil
}
