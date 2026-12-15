package provideraccountapp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provideraccounts"
)

type ManagedAccount struct {
	provideraccounts.Account
	Active     bool   `json:"active"`
	Generation uint64 `json:"generation"`
	// NeedsLogin marks a saved account that cannot be selected as it stands —
	// its credential is gone, is the provider's sign-out husk, or holds a
	// login whose OAuth session has expired — so selecting it cannot work
	// until the user signs in again. The card stays listed: its metadata and
	// quota history are still the user's record of that account, and
	// RefreshTokenExpiresAt tells the card which of those states it is in.
	NeedsLogin bool `json:"needsLogin"`
	// SignInRequired is set only by SwitchProviderAccount, and only when the
	// switch was DECLINED because the target's login has expired. The call
	// succeeds so the answer can carry this: nothing is broken, the account
	// simply needs a sign-in, and the client shows that on the card. It
	// never starts a sign-in on the user's behalf; that is the user's own
	// click.
	//
	// It is always false in listings, where NeedsLogin already says the card
	// needs repair and nothing is being attempted.
	SignInRequired bool `json:"signInRequired"`
	// AutoSwitch reports that the account is in the provider's auto-switch
	// pool.
	AutoSwitch bool `json:"autoSwitch"`
	// PendingReset is the account's usage reset spend Codex has not settled,
	// which the card offers to finish. Set in listings only.
	PendingReset *UnsettledReset `json:"pendingReset,omitempty"`
}

func (m *Manager) ListProviderAccounts() ([]ManagedAccount, error) {
	if m.store == nil {
		return []ManagedAccount{}, nil
	}
	m.mu.RLock()
	now := time.Now()
	var out []ManagedAccount
	for _, providerName := range ManagedAccountProviders {
		active, hasActive := m.store.Active(providerName, now)
		generation := m.store.Generation(providerName)
		for _, account := range m.store.List(providerName, now) {
			out = append(out, ManagedAccount{
				Account:      account,
				Active:       hasActive && active.ID == account.ID,
				Generation:   generation,
				AutoSwitch:   m.store.AutoSwitch(providerName, account.ID),
				PendingReset: unsettledReset(m.store.PendingReset(providerName, account.ID)),
			})
		}
	}
	m.mu.RUnlock()

	// Credential presence is filesystem I/O — and on macOS a Keychain read
	// per account. Resolved after the lock is released so listing accounts
	// cannot stall a session start behind it.
	for i := range out {
		state := m.providerAccountCredentialState(
			out[i].Provider,
			out[i].ID,
			out[i].Active,
		)
		out[i].NeedsLogin = !state.Usable || (IsSingleAccountProvider(out[i].Provider) && m.isSingleAccountAuthRequired(out[i].Provider))
		if state.LoginExpiresAt > 0 {
			out[i].RefreshTokenExpiresAt = state.LoginExpiresAt
		}
	}
	if out == nil {
		out = []ManagedAccount{}
	}
	return out, nil
}

// providerAccountCredentialState reads what one account's credential says
// about itself. The selected account is backed by the canonical store; every
// other account is backed by its saved slot. A read that itself fails is
// reported as usable so a transient filesystem error cannot make every account
// look signed out — the activation path still validates for real — and with no
// deadline, so a failed read never invents an expiry either.
//
// A slot holding the provider's sign-out husk, or a login whose OAuth session
// has ended, is unusable: it is a file where a working login used to be, and
// treating it as present is what let the card advertise a dead account as
// switchable.
func (m *Manager) providerAccountCredentialState(
	providerName, accountID string,
	isActive bool,
) provideraccounts.CredentialState {
	if m.credentials == nil {
		return provideraccounts.CredentialState{Usable: true}
	}
	state, err := m.credentials.InspectCredential(providerName, accountID, isActive)
	if err != nil {
		return provideraccounts.CredentialState{Usable: true}
	}
	return state
}

// errProviderAccountNeedsLogin describes the one recovery available when an
// account's saved credential is gone: sign in again. The metadata row stays,
// so the user is told what to do rather than shown the missing path.
func errProviderAccountNeedsLogin(providerName string, account provideraccounts.Account) error {
	return needsLoginError{message: fmt.Sprintf(
		"the saved %s credentials for %s are gone; sign in to this account again to reconnect it",
		providerName,
		describeProviderAccount(account),
	)}
}

// needsLoginError is the type of errProviderAccountNeedsLogin.
type needsLoginError struct{ message string }

func (e needsLoginError) Error() string { return e.message }

