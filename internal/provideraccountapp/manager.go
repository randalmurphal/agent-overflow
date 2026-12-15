package provideraccountapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/workgroup"
)

// ProbeInvalidator evicts one provider identity cache entry after a managed
// credential change. Probe execution remains provider-specific Manager work.
type ProbeInvalidator interface {
	Invalidate(providerName string, key provider.ProbeCacheKey)
}

// RateLimitSink keeps the root-owned rate-limit cache and event stream behind
// the two operations account lifecycle needs.
type RateLimitSink interface {
	Publish(provider.RateLimitsSnapshot)
	Forget(providerName, accountID string)
}

// UsageBackoff is the account-scoped durable 429 ledger shared with the
// provider-wide legacy Claude probe.
type UsageBackoff interface {
	Remaining(providerName, accountID string) time.Duration
	Note(providerName, accountID string, err error)
}

// AccountSink publishes manager outcomes without giving account code access
// to root's event bus or wire DTOs.
type AccountSink interface {
	PublishAccount(providerName string, account provideraccounts.Account, info provider.AccountInfo, generation uint64)
	PublishCleared(providerName string, generation uint64)
	// PublishAccountsChanged says the SET of saved accounts for providerName
	// moved — one was added, removed, or made active. It is deliberately
	// separate from PublishAccount, which reports one card's contents and
	// fires on every usage probe: a receiver that re-listed on those would
	// spend an RPC per probe, and one that never re-lists (the state before
	// this existed) misses a removal entirely.
	PublishAccountsChanged(providerName string)
	// PublishListingChanged says a saved card's listing changed in what only
	// ListProviderAccounts carries (its usage resets) while the set of
	// accounts stayed the same, so clients re-list and nothing that follows
	// the set (auto-switch's sign-in results) is forgotten.
	PublishListingChanged(providerName string)
	// PublishLimitsReset says a usage reset of the account landed and the
	// reading after it was recorded, so refusals the account earned before
	// it no longer describe it. A reset whose reading did not land is not
	// published.
	PublishLimitsReset(providerName, accountID string)
	PublishUsageError(providerName, accountID string, err error)
	PublishLogin(state LoginState)
	// PublishSignIn names the account a login landed on and what it did to
	// the saved set: added it, renewed it, or switched to it.
	PublishSignIn(signIn SignIn)
}

// Deps are the narrow process/lifecycle ports used by Manager.
type Deps struct {
	// Context is the Manager's lifetime. It is required: work no caller
	// bounds (a sign-in, a usage refresh, a reconciliation) runs on it.
	Context func() context.Context
	// Reaper ends the provider processes this service starts if the
	// backend dies first.
	Reaper procutil.Reaper
	// BeginWork fences credential transactions and live sign-in sessions
	// against a host restart. Acquire before account/reconcile locks.
	BeginWork       func(context.Context) (func(), error)
	IsShuttingDown  func() bool
	ShutdownError   error
	CurrentSettings func() settings.Settings
	ProviderBinary  func(providerName string) string
	// ClaudeRetention is a Claude probe's answer to the transcript sweep
	// (claude.ProbeConfig.Retention).
	ClaudeRetention func(workDir string) claude.Retention
	OpenBrowser     func(context.Context, string) error
	// LoginSpawnEnv is the boot-mode environment a sign-in spawn carries on
	// top of the user's configured provider environment. Empty (or nil) in
	// production. A harness boot puts the mock-control address and token
	// here, so a test can steer a sign-in the way it steers a session —
	// which matters because a device-code flow finishes on another screen
	// and has no other way to be finished.
	LoginSpawnEnv func() map[string]string
	HTTPClient    func() *http.Client
	Sessions      SessionGateway
	Probes        ProbeInvalidator
	RateLimits    RateLimitSink
	Backoff       UsageBackoff
	Accounts      AccountSink
}

