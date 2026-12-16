package provideraccountapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
)

// A dedicated account's login comes from the same sign-in a pooled one does
// (loginsession.go): the provider signs in inside a temporary home, and
// what it wrote there is identified. Then, instead of adoption into the
// pool (adoptLogin), the login is installed into the account's own home
// (installDedicatedLogin): a new account is reserved, created and saved,
// and an account signing in again has its login replaced, only when the new
// one is the same user on the same organization or workspace.

// ErrDedicatedAccountSigningIn refuses a use of a dedicated account that is
// signing in again.
var ErrDedicatedAccountSigningIn = errors.New("this dedicated account is signing in again")

// ErrDedicatedLoginNotWritten reports a dedicated sign-in whose login was
// not written: the account's home still holds what it held.
var ErrDedicatedLoginNotWritten = errors.New("the dedicated login was not written")

// ErrDedicatedLoginUnconfirmed reports a dedicated sign-in whose login was
// written and could not be read back as written.
var ErrDedicatedLoginUnconfirmed = errors.New("the dedicated login was written but could not be confirmed")

// ErrDedicatedLoginUnknown reports a dedicated sign-in whose write failed
// and whose home could not be read: whether the login was written is not
// known.
var ErrDedicatedLoginUnknown = errors.New("it could not be confirmed whether the dedicated login was written")

// errDedicatedAttemptAdopted refuses adopting a dedicated account's sign-in
// into the pool.
var errDedicatedAttemptAdopted = errors.New("a dedicated account's sign-in is installed in its own home, never adopted into the pool")

// dedicatedLogin is the dedicated account a sign-in installs its login
// into: a new one with label when accountID is empty, or accountID signing
// in again.
type dedicatedLogin struct {
	accountID string
	label     string
}

// StartDedicatedLogin begins a sign-in whose login becomes a new dedicated
// account of providerName named label. It runs like StartProviderLogin and
// shares its one sign-in per provider.
func (m *Manager) StartDedicatedLogin(providerName, label string, method LoginMethod) (LoginState, error) {
	return m.startLogin(providerName, method, &dedicatedLogin{label: strings.TrimSpace(label)})
}

// SignInDedicatedAgain begins a sign-in that replaces the login of
// providerName's dedicated account accountID with a new one of the same
// user and organization or workspace.
func (m *Manager) SignInDedicatedAgain(providerName, accountID string, method LoginMethod) (LoginState, error) {
	if !provider.CapabilitiesForProvider(providerName).DedicatedAccounts {
		return IdleLoginState(providerName), fmt.Errorf("%s: %w", providerName, provideraccounts.ErrNoDedicatedAccounts)
	}
	if !m.available() {
		return IdleLoginState(providerName), errors.New("provider account storage is unavailable")
	}
	if _, err := m.liveDedicated(providerName, accountID); err != nil {
		return IdleLoginState(providerName), err
	}
	return m.startLogin(providerName, method, &dedicatedLogin{accountID: accountID})
}

// landLogin saves what a finished sign-in produced: a dedicated account's
// login is installed in its home, any other is adopted into the pool.
func (m *Manager) landLogin(ctx context.Context, attempt *loginAttempt) error {
	if attempt.dedicated != nil {
		_, err := m.installDedicatedLogin(ctx, attempt)
		return err
	}
	_, err := m.adoptLogin(ctx, attempt)
	return err
}

// dedicatedIdentity is the identity the installed login itself carries,
// both fields from its bytes: a Codex login's email and workspace from its
// id token, a Claude login's email and organization from the profile its
// own access token answers. Both must be known: a login that names less,
// as one of a provider with no such read does, cannot be told from another
// account's and is refused.
func (m *Manager) dedicatedIdentity(ctx context.Context, providerName string, credential []byte) (provideraccounts.Identity, error) {
	info, isCodex := codexLoginIdentity(providerName, credential)
	if !isCodex {
		var err error
		if info, err = m.signInIdentity(ctx, providerName, provider.AccountInfo{}, credential); err != nil {
			return provideraccounts.Identity{}, err
		}
	}
	identity := provideraccounts.IdentityFromInfo(info)
	if identity.Email == "" || identity.OrgID == "" {
		return identity, fmt.Errorf("the %s login names no email or no %s, so it cannot be a dedicated account", providerLabel(providerName), loginOrgUnit(providerName))
	}
	return identity, nil
}

