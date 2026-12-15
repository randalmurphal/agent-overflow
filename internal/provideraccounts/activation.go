package provideraccounts

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"agent-overflow/internal/atomicfile"
)

// This file owns the mutations that move a credential between the canonical
// native store and a saved slot: activation, sign-out, and slot removal. The
// storage primitives they compose live in credentials.go.

// Activation pairs each decision with the exact login it was made about.
// Current may be absent or unattributed. Only a verified owner gets a
// PreserveID. An empty TargetID signs out.
type Activation struct {
	Current    CredentialSnapshot
	PreserveID string
	TargetID   string
	Target     CredentialSnapshot
}

var ErrCredentialChanged = errors.New("provider credentials changed during account activation, retry")

// ApplyActivation checks both inputs under the locks that exclude writers.
// A new canonical login could be a refresh or a different person. Only
// reconciliation outside these locks can attribute it.
func (c *Credentials) ApplyActivation(providerName string, a Activation) (retErr error) {
	if !supportsMultiAccountSlots(providerName) {
		return fmt.Errorf("%w (%s)", ErrSingleAccountProvider, providerName)
	}
	if (a.TargetID == "") != (len(a.Target.Bytes()) == 0) {
		return errors.New("provideraccounts: selected account and credential must be supplied together")
	}
	if a.TargetID != "" && c.credentialSignedOut(providerName, a.Target.Bytes()) {
		return fmt.Errorf("%w (%s)", ErrSignedOutCredential, providerName)
	}
	// If an outside login replaces Current during the wait this may be
	// its owner's last copy. Only preserve the bytes reconciliation named.
	if a.PreserveID != "" && a.PreserveID != a.TargetID && len(a.Current.Bytes()) > 0 && !c.credentialSignedOut(providerName, a.Current.Bytes()) {
		if err := c.WriteAccountCredential(providerName, a.PreserveID, a.Current.Bytes()); err != nil {
			return fmt.Errorf("provideraccounts: preserve current account: %w", err)
		}
	}
	paths, err := c.Paths(providerName)
	if err != nil {
		return err
	}
	release, err := c.lockCredentialWrite(providerName, paths.SharedHome)
	if err != nil {
		return err
	}
	defer release()

	if a.TargetID != "" {
		lock, err := c.lockSlot(providerName, a.TargetID)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, releaseSlot(lock)) }()
		selected, err := c.ReadCredentialSnapshot(providerName, a.TargetID, false)
		if err != nil {
			return fmt.Errorf("provideraccounts: read selected credentials: %w", err)
		}
		if !bytes.Equal(selected.Bytes(), a.Target.Bytes()) {
			return ErrCredentialChanged
		}
	}
	current, err := c.readCredentialAt(providerName, paths.SharedHome, true)
	if err != nil && !IsCredentialMissing(err) {
		return fmt.Errorf("provideraccounts: recheck active credentials: %w", err)
	}
	if !bytes.Equal(current.Bytes(), a.Current.Bytes()) {
		return ErrCredentialChanged
	}

	if a.PreserveID != a.TargetID || a.TargetID == "" {
		if err := c.retireProviderIdentity(providerName); err != nil {
			return err
		}
	}
	if a.TargetID == "" {
		return c.removeActiveLocked(providerName, paths)
	}
	return c.storeActiveCredentialLocked(providerName, paths, a.Target.Bytes())
}

func (c *Credentials) removeActiveLocked(providerName string, paths ProviderPaths) error {
	if kc, ok := c.keychainFor(providerName); ok {
		return kc.remove(paths.SharedHome, true)
	}
	activePath, err := c.ActiveCredentialPath(providerName)
	if err != nil {
		return err
	}
	info, err := os.Lstat(activePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("provideraccounts: inspect active credentials: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("provideraccounts: active credential path %s is not a regular file", activePath)
	}
	if err := os.Remove(activePath); err != nil {
		return fmt.Errorf("provideraccounts: remove active credentials: %w", err)
	}
	return nil
}

// RemoveAccount deletes one saved credential slot. The validated account ID
// and non-symlink managed root confine removal to Agent Overflow's own storage.
// It holds the slot lock, so no slot write lands inside the removal and an
// adoption that waited on it finds the slot gone.
func (c *Credentials) RemoveAccount(providerName, accountID string) (retErr error) {
	if _, err := c.accountDirectory(providerName, accountID); err != nil {
		return err
	}
	lock, err := c.lockSlot(providerName, accountID)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, releaseSlot(lock)) }()
	return c.removeAccountLocked(providerName, accountID)
}

// removeAccountLocked is RemoveAccount for a caller holding the slot lock.
func (c *Credentials) removeAccountLocked(providerName, accountID string) (retErr error) {
	paths, err := c.Paths(providerName)
	if err != nil {
		return err
	}
	accountDir, err := c.accountDirectory(providerName, accountID)
	if err != nil {
		return err
	}
	if kc, ok := c.keychainFor(providerName); ok {
		if err := kc.remove(accountDir, false); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(paths.SharedHome)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("provideraccounts: open %s home for account removal: %w", providerName, err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("provideraccounts: close %s home after account removal: %w", providerName, err))
		}
	}()
	if err := root.RemoveAll(filepath.Join(accountDirectoryName, accountID)); err != nil {
		return fmt.Errorf("provideraccounts: remove saved account credentials: %w", err)
	}
	// The removal is durable before the caller clears any record of the
	// slot (a reservation, an account row), already-absent slot included:
	// another process's removal may not have been synced.
	if _, err := root.Lstat(accountDirectoryName); err == nil {
		if err := atomicfile.SyncRootDir(root, accountDirectoryName); err != nil {
			return fmt.Errorf("provideraccounts: make the %s slot removal durable: %w", providerName, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("provideraccounts: inspect managed account root: %w", err)
	}
	return c.removeConsumedMarker(providerName, accountID)
}

// RemoveAllAccountSlots deletes all Agent Overflow-owned slot, lock, and
// ephemeral-registry directories under providerName's shared home without
// touching the provider's native credential file or OS Keychain. Used on boot
// to clean up legacy multi-account artifacts for single-account providers.
func (c *Credentials) RemoveAllAccountSlots(providerName string) error {
	paths, err := c.Paths(providerName)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(paths.SharedHome)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("provideraccounts: open %s home for legacy slot cleanup: %w", providerName, err)
	}
	defer func() { _ = root.Close() }()
	var errs []error
	for _, dir := range []string{accountDirectoryName, accountLockDirectoryName, ephemeralRegistryDirName} {
		if err := root.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("provideraccounts: remove legacy %s %s: %w", providerName, dir, err))
		}
	}
	return errors.Join(errs...)
}