// Manager owns the complete managed-account consistency boundary. Every
// credential/store mutation, fingerprint, and reconcile lock lives here so a
// single-use credential rotation is one transaction under one lock domain.
type Manager struct {
	deps Deps

	mu          sync.RWMutex
	store       *provideraccounts.Store
	credentials *provideraccounts.Credentials
	// canonical is the per-provider record of the canonical credential
	// (recorded.go). Guarded by mu.
	canonical map[string]canonicalRecord
	// singleAccountAuthRequired marks a single-account provider whose live
	// probe (for example, `agy -p /usage`) reported that authentication is
	// required even when stale bytes remain in the native store. Guarded by mu.
	singleAccountAuthRequired map[string]bool

	reconcileLocksMu sync.Mutex
	reconcileLocks   map[string]*reconcileLock
	// dedicatedLocks holds each provider's dedicated lock (dedicated.go).
	dedicatedLocksMu sync.Mutex
	dedicatedLocks   map[string]chan struct{}
	// dedicatedHolds holds each dedicated account's hold
	// (dedicated_hold.go), under its leaf mutex.
	dedicatedHoldsMu sync.Mutex
	dedicatedHolds   map[dedicatedHoldKey]*dedicatedHold
	auditPath        string

	// The sign-in registry (loginsession.go). Its lock is a leaf: no other
	// Manager lock is taken under it, and nothing is published while it is
	// held.
	loginMu     sync.Mutex
	logins      map[string]*loginRun
	loginStates map[string]LoginState
	// loginSeq numbers every stored sign-in state (LoginState.Seq).
	loginSeq uint64
	// work joins the sign-in drivers and the Codex sign-in refreshes
	// dictation starts. ShutdownProviderLogins stops it under loginMu and
	// joins it.
	work workgroup.Group

	// resetLockWaitOverride replaces ResetLockWait in focused tests.
	resetLockWaitOverride time.Duration
	// resetSendCutoffOverride replaces ResetSendCutoff in focused tests.
	resetSendCutoffOverride time.Duration
	// resetAdmitted, when set in focused tests, runs as a spend's admission
	// ends, after a fresh spend's record is written.
	resetAdmitted func()
	// resetNotes is the last note codexResetReading logged per Codex
	// account, so each is logged once per change. Guarded by mu.
	resetNotes map[string]string
}

func (m *Manager) resetLockWait() time.Duration {
	if m.resetLockWaitOverride > 0 {
		return m.resetLockWaitOverride
	}
	return ResetLockWait
}

// NewManager constructs an unattached manager. Attach installs the two stores
// together during startup or focused-test setup; no App field retains either.
func NewManager(deps Deps) *Manager {
	return &Manager{
		deps:                      deps,
		canonical:                 make(map[string]canonicalRecord),
		singleAccountAuthRequired: make(map[string]bool),
	}
}

func (m *Manager) setSingleAccountAuthRequired(providerName string, required bool) {
	m.mu.Lock()
	if m.singleAccountAuthRequired == nil {
		m.singleAccountAuthRequired = make(map[string]bool)
	}
	if required {
		m.singleAccountAuthRequired[providerName] = true
	} else {
		delete(m.singleAccountAuthRequired, providerName)
	}
	m.mu.Unlock()
}

func (m *Manager) isSingleAccountAuthRequired(providerName string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.singleAccountAuthRequired[providerName]
}

func (m *Manager) beginWork(ctx context.Context) (func(), error) {
	if m.deps.BeginWork != nil {
		return m.deps.BeginWork(ctx)
	}
	return func() {}, ctx.Err()
}

