package provideraccountapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
)

var defaultProviderHTTPClient = &http.Client{}

// providerHTTPClient makes AO's own requests to provider endpoints.
func (m *Manager) providerHTTPClient() *http.Client {
	if m.deps.HTTPClient != nil {
		if client := m.deps.HTTPClient(); client != nil {
			return client
		}
	}
	return defaultProviderHTTPClient
}

// errClaudeUsageStale reports a usage refresh that was declined rather than
// attempted, because the account's own OAuth session is over. It is a sentinel
// so callers can tell it apart from a failed request: nothing was sent, so
// there is no throttle to record and no credential to commit.
//
// Its text is what the user reads on the account card.
var errClaudeUsageStale = errors.New(
	"usage was not refreshed because this account's sign-in has expired; " +
		"the last known usage is shown until you switch to this account, " +
		"which signs it back in on its next use",
)

// errClaudeCredentialSignedOut reports credential bytes that are the CLI's
// sign-out husk: the provider gave up on this token chain, and only a fresh
// login replaces it. Callers with account metadata map it onto
// errProviderAccountNeedsLogin so the user is told which account to repair.
var errClaudeCredentialSignedOut = errors.New("the Claude CLI signed this login out; sign in again")

// errClaudeCredentialsExpired reports a credential that survived a canonical
// refresh — it is not the sign-out husk, and the CLI kept it — yet the server
// still refuses the bearer it holds. Only a fresh login replaces it.
//
// It is raised from the usage retry and nowhere else, because that request is
// the only thing on this path that asks the server about the bytes we actually
// hold. Deriving it from what the probe REPORTED instead is what made a
// perfectly good account read as dead every time it was switched to.
var errClaudeCredentialsExpired = errors.New("Claude credentials expired; log in again") //nolint:staticcheck // ST1005: the user sees this sentence as written.

// errClaudeLoginExpired reports a login whose OAuth SESSION is over: the
// refresh token is past the ~30-day life it was issued with, so the next
// refresh answers invalid_grant and the CLI blanks the credential to the husk
// above. Spike-verified on 2.1.257: the deadline is set at sign-in and a
// refresh does not extend it.
//
// It is the only one of these verdicts AO can see BEFORE spending anything,
// which is the entire point of reading it: every path that would otherwise
// spawn the CLI or send the credential's bearer checks it first and declines,
// so the account is left repairable by a sign-in instead of blanked. Callers
// with account metadata map it onto errProviderAccountLoginExpired so the user
// is told which account, and why.
var errClaudeLoginExpired = errors.New("this Claude login expired; sign in to this account again")

// ErrClaudeLoginExpired is exposed for root integration assertions.
var ErrClaudeLoginExpired = errClaudeLoginExpired

var (
	// ErrClaudeUsageStale is exposed for root integration assertions.
	ErrClaudeUsageStale = errClaudeUsageStale
	// ErrClaudeCredentialsExpired is exposed for root integration assertions.
	ErrClaudeCredentialsExpired = errClaudeCredentialsExpired
)

