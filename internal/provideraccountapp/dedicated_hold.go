package provideraccountapp

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
)

// The hold of a dedicated account orders the work that runs on its login
// against a change of that login: a removal now, a sign-in later.
//
// A use (UseDedicatedHome) is the work: a session start holds one until the
// session is registered, so a change that holds the account finds every
// session of it already registered. A change (beginDedicatedChange) refuses
// new uses with its reason and waits for the ones in flight. A session's
// provider process keeps the account held (HoldForSession) until it has
// exited, so a removal, once it has ended the sessions it found, waits for
// every process still running on the login. Asking for a
// use never waits, so a caller holding a thread lock can ask, and a change
// may take thread locks while it holds the account.
//
// The hold's mutex is a leaf: nothing is locked under it, and nobody waits
// on a channel or a context while holding it.

// ErrDedicatedAccountRemoving refuses a use of a dedicated account that is
// being removed.
var ErrDedicatedAccountRemoving = errors.New("this dedicated account is being removed")

// errDedicatedAccountChanging refuses a change of a dedicated account that
// another change holds.
var errDedicatedAccountChanging = errors.New("this dedicated account is already changing; try again")

// dedicatedHold is one dedicated account's hold.
type dedicatedHold struct {
	// uses counts the uses in flight.
	uses int
	// generation separates app-servers across a new sign-in to the same account.
	generation uint64
	// changing is the reason of the change that holds the account, nil
	// while none does.
	changing error
	// idle, set while a change waits for the uses in flight, is closed when
	// the last one ends.
	idle chan struct{}
	// sessions counts the sessions whose provider process may still run.
	sessions int
	// closed, set while a removal waits for those sessions, is closed when
	// the last one ends.
	closed chan struct{}
}

type dedicatedHoldKey struct{ provider, accountID string }

// DedicatedUse is one use of a dedicated account's home: a change of the
// account's login waits until it is released. Release is idempotent.
type DedicatedUse struct {
	Provider  string
	AccountID string
	Home      provider.Home
	Selection Selection
	once      sync.Once
	release   func()
	keep      func() func()
}

// Release ends the use.
func (u *DedicatedUse) Release() {
	if u == nil {
		return
	}
	u.once.Do(u.release)
}

// HoldForSession keeps the account held for the session this use starts,
// past the use's release, until the returned release, which the session's
// owner calls once the session's provider process has exited.
// It is never refused: the use admitted the session. The release is
// idempotent.
func (u *DedicatedUse) HoldForSession() (release func()) {
	return u.keep()
}

// awaitDedicatedSessions waits until no session of providerName's dedicated
// account accountID may still run, or for ctx.
func (m *Manager) awaitDedicatedSessions(ctx context.Context, providerName, accountID string) error {
	m.dedicatedHoldsMu.Lock()
	hold := m.dedicatedHoldLocked(dedicatedHoldKey{providerName, accountID})
	if hold.sessions == 0 {
		m.dedicatedHoldsMu.Unlock()
		return nil
	}
	if hold.closed == nil {
		hold.closed = make(chan struct{})
	}
	closed := hold.closed
	m.dedicatedHoldsMu.Unlock()
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) dedicatedHoldLocked(key dedicatedHoldKey) *dedicatedHold {
	if m.dedicatedHolds == nil {
		m.dedicatedHolds = make(map[dedicatedHoldKey]*dedicatedHold)
	}
	hold, ok := m.dedicatedHolds[key]
	if !ok {
		hold = &dedicatedHold{}
		m.dedicatedHolds[key] = hold
	}
	return hold
}

// UseDedicatedHome admits one use of providerName's dedicated account
// accountID and returns its home. It never waits: while the account is
// changing it is refused with the change's reason, and an account that does
// not exist or was removed is refused; nothing falls back to the pool. The
// caller releases the use when the work no longer needs the login to stay
// as it was admitted.
func (m *Manager) UseDedicatedHome(providerName, accountID string) (*DedicatedUse, error) {
	if !provider.CapabilitiesForProvider(providerName).DedicatedAccounts {
		return nil, fmt.Errorf("%s: %w", providerName, provideraccounts.ErrNoDedicatedAccounts)
	}
	if !m.available() {
		return nil, errors.New("provider account storage is unavailable")
	}
	key := dedicatedHoldKey{providerName, accountID}
	m.dedicatedHoldsMu.Lock()
	hold := m.dedicatedHoldLocked(key)
	if hold.changing != nil {
		reason := hold.changing
		m.dedicatedHoldsMu.Unlock()
		return nil, fmt.Errorf("%s dedicated account %s: %w", providerName, accountID, reason)
	}
	hold.uses++
	generation := hold.generation
	m.dedicatedHoldsMu.Unlock()
	use := &DedicatedUse{Provider: providerName, AccountID: accountID}
	use.keep = func() func() {
		m.dedicatedHoldsMu.Lock()
		hold.sessions++
		m.dedicatedHoldsMu.Unlock()
		return sync.OnceFunc(func() {
			m.dedicatedHoldsMu.Lock()
			defer m.dedicatedHoldsMu.Unlock()
			hold.sessions--
			if hold.sessions == 0 && hold.closed != nil {
				close(hold.closed)
				hold.closed = nil
			}
		})
	}
	use.release = func() {
		m.dedicatedHoldsMu.Lock()
		defer m.dedicatedHoldsMu.Unlock()
		hold.uses--
		if hold.uses == 0 && hold.idle != nil {
			close(hold.idle)
			hold.idle = nil
		}
	}
	// Counted first and checked after, so a change that begins after the
	// count waits for this use, and one that ended before it has marked the
	// account removed, which the check reads.
	home, account, err := m.dedicatedHome(providerName, accountID)
	if err != nil {
		use.Release()
		return nil, err
	}
	use.Home = home
	use.Selection = Selection{AccountID: accountID, Generation: generation, Account: provider.AccountInfo{Email: account.Email, OrgID: account.OrgID}}
	return use, nil
}

// beginDedicatedChange holds providerName's dedicated account accountID for
// a change whose uses are refused with reason. It waits for the uses in
// flight to end, or for ctx; another change holding the account is refused.
// end releases the hold.
func (m *Manager) beginDedicatedChange(ctx context.Context, providerName, accountID string, reason error) (end func(), err error) {
	key := dedicatedHoldKey{providerName, accountID}
	m.dedicatedHoldsMu.Lock()
	hold := m.dedicatedHoldLocked(key)
	if hold.changing != nil {
		m.dedicatedHoldsMu.Unlock()
		return nil, fmt.Errorf("%s dedicated account %s: %w", providerName, accountID, errDedicatedAccountChanging)
	}
	hold.changing = reason
	var idle chan struct{}
	if hold.uses > 0 {
		idle = make(chan struct{})
		hold.idle = idle
	}
	m.dedicatedHoldsMu.Unlock()
	end = func() {
		m.dedicatedHoldsMu.Lock()
		defer m.dedicatedHoldsMu.Unlock()
		hold.changing = nil
		hold.idle = nil
	}
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			end()
			return nil, ctx.Err()
		}
	}
	return end, nil
}