// savedLoginOfAnotherAccount refuses a saved slot whose credential carries
// an identity (credentialIdentity: a Codex workspace, an Antigravity email)
// that is provably not its account's: an older build could save one login
// under another account. Every path that runs or installs a slot's
// credential asks it first: an inactive account's reading, a switch or
// auto-switch to the account, and the replacement a removal picks.
func savedLoginOfAnotherAccount(providerName string, account provideraccounts.Account, credential []byte) error {
	if !provideraccounts.AccountIdentity(account).Contradicts(credentialIdentity(providerName, credential)) {
		return nil
	}
	name := describeProviderAccount(account)
	return savedLoginMismatchError{sentence: fmt.Sprintf(
		"The login saved for %s is another account's. Sign in to %s again.", name, name,
	)}
}

// savedLoginMismatchError is the type of savedLoginOfAnotherAccount's
// refusal: the account needs a sign-in, as one whose login is gone does.
type savedLoginMismatchError struct{ sentence string }

func (e savedLoginMismatchError) Error() string { return e.sentence }

// PublicDetails makes the sentence the client-safe text (errorsx.Detailed).
func (e savedLoginMismatchError) PublicDetails() (code, message string) {
	return "account_login_mismatch", e.sentence
}

// IsNeedsLogin reports whether err says the switch target can be used only
// after a fresh sign-in because its saved credential is missing, signed out,
// or another account's login. A switch reports an expired target through
// SignInRequired instead. The login sentinels are not matched: a switch wraps
// the reconcile of the current account with %w, and that verdict is not
// about the target.
func IsNeedsLogin(err error) bool {
	var needsLogin needsLoginError
	var mismatch savedLoginMismatchError
	return errors.As(err, &needsLogin) || errors.As(err, &mismatch)
}

// errProviderAccountLoginExpired names the account whose OAuth session ran
// out. It is deliberately a different sentence from errProviderAccountNeedsLogin:
// nothing is missing or corrupt, the login simply reached the end of the
// ~30-day life its refresh token was issued with, and the user has done
// nothing wrong. It wraps errClaudeLoginExpired so callers can still test the
// verdict.
func errProviderAccountLoginExpired(providerName string, account provideraccounts.Account) error {
	return fmt.Errorf(
		"the %s login for %s expired; sign in to this account again to reconnect it (%w)",
		providerName,
		describeProviderAccount(account),
		errClaudeLoginExpired,
	)
}

func describeProviderAccount(account provideraccounts.Account) string {
	if account.Email != "" {
		return account.Email
	}
	if account.DisplayName != "" {
		return account.DisplayName
	}
	return account.ID
}

// mapProviderAccountLoginError restates a provider-level "this login is over"
// verdict as the account-scoped instruction the card can act on. Every other
// error passes through unchanged — only the two sentinels have a known
// recovery, and they are kept apart because the card says different things
// about a credential that vanished and a session that ended.
func mapProviderAccountLoginError(
	providerName string,
	account provideraccounts.Account,
	err error,
) error {
	if errors.Is(err, errClaudeLoginExpired) {
		return errProviderAccountLoginExpired(providerName, account)
	}
	if !errors.Is(err, errClaudeCredentialSignedOut) && !errors.Is(err, agy.ErrAuthRequired) {
		return err
	}
	return errProviderAccountNeedsLogin(providerName, account)
}

// ReorderProviderAccounts sets the order one provider's saved accounts are
// listed in. accountIDs names every saved account exactly once; a list that
// does not is a stale client and is refused with
// provideraccounts.ErrAccountOrderStale. Order is presentation only, so the
// selection and its generation are untouched.
func (m *Manager) ReorderProviderAccounts(providerName string, accountIDs []string) error {
	if m.shuttingDown() {
		return m.shutdownError()
	}
	if err := ValidateProvider(providerName); err != nil {
		return err
	}
	if !SupportsMultipleAccounts(providerName) {
		return errSingleAccountUnsupported(providerName)
	}
	if m.store == nil {
		return errors.New("provider account storage is unavailable")
	}
	m.mu.Lock()
	err := m.store.Reorder(providerName, accountIDs)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.emitProviderAccountsChanged(providerName)
	return nil
}