// probeSelectedClaudeRateLimits probes the account Agent Overflow currently
// has selected, refreshing in the canonical home when the token has expired.
//
// This is the ONE path in the app that may rotate a Claude refresh token. The
// selected account's credential IS the canonical one, so its refresh must
// happen there. Claude serializes refresh-token rotation on a lockfile scoped
// to the config home and its refresh tokens are single-use: rotating a copy in
// a temporary home takes a different lock, and the winner's rotation retires
// the token the canonical home still holds. That is a login the user cannot
// recover without signing in again — the exact failure this whole path exists
// to avoid. Inactive accounts do not refresh at all; see
// probeInactiveClaudeRateLimits.
//
// Returns the canonical credential as it stands after a refresh, or nil when
// no refresh was needed.
func (m *Manager) probeSelectedClaudeRateLimits(
	ctx context.Context,
	selection Selection,
	credential []byte,
) (provider.RateLimitsSnapshot, []byte, error) {
	// A canonical credential that is already the husk means the CLI ended this
	// login before we got here (a failed refresh during a session, or a boot
	// that inherited the brick). Without this check the HTTP probe reports the
	// blank token as ErrNoCredentials — "run claude login" — instead of naming
	// the account that needs repair, and nothing reaches the audit log.
	if claude.CredentialsSignedOut(credential) {
		m.audit(
			"claude account %s found signed out: the canonical credential is the CLI's sign-out marker",
			selection.AccountID,
		)
		return provider.RateLimitsSnapshot{}, nil, errClaudeCredentialSignedOut
	}
	// A login that has stopped working (claude.LoginExpired) declines without
	// spending a request. One past its refresh deadline whose access token is
	// still live is working, and is read like any other: the request needs only
	// the access token, and only the refresh a 401 escalates to below can do
	// damage.
	if claude.LoginExpired(credential, time.Now()) {
		m.audit(
			"claude account %s not refreshed: its login expired at %s",
			selection.AccountID,
			describeLoginExpiry(string(provider.Claude), credential),
		)
		return provider.RateLimitsSnapshot{}, nil, errClaudeLoginExpired
	}
	snapshot, err := claude.ProbeRateLimitsFromCredentialData(
		ctx,
		m.providerHTTPClient(),
		credential,
	)
	if !errors.Is(err, claude.ErrOAuthUnauthorized) {
		return snapshot, nil, err
	}
	// Past the refresh deadline the refresh answers invalid_grant and the CLI
	// blanks the credential, so a rejected bearer ends here.
	if claude.RefreshTokenExpired(credential, time.Now()) {
		m.audit(
			"claude account %s not refreshed: its login expired at %s",
			selection.AccountID,
			describeLoginExpiry(string(provider.Claude), credential),
		)
		return provider.RateLimitsSnapshot{}, nil, errClaudeLoginExpired
	}

	// A zero-turn probe against the canonical home is Claude's own refresh
	// path, lock and all. It reports who it authenticated as, which is a
	// stronger check than comparing bytes: a rotation legitimately changes
	// the credential, but the account behind it must not change.
	//
	// CLAUDE_CONFIG_DIR is deliberately left unset (ProbeAccount clears any
	// inherited value) rather than pointed at the canonical home. Claude
	// treats the variable's presence — not its value — as "non-default
	// home", and on macOS a non-default home hashes into a different
	// Keychain service. Setting it to the default path would send the
	// rotated credential somewhere Agent Overflow never reads.
	refreshCfg := m.claudeProbeConfig(m.providerBinaryPath(string(provider.Claude)), nil)
	// The server just rejected this bearer, which is what brought us here.
	// That makes the CLI force a refresh regardless of the stored expiry, so
	// the probe must hold its process for the rotation even when the bytes on
	// disk still look fresh.
	refreshCfg.RotationExpected = true
	// The CLI refreshes whatever the canonical store holds when it starts,
	// so it starts only while that is still the credential this reading was
	// admitted on. A sign-in landing after this check and before the CLI's
	// own refresh cannot be excluded: the CLI's lock is its own while it
	// runs. The refreshed credential is judged below like any unrecorded
	// canonical login.
	current, readErr := m.credentials.ReadCredentialSnapshot(string(provider.Claude), "", true)
	if readErr != nil {
		return provider.RateLimitsSnapshot{}, nil, fmt.Errorf("recheck Claude credentials before refreshing: %w", readErr)
	}
	if !bytes.Equal(current.Bytes(), credential) {
		return provider.RateLimitsSnapshot{}, nil, credentialsChangedWhileRefreshing(string(provider.Claude))
	}
	info, refreshErr := claude.ProbeAccount(ctx, refreshCfg)
	if refreshErr != nil {
		return provider.RateLimitsSnapshot{}, nil, fmt.Errorf("refresh Claude credentials: %w", refreshErr)
	}
	// Ordering dependency: this read is only correct because ProbeAccount does
	// not return until an expected rotation has actually landed (see
	// claude.ProbeConfig.ReadCredential). Without that, the read races the
	// CLI's own credential write — and losing that race is not a stale read,
	// it is a brick: these bytes go straight into the commit,
	// which would overwrite the CLI's freshly rotated pair with the retired
	// one it just replaced.
	//
	// The bytes are the verdict, not the probe's account object — so read them
	// BEFORE weighing what the probe reported. A refresh the server answered
	// with invalid_grant leaves the CLI blanking the credential in place while
	// its probe still answers success, echoing the husk's residual fields
	// (subscriptionType always, email when the canonical home's oauthAccount
	// record survives). Whatever shape that echo takes, the blank tokens
	// underneath must reach neither the retry below nor the caller's commit.
	refreshed, readErr := m.credentials.ReadCredentialSnapshot(
		string(provider.Claude),
		"",
		true,
	)
	if readErr != nil {
		return provider.RateLimitsSnapshot{}, nil, fmt.Errorf(
			"read refreshed Claude credentials: %w",
			readErr,
		)
	}
	if claude.CredentialsSignedOut(refreshed.Bytes()) {
		m.audit(
			"claude account %s found signed out: the CLI blanked the canonical credential during a usage refresh",
			selection.AccountID,
		)
		return provider.RateLimitsSnapshot{}, nil, errClaudeCredentialSignedOut
	}
	// There is deliberately NO ClaudeUnauthenticated check here, and adding one
	// back is a credential-destroying change.
	//
	// That helper asks whether the probe reported any identity. On this path it
	// cannot: the CLI reads its identity from `~/.claude.json`'s `oauthAccount`
	// record, AO CLEARS that record on every account switch
	// (retireProviderIdentity, by design — the provider must re-derive it
	// rather than describe one account's email over another's tokens), and the
	// CLI only writes it back from a profile fetch it performs asynchronously
	// during the very startup this probe drives. So the FIRST canonical refresh
	// after any switch sees an empty account object no matter how healthy the
	// login is, and reading that as "expired" both lied to the user and — via
	// the nil credential below — threw away the rotation the probe had just
	// spent. Observed 2026-08-18 19:37:30: a switch at 19:37:26, a successful
	// rotation at 19:37:29, and "Claude credentials expired; log in again" one
	// second later with the fresh pair left uncommitted.
	//
	// The usable verdict is the bytes: the husk check above, then the retry
	// below, which asks the server about the credential we actually hold.
	//
	// The probe's own account object is read from the shared oauthAccount
	// record and can describe a different login than the bytes; the identity
	// checked is the one the API gives for the refreshed credential. Without
	// that answer the rotation is not attributed here: it stays in the
	// canonical store, and the changed fingerprint sends the next
	// reconciliation to identify it.
	info, identifyErr := m.identifyClaudeCredential(m.context(), info, refreshed.Bytes())
	if identifyErr != nil {
		return provider.RateLimitsSnapshot{}, nil, identifyErr
	}
	if err := m.assertSelectedClaudeIdentity(selection, info); err != nil {
		// The refreshed pair is not provably this account's: an external
		// `claude login` landed another login, or one nothing attributes.
		// Committing it into this account's slot would pair one login's
		// tokens with another's identity, so it stays in the canonical store,
		// and the changed fingerprint sends the next reconciliation to it.
		return provider.RateLimitsSnapshot{}, nil, err
	}
	snapshot, retryErr := claude.ProbeRateLimitsFromCredentialData(
		ctx,
		m.providerHTTPClient(),
		refreshed.Bytes(),
	)
	if errors.Is(retryErr, claude.ErrOAuthUnauthorized) {
		// A bearer the server rejects immediately after its own refresh issued
		// it is a chain that is genuinely over — the byte-derived form of the
		// verdict the account object used to guess at.
		retryErr = errClaudeCredentialsExpired
	}
	// refreshed.Data goes back on EVERY path from here, error included. Claude
	// refresh tokens are single-use, so a rotation that reaches disk but not
	// the commit leaves this account's slot holding a token the server has
	// already retired — a login that dies at its next use, not a stale read.
	return snapshot, refreshed.Bytes(), retryErr
}

