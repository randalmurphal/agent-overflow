package provideraccountapp

import (
	"context"
	"fmt"
	"time"

	"agent-overflow/internal/provider"
)

// dedicatedLoginReadBound bounds the read of a dedicated login for its
// usage. On macOS it is a Keychain read through security(1), which answers
// well under a second; the bound keeps a stalled one, or one waiting on an
// unlock prompt nobody asked for, from holding the account's use, and with
// it a removal or a sign-in.
const dedicatedLoginReadBound = 10 * time.Second

// IsDedicated reports whether accountID names a dedicated account of
// providerName, removed or not.
func (m *Manager) IsDedicated(providerName, accountID string) bool {
	if m == nil || m.store == nil {
		return false
	}
	_, ok := m.store.Dedicated(providerName, accountID)
	return ok
}

// ReadDedicatedUsage reads the usage of providerName's dedicated account
// accountID from the provider's usage endpoint, with the login in the
// account's own home, and hands the reading to publish. Only a provider whose
// capability ReadsDedicatedUsage holds is read: Claude.
//
// The read holds a use of the account until publish returns, so a removal or
// a new sign-in waits for it, and a removed or changing account is refused;
// nothing falls back to the pool. The token is never refreshed here: an
// expired one, or a 401, is reported stale, as for a pooled account that is
// not selected (probeInactiveClaudeRateLimits), and the account's own
// session, which owns its home, rotates it. The account's own 429 hold
// applies.
func (m *Manager) ReadDedicatedUsage(ctx context.Context, providerName, accountID string, publish func(provider.RateLimitsSnapshot)) error {
	if !provider.CapabilitiesForProvider(providerName).ReadsDedicatedUsage {
		return fmt.Errorf("%s: no dedicated usage is read", providerName)
	}
	if m.deps.Backoff != nil {
		if remaining := m.deps.Backoff.Remaining(providerName, accountID); remaining > 0 {
			return fmt.Errorf("%s dedicated account %s: the usage endpoint rate limited this account; try again in %s",
				providerName, accountID, remaining.Round(time.Second))
		}
	}
	endWork, err := m.beginWork(ctx)
	if err != nil {
		return err
	}
	defer endWork()
	use, err := m.UseDedicatedHome(providerName, accountID)
	if err != nil {
		return err
	}
	defer use.Release()
	readCtx, cancel := context.WithTimeout(ctx, dedicatedLoginReadBound)
	credential, err := m.credentials.ReadDedicatedCredential(readCtx, providerName, accountID)
	cancel()
	if err != nil {
		return fmt.Errorf("%s dedicated account %s: read its login: %w", providerName, accountID, err)
	}
	snapshot, err := m.probeInactiveClaudeRateLimits(ctx, credential.Bytes())
	if m.deps.Backoff != nil {
		m.deps.Backoff.Note(providerName, accountID, err)
	}
	if err != nil {
		return fmt.Errorf("%s dedicated account %s: %w", providerName, accountID, err)
	}
	snapshot.Provider, snapshot.AccountID = providerName, accountID
	publish(snapshot)
	return nil
}