// SetProviderAccountAutoSwitch puts one saved account in or out of the
// provider's auto-switch pool. A saved account is in the pool until taken
// out. The selection and its generation are untouched.
func (m *Manager) SetProviderAccountAutoSwitch(providerName, accountID string, enabled bool) error {
	if m.shuttingDown() {
		return m.shutdownError()
	}
	if err := ValidateProvider(providerName); err != nil {
		return err
	}
	if !SupportsMultipleAccounts(providerName) {
		return errSingleAccountUnsupported(providerName)
	}
	if m.store == nil {
		return errors.New("provider account storage is unavailable")
	}
	m.mu.Lock()
	err := m.store.SetAutoSwitch(providerName, accountID, enabled)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if enabled {
		m.audit("put %s account %s in the auto-switch pool", providerName, accountID)
	} else {
		m.audit("took %s account %s out of the auto-switch pool", providerName, accountID)
	}
	m.emitProviderAccountsChanged(providerName)
	return nil
}

// AutoSwitchAccount is one saved account as auto-switch sees it.
type AutoSwitchAccount struct {
	ID string
	// Label is the account's email, else its display name, else its id.
	Label  string
	InPool bool
	// LoginExpired is read from the saved session deadline, not the
	// credential.
	LoginExpired bool
}

// AutoSwitchPool is one provider's selection and pool, accounts in card
// order.
type AutoSwitchPool struct {
	SelectedID string
	Accounts   []AutoSwitchAccount
}

// AutoSwitchPool reads the provider's selection and pool from saved
// metadata. It reads no credential and makes no request, so the send path
// can call it. A single-account provider lists its one account as selected
// and never in the pool: it can wait out a usage limit but never switch.
func (m *Manager) AutoSwitchPool(providerName string) AutoSwitchPool {
	multi := SupportsMultipleAccounts(providerName)
	if m.store == nil || (!multi && !IsSingleAccountProvider(providerName)) {
		return AutoSwitchPool{}
	}
	m.mu.RLock()
	view := m.store.Pool(providerName)
	m.mu.RUnlock()
	now := time.Now().UnixMilli()
	pool := AutoSwitchPool{
		SelectedID: view.ActiveAccountID,
		Accounts:   make([]AutoSwitchAccount, len(view.Accounts)),
	}
	for i, account := range view.Accounts {
		pool.Accounts[i] = AutoSwitchAccount{
			ID: account.ID,
			Label: describeProviderAccount(provideraccounts.Account{
				ID: account.ID, Email: account.Email, DisplayName: account.DisplayName,
			}),
			InPool: multi && account.AutoSwitch,
			// Zero is unknown and never expired.
			LoginExpired: account.RefreshTokenExpiresAt > 0 && account.RefreshTokenExpiresAt <= now,
		}
	}
	return pool
}

// switchKind is who chose a selection: a person, or auto-switch.
type switchKind int

const (
	manualSwitch switchKind = iota
	automaticSwitch
)

// String names the kind in audit lines.
func (k switchKind) String() string {
	if k == automaticSwitch {
		return "auto-switch"
	}
	return "switch"
}

// SwitchProviderAccount selects a saved account for the person.
func (m *Manager) SwitchProviderAccount(providerName, accountID string) (ManagedAccount, error) {
	return m.switchProviderAccount(providerName, accountID, manualSwitch)
}

// AutoSwitchProviderAccount is SwitchProviderAccount for auto-switch: it
// records the switch as automatic in the account audit log.
func (m *Manager) AutoSwitchProviderAccount(providerName, accountID string) (ManagedAccount, error) {
	return m.switchProviderAccount(providerName, accountID, automaticSwitch)
}