// sameDedicatedIdentity reports whether identity is account's: the same
// email and the same organization or workspace, both known.
func sameDedicatedIdentity(account provideraccounts.DedicatedAccount, identity provideraccounts.Identity) bool {
	return account.Email != "" && account.OrgID != "" &&
		strings.EqualFold(strings.TrimSpace(account.Email), identity.Email) && account.OrgID == identity.OrgID
}

// installDedicatedLogin identifies the login a dedicated sign-in produced
// and installs it in its account's home. ctx is the sign-in's: it is checked
// once more under the dedicated lock, the commit point, so a sign-in that
// ended before it saves nothing.
func (m *Manager) installDedicatedLogin(ctx context.Context, attempt *loginAttempt) (provideraccounts.DedicatedAccount, error) {
	providerName := attempt.provider
	verifyFailed := func(err error) (provideraccounts.DedicatedAccount, error) {
		if ctx.Err() != nil {
			return provideraccounts.DedicatedAccount{}, context.Cause(ctx)
		}
		return provideraccounts.DedicatedAccount{}, err
	}
	if _, err := m.probeSignInHome(ctx, attempt); err != nil {
		return verifyFailed(err)
	}
	login, err := m.credentials.ReadEphemeralCredential(attempt.home)
	if err != nil {
		return provideraccounts.DedicatedAccount{}, fmt.Errorf("capture %s login credentials: %w", providerName, err)
	}
	identity, err := m.dedicatedIdentity(ctx, providerName, login.Bytes())
	if err != nil {
		return verifyFailed(fmt.Errorf("verify %s login: %w", providerName, err))
	}
	if err := attempt.cleanup(); err != nil {
		return provideraccounts.DedicatedAccount{}, err
	}
	endWork, err := m.beginDedicatedWork(ctx, providerName)
	if err != nil {
		return verifyFailed(err)
	}
	defer endWork()
	if attempt.dedicated.accountID == "" {
		return m.addDedicatedLogin(ctx, providerName, attempt.dedicated.label, identity, login.Bytes(), verifyFailed)
	}
	return m.replaceDedicatedLogin(ctx, providerName, attempt.dedicated.accountID, identity, login.Bytes(), verifyFailed)
}

// addDedicatedLogin saves login as a new dedicated account: its id is
// reserved, its home created and the login written and read back before the
// record is saved. A failure deletes what it made and settles the
// reservation; a crash leaves the reservation to the boot settle.
func (m *Manager) addDedicatedLogin(
	ctx context.Context,
	providerName, label string,
	identity provideraccounts.Identity,
	login []byte,
	verifyFailed func(error) (provideraccounts.DedicatedAccount, error),
) (provideraccounts.DedicatedAccount, error) {
	unlock, err := m.takeDedicatedLock(ctx, providerName)
	if err != nil {
		return verifyFailed(err)
	}
	defer unlock()
	// The commit point: from here the sign-in is saved whole or not at all.
	if ctx.Err() != nil {
		return verifyFailed(nil)
	}
	for _, account := range m.store.LiveDedicated(providerName) {
		if sameDedicatedIdentity(account, identity) {
			return provideraccounts.DedicatedAccount{}, fmt.Errorf("%s is already a dedicated %s account; sign in again on it instead", identity.Email, providerLabel(providerName))
		}
	}
	homeOf := func(accountID string) (string, error) { return m.credentials.DedicatedHomeDir(providerName, accountID) }
	accountID, err := m.store.ReserveDedicatedHome(providerName, homeOf)
	if err != nil {
		return provideraccounts.DedicatedAccount{}, err
	}
	account, err := m.saveDedicatedLogin(ctx, providerName, accountID, label, identity, login)
	if err != nil {
		remove := func(id string) error { return m.credentials.RemoveDedicatedHome(providerName, id) }
		if _, settleErr := m.store.SettleDedicatedReservations(providerName, homeOf, remove); settleErr != nil {
			return provideraccounts.DedicatedAccount{}, fmt.Errorf("%w (its home stays until the next start: %v)", err, settleErr)
		}
		return provideraccounts.DedicatedAccount{}, err
	}
	m.audit("added %s dedicated account %s", providerName, accountID)
	return account, nil
}

// saveDedicatedLogin creates accountID's home, installs login in it, and
// saves the account. The caller holds the dedicated lock.
func (m *Manager) saveDedicatedLogin(ctx context.Context, providerName, accountID, label string, identity provideraccounts.Identity, login []byte) (provideraccounts.DedicatedAccount, error) {
	if err := m.credentials.CreateDedicatedHome(providerName, accountID); err != nil {
		return provideraccounts.DedicatedAccount{}, err
	}
	if err := m.writeDedicatedLogin(ctx, providerName, accountID, login); err != nil {
		return provideraccounts.DedicatedAccount{}, err
	}
	return m.store.AddDedicated(providerName, provideraccounts.DedicatedAccount{
		ID: accountID, Email: identity.Email, OrgID: identity.OrgID, Label: label,
	})
}