// assertSelectedClaudeIdentity refuses to attribute a canonical-home refresh
// to the selected account unless the refreshed credential's identity, the
// profile answer for its own token, resolves to that account by the rule
// reconciliation uses (resolveObservedLoginLocked): another login (an
// external `claude login` during the probe) and one that names no saved
// account for certain are both refused. This refusal runs after the refresh
// may have spent a single-use rotation; the rotation stays in the canonical
// store, where the CLI published it.
func (m *Manager) assertSelectedClaudeIdentity(
	selection Selection,
	info provider.AccountInfo,
) error {
	if m.store == nil {
		return nil
	}
	m.mu.Lock()
	target, found, err := m.resolveObservedLoginLocked(string(provider.Claude), info)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if found && target.ID == selection.AccountID {
		return nil
	}
	return fmt.Errorf(
		"the active Claude account changed to %s while refreshing usage; retry",
		DescribeObservedAccount(info),
	)
}

// probeInactiveClaudeRateLimits reads usage for an account that is NOT
// selected, using its saved credential and nothing else. It never spawns the
// CLI, never rotates a token, and never returns credential bytes to commit.
//
// Refreshing an inactive account was the destructive path. Anthropic's token
// endpoint commits a refresh-token rotation the moment it processes the
// request — before the client sees the response, with no grace window on the
// retired token — so a dropped connection or a killed CLI during a refresh AO
// asked for on the user's behalf ends that account's chain for good. The next
// attempt gets invalid_grant, the CLI blanks the credential in place, and its
// probe still answers success with the husk's residual plan label. Nothing
// downstream can undo that, so the refresh does not happen: an expired
// inactive account reports stale usage and waits for the user to select it,
// where the CLI owns the rotation in the canonical home as it always has.
func (m *Manager) probeInactiveClaudeRateLimits(
	ctx context.Context,
	credential []byte,
) (provider.RateLimitsSnapshot, error) {
	if claude.CredentialsSignedOut(credential) {
		return provider.RateLimitsSnapshot{}, errClaudeCredentialSignedOut
	}
	// A login that has stopped working reports that, not stale usage: it is a
	// different instruction to the user (sign this account in) and a different
	// card state (needs login, with the date it ended).
	if claude.LoginExpired(credential, time.Now()) {
		return provider.RateLimitsSnapshot{}, errClaudeLoginExpired
	}
	// Checked before the request, not after: an expired bearer earns a 401
	// that says nothing, and the usage endpoint's 429 throttle is per-bearer
	// and shared across every machine on the account. Spending one of those
	// on a token we can already read as dead is pure cost.
	if claude.CredentialExpired(credential, time.Now()) {
		return provider.RateLimitsSnapshot{}, errClaudeUsageStale
	}
	snapshot, err := claude.ProbeRateLimitsFromCredentialData(
		ctx,
		m.providerHTTPClient(),
		credential,
	)
	if errors.Is(err, claude.ErrOAuthUnauthorized) {
		// The server disagrees with the stored expiry; still not ours to heal.
		// Past the refresh deadline nothing can heal it but a sign-in.
		if claude.RefreshTokenExpired(credential, time.Now()) {
			return provider.RateLimitsSnapshot{}, errClaudeLoginExpired
		}
		return provider.RateLimitsSnapshot{}, errClaudeUsageStale
	}
	return snapshot, err
}