func (m *Manager) switchProviderAccount(
	providerName, accountID string,
	kind switchKind,
) (ManagedAccount, error) {
	if m.shuttingDown() {
		return ManagedAccount{}, m.shutdownError()
	}
	if err := ValidateProvider(providerName); err != nil {
		return ManagedAccount{}, err
	}
	if !SupportsMultipleAccounts(providerName) {
		return ManagedAccount{}, errSingleAccountUnsupported(providerName)
	}
	if m.store == nil || m.credentials == nil {
		return ManagedAccount{}, errors.New("provider account storage is unavailable")
	}
	endWork, err := m.beginWork(m.context())
	if err != nil {
		return ManagedAccount{}, err
	}
	defer endWork()
	reconcileMu := m.reconcileMutex(providerName)
	reconcileMu.Lock()
	reconcileLocked := true
	defer func() {
		if reconcileLocked {
			reconcileMu.Unlock()
		}
	}()
	// The switch decides from the reconciled canonical state and ends the
	// running uses of the outgoing account only for a switch it will make: a
	// refused or declined switch stops nothing. A use may write a refreshed
	// login as it exits, so once they have ended the switch reconciles and
	// decides again from what they left, and only that decision reads and
	// replaces the canonical credential. Only selection writers hold the
	// reconcile lock, so nothing else moves the selection in between.
	var plan switchPlan
	for drained := false; ; drained = true {
		if err := m.reconcileExternalProviderAccountWithMutexHeld(m.context(), providerName); err != nil {
			return ManagedAccount{}, fmt.Errorf("check current %s account before switch: %w", providerName, err)
		}
		m.mu.Lock()
		plan, err = m.planSwitchLocked(providerName, accountID, kind)
		if err != nil || plan.answer != nil {
			m.mu.Unlock()
			if err != nil {
				return ManagedAccount{}, err
			}
			return *plan.answer, nil
		}
		if drained {
			break
		}
		m.mu.Unlock()
		m.selectionChanging(providerName)
	}
	accountLocked := true
	defer func() {
		if accountLocked {
			m.mu.Unlock()
		}
	}()
	current, hasCurrent := plan.current, plan.hasCurrent
	target, targetCredential := plan.target, plan.targetCredential
	currentID := ""
	if hasCurrent {
		currentID = current.ID
	}
	preserveID, currentCredential, err := m.reconciledActiveCredentialLocked(
		providerName,
		currentID,
		accountID,
	)
	if err != nil {
		return ManagedAccount{}, err
	}
	if err := m.credentials.ActivateWithSnapshot(
		providerName,
		preserveID,
		accountID,
		currentCredential,
	); err != nil {
		// The write layer re-reads the target slot, so it can meet a husk the
		// pre-check above did not see. Same verdict, same instruction — not a
		// raw internal error.
		if errors.Is(err, provideraccounts.ErrSignedOutCredential) {
			return ManagedAccount{}, errProviderAccountNeedsLogin(providerName, target)
		}
		return ManagedAccount{}, fmt.Errorf("switch %s account: %w", providerName, err)
	}
	if err := m.verifyCanonicalProviderCredentialLocked(
		providerName,
		targetCredential.Bytes(),
	); err != nil {
		return ManagedAccount{}, err
	}
	account, err := m.store.Activate(providerName, accountID)
	if err != nil {
		if rollbackErr := m.rollbackProviderAccountActivation(providerName, accountID, currentID); rollbackErr != nil {
			return ManagedAccount{}, fmt.Errorf("%w (credential rollback also failed: %v)", err, rollbackErr)
		}
		return ManagedAccount{}, err
	}
	// Both accounts just had credential bytes committed for them: the incoming
	// one into the canonical store, the outgoing one into its slot. Record
	// what each says about its session deadline while the bytes are in hand.
	account = m.withRecordedLoginExpiry(account, targetCredential.Bytes())
	if currentCredential != nil {
		m.recordLoginExpiry(providerName, preserveID, currentCredential.Bytes())
	}
	binary := m.providerBinaryPath(providerName)
	m.recordCanonicalLocked(providerName, targetCredential.Bytes())
	generation := m.store.Generation(providerName)
	m.mu.Unlock()
	if kind == automaticSwitch {
		m.audit("auto-switched %s account from %s to %s", providerName, currentID, accountID)
	}
	accountLocked = false
	// Probe invalidation derives the newly active account from Manager state.
	// Keep it outside mu: taking Selection's read side while this write side is
	// held self-deadlocks, and the invalidator is an external dependency anyway.
	m.invalidateProviderAccountProbe(providerName, binary)
	info := AccountInfo(account)
	m.emitProviderAccount(providerName, account, info, generation)
	// Which card is active is part of the listing, and the per-account frame
	// above carries no `active` flag for the card that just LOST it.
	m.emitProviderAccountsChanged(providerName)
	m.applySelection(providerName, generation, currentID, account.ID)
	reconcileMu.Unlock()
	reconcileLocked = false
	return ManagedAccount{
		Account:    account,
		Active:     true,
		Generation: generation,
		AutoSwitch: m.store.AutoSwitch(providerName, account.ID),
	}, nil
}

// switchPlan is what a switch decided under mu from the reconciled state:
// an answer that changes nothing (the target is already selected, or its
// login expired), or the target and the credential to install.
type switchPlan struct {
	answer           *ManagedAccount
	current          provideraccounts.Account
	hasCurrent       bool
	target           provideraccounts.Account
	targetCredential provideraccounts.CredentialSnapshot
}