// replaceDedicatedLogin installs login as the login of accountID, an
// account signing in again, only when it is the account's user on its
// organization or workspace. It holds the account while it writes: new uses
// are refused and the ones in flight are waited for. A failed write's error
// says whether the login was written (writeDedicatedLogin).
func (m *Manager) replaceDedicatedLogin(
	ctx context.Context,
	providerName, accountID string,
	identity provideraccounts.Identity,
	login []byte,
	verifyFailed func(error) (provideraccounts.DedicatedAccount, error),
) (provideraccounts.DedicatedAccount, error) {
	check := func() (provideraccounts.DedicatedAccount, error) {
		account, err := m.liveDedicated(providerName, accountID)
		if err != nil {
			return account, err
		}
		if !sameDedicatedIdentity(account, identity) {
			return account, fmt.Errorf("the %s login is %s, not %s, the dedicated account signing in again",
				providerLabel(providerName), describeDedicatedIdentity(providerName, identity.Email, identity.OrgID),
				describeDedicatedIdentity(providerName, account.Email, account.OrgID))
		}
		return account, nil
	}
	if _, err := check(); err != nil {
		return provideraccounts.DedicatedAccount{}, err
	}
	endChange, err := m.beginDedicatedChange(ctx, providerName, accountID, ErrDedicatedAccountSigningIn)
	if err != nil {
		return verifyFailed(err)
	}
	defer endChange()
	unlock, err := m.takeDedicatedLock(ctx, providerName)
	if err != nil {
		return verifyFailed(err)
	}
	defer unlock()
	// The commit point.
	if ctx.Err() != nil {
		return verifyFailed(nil)
	}
	account, err := check()
	if err != nil {
		return provideraccounts.DedicatedAccount{}, err
	}
	// A failed write can still have replaced the login. Retire the
	// cached session generation before admitting another use.
	err = m.writeDedicatedLogin(ctx, providerName, accountID, login)
	m.dedicatedHoldsMu.Lock()
	m.dedicatedHoldLocked(dedicatedHoldKey{providerName, accountID}).generation++
	m.dedicatedHoldsMu.Unlock()
	if err != nil {
		return provideraccounts.DedicatedAccount{}, err
	}
	m.audit("signed %s dedicated account %s in again", providerName, accountID)
	return account, nil
}

// writeDedicatedLogin writes login into accountID's home and reads it back.
// Its error says what happened, by what the home holds after the write:
// ErrDedicatedLoginNotWritten when the write failed and the home holds no
// login or another one, ErrDedicatedLoginUnknown when the write failed and
// the home could not be read, and ErrDedicatedLoginUnconfirmed otherwise. A
// write can fail after it replaced the login (its directory sync). It runs
// past the sign-in's commit point, so the sign-in's end does not cut the
// read-back.
func (m *Manager) writeDedicatedLogin(ctx context.Context, providerName, accountID string, login []byte) error {
	writeErr := m.credentials.WriteDedicatedCredential(providerName, accountID, login)
	written, readErr := m.credentials.ReadDedicatedCredential(context.WithoutCancel(ctx), providerName, accountID)
	holdsLogin := readErr == nil && bytes.Equal(written.Bytes(), login)
	if writeErr == nil && holdsLogin {
		return nil
	}
	holdsOther := !holdsLogin && (readErr == nil || provideraccounts.IsCredentialMissing(readErr))
	if writeErr != nil && holdsOther {
		return fmt.Errorf("%w: %s: %w", ErrDedicatedLoginNotWritten, providerName, writeErr)
	}
	if writeErr != nil && !holdsLogin {
		return fmt.Errorf("%w: %s: %w", ErrDedicatedLoginUnknown, providerName, errors.Join(writeErr, readErr))
	}
	if readErr == nil && !holdsLogin {
		readErr = errors.New("the login read back is not the one written")
	}
	return fmt.Errorf("%w: %s: %w", ErrDedicatedLoginUnconfirmed, providerName, errors.Join(writeErr, readErr))
}

// describeDedicatedIdentity names a login as "email (organization id)".
func describeDedicatedIdentity(providerName, email, orgID string) string {
	return fmt.Sprintf("%s (%s %s)", email, loginOrgUnit(providerName), orgID)
}