// Attach transfers the metadata and credential stores into the Manager.
// Startup calls it before any account goroutine is started.
func (m *Manager) Attach(store *provideraccounts.Store, credentials *provideraccounts.Credentials, auditPath string) error {
	if (store == nil) != (credentials == nil) {
		return errors.New("provider account metadata and credential stores must be attached together")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store != nil || m.credentials != nil {
		return errors.New("provider account stores are already attached")
	}
	m.store = store
	m.credentials = credentials
	m.auditPath = auditPath
	if store != nil {
		store.GuardSelection(m.refuseSelectionWithLiveUses)
		for _, providerName := range ManagedAccountProviders {
			if !IsSingleAccountProvider(providerName) {
				continue
			}
			if _, err := store.CollapseToSingleAccount(providerName); err != nil {
				return fmt.Errorf("collapse legacy %s accounts to single-account mode: %w", providerName, err)
			}
			if err := credentials.RemoveAllAccountSlots(providerName); err != nil {
				return fmt.Errorf("clean legacy %s account slots: %w", providerName, err)
			}
		}
	}
	return nil
}

func (m *Manager) available() bool {
	return m != nil && m.store != nil && m.credentials != nil
}

func (m *Manager) context() context.Context {
	return m.deps.Context()
}

func (m *Manager) shuttingDown() bool {
	return m.deps.IsShuttingDown != nil && m.deps.IsShuttingDown()
}

func (m *Manager) shutdownError() error {
	if m.deps.ShutdownError != nil {
		return m.deps.ShutdownError
	}
	return errors.New("application is shutting down")
}

func (m *Manager) currentSettings() settings.Settings {
	if m.deps.CurrentSettings != nil {
		return m.deps.CurrentSettings()
	}
	return settings.Settings{}
}

func (m *Manager) providerBinaryPath(providerName string) string {
	if m.deps.ProviderBinary != nil {
		return m.deps.ProviderBinary(providerName)
	}
	return ""
}

// reconcileLock is one provider's reconcile mutex. A caller bounded by a
// context waits for it with LockContext; the zero value is unlocked.
//
// It also holds the provider's credential uses (credentialuse.go): a holder
// that changes the selected account ends them first (selectionChanging), and
// Unlock admits uses again, so no change outlives the hold it was made in.
type reconcileLock struct {
	once sync.Once
	sem  chan struct{}
	uses credentialUses
}

func (l *reconcileLock) slot() chan struct{} {
	l.once.Do(func() { l.sem = make(chan struct{}, 1) })
	return l.sem
}

func (l *reconcileLock) Lock() { l.slot() <- struct{}{} }

// LockContext takes the lock, or returns ctx's error once ctx ends first.
func (l *reconcileLock) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l.slot() <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *reconcileLock) Unlock() {
	l.uses.endChange()
	select {
	case <-l.slot():
	default:
		panic("provider-account reconcile lock unlocked while not held")
	}
}

func (m *Manager) reconcileMutex(providerName string) *reconcileLock {
	if err := ValidateProvider(providerName); err != nil {
		panic(fmt.Sprintf("provider-account reconcile mutex requested for unsupported provider %q", providerName))
	}
	m.reconcileLocksMu.Lock()
	defer m.reconcileLocksMu.Unlock()
	if m.reconcileLocks == nil {
		m.reconcileLocks = make(map[string]*reconcileLock, len(ManagedAccountProviders))
	}
	lock, ok := m.reconcileLocks[providerName]
	if !ok {
		lock = &reconcileLock{}
		m.reconcileLocks[providerName] = lock
	}
	return lock
}