// planSwitchLocked decides a switch to accountID. A refusal is its error.
// The caller holds mu.
func (m *Manager) planSwitchLocked(providerName, accountID string, kind switchKind) (switchPlan, error) {
	current, hasCurrent := m.store.Active(providerName, time.Now())
	if hasCurrent && current.ID == accountID {
		return switchPlan{answer: &ManagedAccount{
			Account:    current,
			Active:     true,
			Generation: m.store.Generation(providerName),
			AutoSwitch: m.store.AutoSwitch(providerName, current.ID),
		}}, nil
	}
	target, exists := m.store.Get(providerName, accountID, time.Now())
	if !exists {
		return switchPlan{}, fmt.Errorf("%s account %q is not saved", providerName, accountID)
	}
	targetCredential, err := m.credentials.ReadCredentialSnapshot(
		providerName,
		accountID,
		false,
	)
	if err != nil {
		if provideraccounts.IsCredentialMissing(err) {
			return switchPlan{}, errProviderAccountNeedsLogin(providerName, target)
		}
		return switchPlan{}, fmt.Errorf(
			"read selected %s credentials: %w",
			providerName,
			err,
		)
	}
	// A husked slot is a login the provider already ended. Installing it into
	// the canonical store would retire the working account for a dead one and
	// leave the app looking signed in until the next request failed.
	if m.credentials.CredentialSignedOut(providerName, targetCredential.Bytes()) {
		m.audit(
			"refused to %s to %s account %s: its saved credential is the provider's sign-out marker",
			kind,
			providerName,
			accountID,
		)
		return switchPlan{}, errProviderAccountNeedsLogin(providerName, target)
	}
	if err := savedLoginOfAnotherAccount(providerName, target, targetCredential.Bytes()); err != nil {
		m.audit("refused to %s to %s account %s: its saved credential names another account", kind, providerName, accountID)
		return switchPlan{}, err
	}
	// An expired login is not yet a husk — the tokens are all still there —
	// but activating it hands the provider a refresh token the server will
	// reject, and the CLI answers that rejection by blanking the credential.
	// So the switch stops here instead: the account is reported as needing a
	// sign-in, and the answer says so rather than failing, because nothing
	// went wrong.
	if m.credentials.CredentialLoginExpired(providerName, targetCredential.Bytes(), time.Now()) {
		m.audit(
			"declined to %s to %s account %s: its login expired at %s",
			kind,
			providerName,
			accountID,
			describeLoginExpiry(providerName, targetCredential.Bytes()),
		)
		expired := m.withRecordedLoginExpiry(target, targetCredential.Bytes())
		return switchPlan{answer: &ManagedAccount{
			Account:        expired,
			Generation:     m.store.Generation(providerName),
			NeedsLogin:     true,
			SignInRequired: true,
			AutoSwitch:     m.store.AutoSwitch(providerName, expired.ID),
		}}, nil
	}
	return switchPlan{
		current: current, hasCurrent: hasCurrent,
		target: target, targetCredential: targetCredential,
	}, nil
}

// reconciledActiveCredentialLocked captures the credential value already
// associated with currentAccountID so activation can preserve it into that
// account's slot. Returns the account ID to preserve under — "" when there is
// nothing to preserve — paired with the snapshot, so callers thread both
// straight into ActivateWithSnapshot and cannot pass an ID without its value.
// The caller holds mu after a successful external-login
// reconciliation. Passing this exact snapshot into activation prevents a
// concurrent native login from being preserved under the stale account ID.
//
// A canonical credential the CLI blanked after a failed refresh reports
// errActiveCredentialSignedOut from the verify below and is mapped to
// "nothing to preserve" here: the outgoing slot already holds its last saved
// pair, and the husk must not overwrite it. Refusing the mutation instead
// locks the user out of every switch and delete until an external login
// replaces the file (incident 2026-08-03).
func (m *Manager) reconciledActiveCredentialLocked(
	providerName string,
	currentAccountID string,
	targetAccountID string,
) (string, *provideraccounts.CredentialSnapshot, error) {
	if currentAccountID == "" || currentAccountID == targetAccountID {
		return "", nil, nil
	}
	snapshot, err := m.verifiedActiveCredentialLocked(providerName)
	if errors.Is(err, errActiveCredentialSignedOut) || errors.Is(err, errActiveCredentialUnattributed) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	return currentAccountID, &snapshot, nil
}

// errActiveCredentialSignedOut reports that the canonical credential is the
// blank husk claude >= 2.1.219 leaves behind after a failed token refresh — a
// sign-out by the provider, not a concurrent login. Account mutations treat
// it as "no credential worth preserving" and proceed; treating it as
// interference would refuse every switch and delete forever, because nothing
// inside the app ever replaces the husk.
var errActiveCredentialSignedOut = errors.New("active provider credential was signed out by the provider")

