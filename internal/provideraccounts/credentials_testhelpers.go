package provideraccounts

import (
	"errors"
	"testing"
)

// WriteNativeCredentialForTest writes the canonical native credential
// through the same path production writes use. Tests use it to stand in
// for an external login or rotation without knowing the platform's
// storage layout. (Under `go test` the darwin backend is the file-backed
// stand-in, which shares the non-darwin layout — so writing the file at
// ActiveCredentialPath would also work — but this hook is the one
// blessed way, so fixtures don't encode the layout.)
//
// It refuses to run outside a test binary: it exists to seed
// credentials for tests, and keeping it inert elsewhere means no
// production path can grow to depend on it.
//
// It deliberately bypasses the sign-out refusal in writeActiveCredential.
// That refusal binds Agent Overflow's own commits; this helper impersonates
// the provider CLI, which is precisely the actor that writes a husk over the
// canonical credential — the state several fixtures exist to reproduce.
func (c *Credentials) WriteNativeCredentialForTest(providerName string, data []byte) error {
	if !testing.Testing() {
		return errors.New("provideraccounts: WriteNativeCredentialForTest is only available inside a test binary")
	}
	return c.storeActiveCredential(providerName, data)
}

// RecoverRotationForTest leaves a slot the way another store's boot sweep
// does after restoring a crashed probe's rotation: rotated in the slot and
// seed recorded as consumed (consumed.go), with the canonical credential
// untouched. Tests use it to reach that state without a crashing process.
func (c *Credentials) RecoverRotationForTest(providerName, accountID string, seed, rotated []byte) (retErr error) {
	if !testing.Testing() {
		return errors.New("provideraccounts: RecoverRotationForTest is only available inside a test binary")
	}
	lock, err := c.lockSlot(providerName, accountID)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, releaseSlot(lock)) }()
	accountDir, err := c.ensureAccountDirectory(providerName, accountID)
	if err != nil {
		return err
	}
	consumed, ok := c.tokenFingerprint(providerName, seed)
	if !ok {
		return errors.New("provideraccounts: the seed holds no refresh token")
	}
	if err := c.writeConsumedMarker(providerName, accountID, consumed); err != nil {
		return err
	}
	return c.writeCredentialAt(providerName, accountDir, false, rotated)
}

// CommitSelectedCredentialForTest installs a selected account's login the
// way an activation leaves it: the canonical credential first, then the
// account's slot while it still holds expectedSlot. Production lands a
// selected rotation through the settle rule (rotation.go) instead.
func (c *Credentials) CommitSelectedCredentialForTest(providerName, accountID string, expectedSlot, data []byte) error {
	if !testing.Testing() {
		return errors.New("provideraccounts: CommitSelectedCredentialForTest is only available inside a test binary")
	}
	if err := c.writeActiveCredential(providerName, data); err != nil {
		return err
	}
	_, err := c.ReplaceAccountCredential(providerName, accountID, expectedSlot, data)
	return err
}

// ActivateForTest seeds a selection without running the manager's identity probe.
func (c *Credentials) ActivateForTest(providerName, currentID, targetID string) error {
	if !testing.Testing() {
		return errors.New("provideraccounts: ActivateForTest outside a test")
	}
	if !supportsMultiAccountSlots(providerName) {
		return ErrSingleAccountProvider
	}
	current, err := c.ReadCredentialSnapshot(providerName, "", true)
	if err != nil && !IsCredentialMissing(err) {
		return err
	}
	a := Activation{Current: current, PreserveID: currentID, TargetID: targetID}
	if targetID != "" {
		a.Target, err = c.ReadCredentialSnapshot(providerName, targetID, false)
		if err != nil {
			return err
		}
	}
	return c.ApplyActivation(providerName, a)
}
