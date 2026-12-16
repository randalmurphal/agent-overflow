package provideraccountapp

import (
	"errors"
	"fmt"
	"time"

	"agent-overflow/internal/provideraccounts"
)

// RemoveProviderAccount deletes one saved native login. Removing the selected
// account activates the next card in display order; removing the final account
// clears the provider's canonical credential. Existing Codex processes retain
// cached authentication until the normal safe reconnect-on-send gate.
func (m *Manager) RemoveProviderAccount(providerName, accountID string) error {
	if m.shuttingDown() {
		return m.shutdownError()
	}
	if err := ValidateProvider(providerName); err != nil {
		return err
	}
	if !SupportsMultipleAccounts(providerName) {
		return errSingleAccountUnsupported(providerName)
	}
	if m.store == nil || m.credentials == nil {
		return errors.New("provider account storage is unavailable")
	}
	endWork, err := m.beginWork(m.context())
	if err != nil {
		return err
	}
	defer endWork()
	reconcileMu := m.reconcileMutex(providerName)
	reconcileMu.Lock()
	defer reconcileMu.Unlock()
	// Removing the selected account moves the selection: its uses end
	// before the check below reads the canonical credential.
	if active, ok := m.store.Active(providerName, time.Now()); ok && active.ID == accountID {
		m.selectionChanging(providerName)
	}
	state, err := m.reconcileSelectedLoginWithMutexHeld(m.context(), providerName)
	if err != nil {
		return fmt.Errorf("check current %s account before removal: %w", providerName, err)
	}

	m.mu.Lock()
	accountLocked := true
	defer func() {
		if accountLocked {
			m.mu.Unlock()
		}
	}()

	accounts := m.store.List(providerName, time.Now())
	removeIndex := -1
	for i := range accounts {
		if accounts[i].ID == accountID {
			removeIndex = i
			break
		}
	}
	if removeIndex < 0 {
		return fmt.Errorf("%s account %q is not saved", providerName, accountID)
	}
	active, removingActive := m.store.Active(providerName, time.Now())
	removingActive = removingActive && active.ID == accountID

	var replacement provideraccounts.Account
	var replacementCredential provideraccounts.CredentialSnapshot
	if removingActive && len(accounts) > 1 {
		// The next card in display order inherits the selection — skipping any
		// slot the provider signed out. Activating a husk can only be refused,
		// and refusing here is a lockout: the user could not remove the active
		// account until they first repaired an unrelated dead one. When no
		// usable replacement exists, removal signs the provider out, exactly
		// as removing the final account does.
		for offset := 1; offset < len(accounts); offset++ {
			candidate := accounts[(removeIndex+offset)%len(accounts)]
			slot, err := m.credentials.ReadCredentialSnapshot(providerName, candidate.ID, false)
			if provideraccounts.IsCredentialMissing(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read replacement %s credentials: %w", providerName, err)
			}
			if m.credentials.CredentialSignedOut(providerName, slot.Bytes()) ||
				m.credentials.CredentialLoginExpired(providerName, slot.Bytes(), time.Now()) ||
				savedLoginOfAnotherAccount(providerName, candidate, slot.Bytes()) != nil {
				continue
			}
			replacement, replacementCredential = candidate, slot
			break
		}
	}

	change := state.activation(accountID, replacement.ID, replacementCredential)
	if removingActive {
		if err := m.credentials.ApplyActivation(providerName, change); err != nil {
			return fmt.Errorf("change active %s login during removal: %w", providerName, err)
		}
		if replacement.ID != "" {
			if err := m.verifyCanonicalProviderCredentialLocked(providerName, replacementCredential.Bytes()); err != nil {
				return err
			}
		}
	}

	undo, err := m.credentials.RemoveSavedLogin(providerName, accountID)
	if err != nil {
		err = fmt.Errorf("remove saved %s credentials: %w", providerName, err)
	} else {
		err = m.store.Remove(providerName, accountID, replacement.ID)
	}
	if err != nil {
		if undo != nil {
			if restoreErr := undo(); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore saved credentials: %w", restoreErr))
			}
		}
		if removingActive {
			if restoreErr := m.rollbackProviderAccountActivation(providerName, change); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore active credentials: %w", restoreErr))
			}
		}
		return err
	}

	binary := m.providerBinaryPath(providerName)
	if removingActive {
		if replacement.ID == "" {
			m.forgetCanonicalLocked(providerName)
		} else {
			m.recordCanonicalLocked(providerName, replacementCredential.Bytes())
		}
	}
	generation := m.store.Generation(providerName)
	m.mu.Unlock()
	accountLocked = false
	m.invalidateProviderAccountProbe(providerName, binary)
	m.forgetRateLimits(providerName, accountID)
	// A rotation kept for this account's next sweep ends with the account.
	// The removal stands either way; a failure leaves the entry for a later
	// sweep and is recorded where a person can find it.
	if err := m.credentials.ForgetAccountEphemerals(providerName, accountID, time.Now()); err != nil {
		m.audit("could not forget the kept temporary %s homes of removed account %s: %v", providerName, accountID, err)
	}
	// BEFORE the branch, not inside it: removing an account that was not the
	// active one took every early return below and published nothing at all,
	// so the card stayed on every other client's Settings screen until reload.
	m.emitProviderAccountsChanged(providerName)

	if !removingActive {
		return nil
	}
	if replacement.ID == "" {
		m.emitProviderAccountCleared(providerName, generation)
		m.applySelection(providerName, generation, accountID, "")
		return nil
	}
	m.emitProviderAccount(
		providerName,
		replacement,
		AccountInfo(replacement),
		generation,
	)
	m.applySelection(providerName, generation, accountID, replacement.ID)
	return nil
}