// errActiveCredentialUnattributed reports that the canonical credential is an
// outside login reconciliation could not attribute to one saved account
// (unresolvedLoginError). Like a sign-out, it is nothing to preserve into the
// outgoing account's slot, and the account change proceeds over it.
var errActiveCredentialUnattributed = errors.New("active provider credential is an outside login no saved account is known to own")

func (m *Manager) verifiedActiveCredentialLocked(
	providerName string,
) (provideraccounts.CredentialSnapshot, error) {
	snapshot, err := m.credentials.ReadCredentialSnapshot(providerName, "", true)
	if err != nil {
		return provideraccounts.CredentialSnapshot{}, fmt.Errorf(
			"capture current %s credentials before account change: %w",
			providerName,
			err,
		)
	}
	// Checked before the record: a husk can never be the recorded credential,
	// and "changed; retry" would misdiagnose a sign-out as a concurrent login.
	if providerName == string(provider.Claude) && claude.CredentialsSignedOut(snapshot.Bytes()) {
		return provideraccounts.CredentialSnapshot{}, errActiveCredentialSignedOut
	}
	if m.canonicalRecordedLocked(providerName, snapshot.Bytes()) {
		return snapshot, nil
	}
	// An outside login reconciliation could not attribute is no account's to
	// preserve; the change installs a saved login over it, which is what the
	// unresolved verdict tells the person to do.
	if m.unresolvedLocked(providerName, snapshot.Bytes()) != nil {
		return provideraccounts.CredentialSnapshot{}, errActiveCredentialUnattributed
	}
	return provideraccounts.CredentialSnapshot{}, fmt.Errorf(
		"%s credentials changed while updating accounts; retry",
		providerName,
	)
}

// recordLoginExpiry keeps one account's stored OAuth session deadline equal to
// what the credential AO has just captured or committed for it says. Every
// place that moves credential bytes for an account calls it, so the metadata
// answer never drifts from the bytes: a login, an external adoption, a switch,
// and the usage refresh that commits a rotation.
//
// The deadline is metadata (see provideraccounts.Account), and recording it is
// NOT part of the credential transaction. The bytes are already durable by the
// time this runs; failing the user's operation because a metadata write failed
// would undo nothing and report the wrong cause, so the failure is audited and
// the operation stands. The next capture retries it.
func (m *Manager) recordLoginExpiry(
	providerName, accountID string,
	credential []byte,
) (provideraccounts.Account, bool) {
	if m.store == nil || accountID == "" {
		return provideraccounts.Account{}, false
	}
	updated, changed, err := m.store.NoteRefreshTokenExpiry(
		providerName,
		accountID,
		loginExpiresAtMillis(providerName, credential),
	)
	if err != nil {
		m.audit(
			"record %s account %s login expiry: %v",
			providerName,
			accountID,
			err,
		)
		return provideraccounts.Account{}, false
	}
	return updated, changed
}

// withRecordedLoginExpiry is recordLoginExpiry for the callers that are about
// to publish the account row, so the frame they emit carries the deadline the
// credential just supplied rather than the previous one.
func (m *Manager) withRecordedLoginExpiry(
	account provideraccounts.Account,
	credential []byte,
) provideraccounts.Account {
	if updated, changed := m.recordLoginExpiry(account.Provider, account.ID, credential); changed {
		return updated
	}
	return account
}

// describeLoginExpiry renders an account's session deadline for the audit log.
func describeLoginExpiry(providerName string, credential []byte) string {
	expiresAt := loginExpiresAtMillis(providerName, credential)
	if expiresAt <= 0 {
		return "an unreadable time"
	}
	return time.UnixMilli(expiresAt).Format(time.RFC3339)
}

func (m *Manager) probeProviderAccountAtHome(ctx context.Context, providerName, binary, home string) (provider.AccountInfo, error) {
	switch providerName {
	case string(provider.Claude):
		claudeHome, err := provider.DedicatedHome(provider.Claude, home)
		if err != nil {
			return provider.AccountInfo{}, err
		}
		return claude.ProbeAccount(ctx, m.claudeProbeConfigIn(binary, claudeHome))
	case string(provider.Codex):
		return codex.ProbeAccount(ctx, m.codexProbeConfig(
			binary,
			map[provider.ReservedEnv]string{provider.CodexHomeEnv: home},
		))
	case string(provider.Agy):
		isolated, err := agy.IsolatedHome(home)
		if err != nil {
			return provider.AccountInfo{}, err
		}
		return agy.ProbeAccount(ctx, m.agyProbeConfig(binary, isolated.Source(), m.providerCustomEnv(providerName)))
	default:
		return provider.AccountInfo{}, fmt.Errorf("unsupported provider %q", providerName)
	}
}

