package providerlifecycleapp

import (
	"context"
	"net/http"
	"sync"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/usagebackoff"
	"agent-overflow/internal/workgroup"
)

const (
	defaultProbeInterval = time.Minute
	probeMinInterval     = 30 * time.Second
)

// Selection is the managed account relevant to one provider-wide usage read.
type Selection struct {
	AccountID string
}

// RuntimeAccount is the sessionruntime projection needed for event
// attribution. The provider process remains the source of live session state.
type RuntimeAccount struct {
	Provider             string
	SessionToken         string
	CredentialGeneration uint64
	CredentialAccountID  string
	CredentialAccount    provider.AccountInfo
}

// SessionAccount is the provider account one live thread is actually using.
type SessionAccount struct {
	ThreadID   string
	Provider   string
	AccountID  string
	Account    provider.AccountInfo
	Generation uint64
}

// AccountDeps are metadata and credential transactions retained by
// provideraccountapp.
type AccountDeps struct {
	Selection         func(providerName string) Selection
	Reconcile         func(ctx context.Context, providerName string) error
	RefreshUsage      func(context.Context, string, string) error
	ResolveObserved   func(providerName, expectedAccountID string, info provider.AccountInfo) (string, *provideraccounts.Account, error)
	PublishObserved   func(providerName string, account provideraccounts.Account)
	Account           func(providerName, accountID string) (provideraccounts.Account, bool)
	List              func(providerName string) []provideraccounts.Account
	RememberRateLimit func(providerName, accountID string, snapshot provider.RateLimitsSnapshot) error
	// Dedicated reports whether accountID is a dedicated account of
	// providerName. Its readings are cached and published like any other,
	// but never persisted or passed to OnReading: both belong to the pool.
	// Nil: no account is dedicated.
	Dedicated func(providerName, accountID string) bool
	// ReadDedicatedUsage reads providerName's dedicated account accountID
	// and hands the reading to publish (provideraccountapp's
	// ReadDedicatedUsage).
	ReadDedicatedUsage func(ctx context.Context, providerName, accountID string, publish func(provider.RateLimitsSnapshot)) error
}

// SessionDeps are the narrow sessionruntime reads/writes used by lifecycle
// preprocessing. No provider I/O crosses this port.
type SessionDeps struct {
	Account        func(threadID string) (RuntimeAccount, bool)
	RecordActivity func(threadID, sessionToken string, kind provider.EventKind, content string, now time.Time)
	// ActiveWork reports whether a live session of the usage family
	// providerName has an open turn or running background agent work now.
	ActiveWork func(providerName string) bool
	// DedicatedActiveWork is ActiveWork for the live sessions on
	// providerName's dedicated account accountID; ActiveWork counts none of
	// them.
	DedicatedActiveWork func(providerName, accountID string) bool
}

// ClaudeDeps preserves Claude's HTTP usage path as a provider-specific port.
type ClaudeDeps struct {
	HTTPClient      func() *http.Client
	ProbeRateLimits func(context.Context, *http.Client) (provider.RateLimitsSnapshot, error)
}

// CodexDeps preserves Codex's app-server probe and identity reconciliation as
// a separate provider-specific path.
type CodexDeps struct {
	Binary      func() string
	ProbeConfig func(binary string) codex.ProbeConfig
	Probe       func(context.Context, codex.ProbeConfig) (provider.AccountInfo, error)
}

// Deps are lifecycle and projection capabilities supplied by root.
type Deps struct {
	// Context is the owner's lifetime; poll loops end and probes are
	// cancelled when it ends. Required.
	Context        func() context.Context
	IsShuttingDown func() bool
	// ProbeMinInterval, read when a provider's gate is built, replaces the
	// shortest gap between two usage probes of one provider. Nil or zero
	// keeps the product gap; only a harness boot sets one.
	ProbeMinInterval func() time.Duration
	// PollInterval, read when a provider's poll starts, replaces the usage
	// poll's tick. Nil or zero keeps the product tick; only a harness boot
	// sets one.
	PollInterval func() time.Duration
	Emit         func(eventchan.Event)
	// OnReading is called once per reading merged into the cache, for any
	// account but a dedicated one, outside the cache lock and before the
	// reading is published.
	// It runs on the emitter's goroutine and must not block. Optional.
	OnReading func(providerName, accountID string)
	Accounts  AccountDeps
	Sessions  SessionDeps
	Claude    ClaudeDeps
	Codex     CodexDeps
}

// Service owns every rate-limit cache, cadence, cooldown, and backoff ward.
type Service struct {
	deps Deps

	cacheMu sync.RWMutex
	cache   map[string]provider.RateLimitsSnapshot

	activityMu sync.Mutex
	activity   map[string]time.Time

	// dedicated is the usage pacing of each dedicated account read
	// (dedicated.go).
	dedicatedMu sync.Mutex
	dedicated   map[dedicatedKey]*dedicatedUsage

	backoff usagebackoff.Ledger

	claudeGateOnce sync.Once
	claudeGate     *usageProbeGate
	codexGateOnce  sync.Once
	codexGate      *usageProbeGate
	agyGateOnce    sync.Once
	agyGate        *usageProbeGate

	// work joins the poll loops, requested readings and trailing gate runs.
	work workgroup.Group
	// afterFunc schedules a gate's trailing run: time.AfterFunc unless a
	// test fires the runs itself.
	afterFunc func(time.Duration, func())
}

func New(deps Deps) *Service {
	return &Service{
		deps:      deps,
		cache:     make(map[string]provider.RateLimitsSnapshot),
		activity:  make(map[string]time.Time),
		dedicated: make(map[dedicatedKey]*dedicatedUsage),
	}
}

func (s *Service) context() context.Context { return s.deps.Context() }

func (s *Service) shuttingDown() bool {
	return s.deps.IsShuttingDown != nil && s.deps.IsShuttingDown()
}

// Backoff exposes the one durable account-scoped ledger to the managed-account
// usage transaction. The service retains its ownership and load path.
func (s *Service) Backoff() *usagebackoff.Ledger { return &s.backoff }

func (s *Service) Remaining(providerName, accountID string) time.Duration {
	return s.backoff.Remaining(providerName, accountID)
}

func (s *Service) Note(providerName, accountID string, err error) {
	s.backoff.Note(providerName, accountID, err)
}

// LoadBackoff restores durable server holds during startup.
func (s *Service) LoadBackoff(path string) { s.backoff.Load(path) }

// Close refuses later poll loops and readings and waits for the running ones.
// The poll loops end only when the service context ends, so cancel it first.
func (s *Service) Close() { s.work.Close() }