// Selection returns one provider's current managed selection.
func (m *Manager) Selection(providerName string) Selection {
	if m == nil {
		return Selection{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.selectionLocked(providerName)
}

func (m *Manager) selectionLocked(providerName string) Selection {
	if m.store == nil {
		return Selection{}
	}
	selection := Selection{Generation: m.store.Generation(providerName)}
	account, ok := m.store.Active(providerName, time.Now())
	if !ok {
		return selection
	}
	selection.AccountID = account.ID
	selection.Account = AccountInfo(account)
	return selection
}

// SelectionLease holds the Manager's read side across one provider write.
func (m *Manager) SelectionLease(providerName string) *SelectionLease {
	if m == nil {
		return NewSelectionLease(Selection{}, nil)
	}
	m.mu.RLock()
	return NewSelectionLease(m.selectionLocked(providerName), m.mu.RUnlock)
}

// Account returns saved account metadata without exposing the owned Store.
func (m *Manager) Account(providerName, accountID string) (provideraccounts.Account, bool) {
	if m == nil || m.store == nil {
		return provideraccounts.Account{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.store.Get(providerName, accountID, time.Now())
}

// ActiveAccount returns the selected metadata account.
func (m *Manager) ActiveAccount(providerName string) (provideraccounts.Account, bool) {
	if m == nil || m.store == nil {
		return provideraccounts.Account{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.store.Active(providerName, time.Now())
}

// Generation returns the current provider credential generation. It is one
// value the store reads under its own lock, so it takes no Manager lock: a
// credential use checks its admission with it while a selection change that
// holds mu waits for that use to end.
func (m *Manager) Generation(providerName string) uint64 {
	if m == nil || m.store == nil {
		return 0
	}
	return m.store.Generation(providerName)
}

// MetadataAccounts snapshots saved metadata for root-owned cache hydration.
func (m *Manager) MetadataAccounts(providerName string) []provideraccounts.Account {
	if m == nil || m.store == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.store.List(providerName, time.Now())
}

// List is the root cache-hydration read adapter. now is accepted to preserve
// the Store call shape while ownership stays behind Manager.
func (m *Manager) List(providerName string, now time.Time) []provideraccounts.Account {
	_ = now
	return m.MetadataAccounts(providerName)
}

// Get is the root session/event metadata read adapter.
func (m *Manager) Get(providerName, accountID string, now time.Time) (provideraccounts.Account, bool) {
	_ = now
	return m.Account(providerName, accountID)
}

// Active is the root attribution read adapter.
func (m *Manager) Active(providerName string, now time.Time) (provideraccounts.Account, bool) {
	_ = now
	return m.ActiveAccount(providerName)
}

// RememberRateLimits persists root's normalized last-known snapshot.
func (m *Manager) RememberRateLimits(providerName, accountID string, snapshot provider.RateLimitsSnapshot) error {
	if m == nil || m.store == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.RememberRateLimits(providerName, accountID, snapshot)
}

// RememberClaudeCatalog persists one Claude account's probe-reported model
// answer and the identity of the binary that reported it.
func (m *Manager) RememberClaudeCatalog(accountID string, record provideraccounts.ClaudeCatalogRecord) error {
	if m == nil || m.store == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.RememberClaudeCatalog(accountID, record)
}

// ClaudeCatalog returns the model answer saved for one Claude account.
func (m *Manager) ClaudeCatalog(accountID string) (provideraccounts.ClaudeCatalogRecord, bool) {
	if m == nil || m.store == nil {
		return provideraccounts.ClaudeCatalogRecord{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.store.ClaudeCatalog(accountID)
}

// applySelection reports that the selection moved from previousAccountID to
// accountID. Every route that changes the selected account calls it once the
// change is committed and mu is released.
func (m *Manager) applySelection(providerName string, generation uint64, previousAccountID, accountID string) {
	if m.deps.Sessions == nil {
		return
	}
	selection := Selection{Generation: generation, AccountID: accountID}
	if accountID != "" {
		if account, ok := m.Account(providerName, accountID); ok {
			selection.Account = AccountInfo(account)
		}
	}
	m.deps.Sessions.ApplySelection(providerName, previousAccountID, selection)
}

func (m *Manager) publishRateLimits(snapshot provider.RateLimitsSnapshot) {
	if m.deps.RateLimits != nil {
		m.deps.RateLimits.Publish(snapshot)
	}
}

func (m *Manager) forgetRateLimits(providerName, accountID string) {
	if m.deps.RateLimits != nil {
		m.deps.RateLimits.Forget(providerName, accountID)
	}
}

// ReadCanonicalCredential is the narrow credential read used by MCP auth.
func (m *Manager) ReadCanonicalCredential(providerName string) (provideraccounts.CredentialSnapshot, bool, error) {
	if m == nil || m.credentials == nil {
		return provideraccounts.CredentialSnapshot{}, false, errors.New("provider credential store unavailable")
	}
	return m.readCanonicalCredentialIfPresent(providerName)
}