func (m *Manager) invalidateProviderAccountProbe(providerName, binary string) {
	if m.deps.Probes != nil {
		m.deps.Probes.Invalidate(providerName, m.providerProbeCacheKey(providerName, binary))
	}
}

// adoptCurrentProviderAccount records the account a probe identified as the
// canonical login. A probe can find another saved account's login there (an
// outside `/login` not yet reconciled); adopting it moves the selection, and
// the returned move says from where, for applySelection once mu is released.
func (m *Manager) adoptCurrentProviderAccount(
	providerName string,
	info provider.AccountInfo,
	credential *provideraccounts.CredentialSnapshot,
) (provideraccounts.Account, SignIn, selectionMove, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil || m.credentials == nil {
		return provideraccounts.Account{}, SignIn{}, selectionMove{}, nil
	}
	previous, _ := m.store.Active(providerName, time.Now())
	account, signIn, err := m.adoptCurrentProviderAccountLocked(providerName, info, credential)
	if err != nil || !signIn.Switched {
		return account, signIn, selectionMove{}, err
	}
	return account, signIn, selectionMove{
		moved: true, previousID: previous.ID, accountID: account.ID,
		generation: m.store.Generation(providerName),
	}, nil
}

// selectionMove is a change of the selected account made under mu.
type selectionMove struct {
	moved                 bool
	previousID, accountID string
	generation            uint64
}

func (m *Manager) adoptCurrentProviderAccountLocked(
	providerName string,
	info provider.AccountInfo,
	credential *provideraccounts.CredentialSnapshot,
) (_ provideraccounts.Account, _ SignIn, retErr error) {
	if credential == nil {
		return provideraccounts.Account{}, SignIn{}, nil
	}
	if IsSingleAccountProvider(providerName) {
		account, signIn, _, err := m.reconcileSingleAccountLocked(providerName, info, *credential)
		if err != nil {
			return provideraccounts.Account{}, SignIn{}, err
		}
		m.recordCanonicalLocked(providerName, credential.Bytes())
		return account, signIn, nil
	}
	// With nothing selected, adopting the login selects it: the uses running
	// on the unselected login end before its credential is checked.
	if _, hasActive := m.store.Active(providerName, time.Now()); !hasActive {
		m.selectionChanging(providerName)
	}
	if err := m.verifyCanonicalProviderCredentialLocked(
		providerName,
		credential.Bytes(),
	); err != nil {
		return provideraccounts.Account{}, SignIn{}, err
	}
	if _, hasActive := m.store.Active(providerName, time.Now()); !hasActive &&
		strings.TrimSpace(info.Email) == "" {
		reservation, err := m.reserveAccount(providerName)
		if err != nil {
			return provideraccounts.Account{}, SignIn{}, err
		}
		defer reservation.settleOnFailure(&retErr)
		accountID := reservation.ID()
		saved, err := m.credentials.CaptureAccountCredential(providerName, accountID)
		if err != nil {
			return provideraccounts.Account{}, SignIn{}, err
		}
		if err := m.credentials.WriteAccountCredential(
			providerName,
			accountID,
			credential.Bytes(),
		); err != nil {
			return provideraccounts.Account{}, SignIn{}, fmt.Errorf(
				"save existing %s credentials: %w",
				providerName,
				err,
			)
		}
		account, err := m.store.UpsertAndActivate(
			AccountFromInfo(accountID, providerName, info),
		)
		if err != nil {
			cleanupErr := m.credentials.RestoreAccountCredential(saved, credential.Bytes())
			return provideraccounts.Account{}, SignIn{}, errors.Join(err, cleanupErr)
		}
		account = m.withRecordedLoginExpiry(account, credential.Bytes())
		m.recordCanonicalLocked(providerName, credential.Bytes())
		return account, SignIn{Provider: providerName, Account: account, Added: true, Active: true}, nil
	}
	account, signIn, _, err := m.reconcileObservedAccountLocked(
		providerName,
		info,
		*credential,
	)
	var unresolved unresolvedLoginError
	if errors.As(err, &unresolved) {
		m.markUnresolvedLocked(providerName, credential.Bytes(), err)
		return provideraccounts.Account{}, SignIn{}, err
	}
	if err != nil {
		return provideraccounts.Account{}, SignIn{}, err
	}
	m.recordCanonicalLocked(providerName, credential.Bytes())
	return account, signIn, nil
}

func (m *Manager) adoptCanonicalProviderAccountLocked(providerName, binary string) (_ SignIn, retErr error) {
	if _, ok := m.store.Active(providerName, time.Now()); ok {
		return SignIn{}, nil
	}
	// Identifying an expired login costs it: the probe is a CLI start, the CLI
	// starts by refreshing, and that refresh answers invalid_grant and blanks
	// the credential. There is nothing here worth adopting anyway — whatever
	// is in the canonical store needs a fresh sign-in, which is what the
	// caller is on its way to running. Same shape as the husk case in
	// reconcileExternalProviderAccountWithMutexHeld: not an error, because
	// refusing here would lock the user out of the very sign-in that repairs
	// it.
	if expired, err := m.canonicalLoginExpired(providerName); err != nil {
		return SignIn{}, err
	} else if expired {
		m.audit(
			"skipped adopting the canonical %s login: its login has expired and probing it would sign it out",
			providerName,
		)
		return SignIn{}, nil
	}
	// mu is held here, and nothing is selected to attribute the credential
	// to, so it is asked about directly.
	info, credential, err := m.runStableAccountProbe(
		m.context(),
		providerName,
		m.canonicalProviderAccountProbe(providerName, binary),
		m.identifyClaudeCredential,
	)
	if err != nil {
		return SignIn{}, err
	}
	if credential == nil {
		return SignIn{}, nil
	}
	// Nothing is selected, so adopting the login selects it.
	m.selectionChanging(providerName)
	if err := m.verifyCanonicalProviderCredentialLocked(
		providerName,
		credential.Bytes(),
	); err != nil {
		return SignIn{}, err
	}
	// Resolve the account ID before writing the credential. A canonical
	// login we are adopting may already be saved under this identity from
	// an earlier session; minting a fresh ID here would put the credential
	// in a slot the metadata never references, leaving the real account on
	// a stale credential.
	m.backfillCodexOrgIDs(providerName, info.Email)
	existing, found, err := m.findAccountByObservedIdentity(providerName, info)
	if err != nil {
		return SignIn{}, fmt.Errorf(
			"resolve current %s login %s against saved accounts: %w",
			providerName,
			DescribeObservedAccount(info),
			err,
		)
	}
	accountID := existing.ID
	if !found {
		reservation, err := m.reserveAccount(providerName)
		if err != nil {
			return SignIn{}, err
		}
		defer reservation.settleOnFailure(&retErr)
		accountID = reservation.ID()
	}
	saved, err := m.credentials.CaptureAccountCredential(providerName, accountID)
	if err != nil {
		return SignIn{}, err
	}
	restore := func() {
		if cleanupErr := m.credentials.RestoreAccountCredential(saved, credential.Bytes()); cleanupErr != nil {
			log.Printf("provider accounts: restore adoption credential: %v", cleanupErr)
		}
	}
	if err := m.credentials.WriteAccountCredential(
		providerName,
		accountID,
		credential.Bytes(),
	); err != nil {
		restore()
		return SignIn{}, err
	}
	account, err := m.store.UpsertAndActivate(AccountFromInfo(accountID, providerName, info))
	if err != nil {
		restore()
		return SignIn{}, err
	}
	account = m.withRecordedLoginExpiry(account, credential.Bytes())
	m.recordCanonicalLocked(providerName, credential.Bytes())
	return SignIn{Provider: providerName, Account: account, Added: !found, Active: true}, nil
}

// rollbackProviderAccountActivation reinstates currentID's credential as
// canonical after a failed activation. canonicalHolderID names the account
// whose credential the canonical store holds at this moment (the activation
// that is being unwound), so Activate can preserve those bytes — including
// any rotation a live CLI performed since — into that account's slot instead
// of destroying them. Pass "" when canonical holds nothing attributable.
func (m *Manager) rollbackProviderAccountActivation(providerName, canonicalHolderID, currentID string) error {
	if currentID != "" {
		return m.credentials.Activate(providerName, canonicalHolderID, currentID)
	}
	return m.credentials.RemoveActive(providerName)
}

func (m *Manager) publishUsageError(providerName, accountID string, err error) {
	if m.deps.Accounts != nil {
		m.deps.Accounts.PublishUsageError(providerName, accountID, err)
	}
}
