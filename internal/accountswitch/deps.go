package accountswitch

import (
	"context"
	"time"

	"agent-overflow/internal/provider"
)

// Thresholds are the usage percents at which an account is past threshold:
// Session for short windows (such as 5-hour limits) and Weekly for daily or
// longer windows.
type Thresholds struct {
	Session int
	Weekly  int
}

// Config is the user-tier auto-switch settings.
type Config struct {
	Strategy     string // StrategySoonestReset or StrategyAccountOrder
	Thresholds   Thresholds
	AutoContinue bool
	// Revision is the settings revision taken before the values were read,
	// so every later write carries a higher one (RevokeWaitsBefore).
	Revision uint64
}

// Account is one saved account of a provider.
type Account struct {
	ID     string
	Label  string
	InPool bool // Auto-switch is ticked on its card; never for a single-account provider
	Usable bool // false when it needs a sign-in
}

// Pool is a provider's account listing.
type Pool struct {
	SelectedID string
	Accounts   []Account // card order
}

// ThreadModel is a live thread with active work and the models currently
// running in it (the thread's own model while its turn is open, plus any
// active subagent models).
type ThreadModel struct {
	ThreadID string
	Models   []string
}

// Report is the payload of event provider:account_auto_switch: one per
// switch the coordinator makes or fails to make.
type Report struct {
	Provider      string  `json:"provider"`
	FromAccountID string  `json:"fromAccountId,omitempty"`
	ToAccountID   string  `json:"toAccountId,omitempty"`
	FromLabel     string  `json:"fromLabel,omitempty"`
	ToLabel       string  `json:"toLabel,omitempty"`
	Reason        Reason  `json:"reason,omitempty"`
	LimitName     string  `json:"limitName,omitempty"`
	UsedPercent   float64 `json:"usedPercent,omitempty"`
	ResetsAt      int64   `json:"resetsAt,omitempty"` // Unix seconds
	Model         string  `json:"model,omitempty"`
	Error         string  `json:"error,omitempty"`
}

// SwitchOutcome tells the coordinator when to decide again.
type SwitchOutcome int

const (
	Switched SwitchOutcome = iota
	NeedsLogin
	SelectionMoved
)

// Deps are the capabilities the coordinator acts through. Provider names are
// the usage family: `claude`, `codex` or `agy`. Every field is required.
type Deps struct {
	Now func() time.Time
	// Settings returns the current settings. Cheap, no I/O.
	Settings func() Config
	// Pool returns the provider's listing. Cheap, no I/O. After Switch
	// returns without error it reports the new selection.
	Pool func(provider string) Pool
	// Reading returns the cached usage reading of one account; UpdatedAt is
	// Unix milliseconds. Cheap, no I/O.
	Reading func(provider, accountID string) (provider.RateLimitsSnapshot, bool)
	// RefreshReading reads one account's usage over the network and updates
	// the cache before returning. Never called on the send path.
	RefreshReading func(ctx context.Context, provider, accountID string) error
	// RequestReading asks for a reading of the selected account soon and
	// returns at once.
	RequestReading func(provider string)
	// InFlight lists the provider's live threads with active work and the
	// models currently running in them. May read SQLite; makes no network call.
	InFlight func(provider string) []ThreadModel
	// Switch rechecks the selection before activating the target.
	Switch func(provider, fromID, toID string) (SwitchOutcome, error)
	// ReachesRunningTurns is true when a running session follows a switch.
	ReachesRunningTurns func(provider string) bool
	// ContinueModel returns the model a continue of the thread would run on.
	// ok is false for a thread that cannot receive one: workflow-owned,
	// hidden, archived or deleted. Cheap, and callable under the thread lock.
	ContinueModel func(threadID string) (model string, ok bool)
	// Continue queues ContinueMessage to the thread, carrying extraModels
	// (refused subagent models) on the queued message so BeforeSend includes
	// them when the message is dispatched. It calls admit under the thread
	// lock and returns nil without queuing when admit returns false. It may
	// dispatch the message, and so call BeforeSend, before returning.
	Continue func(ctx context.Context, threadID string, extraModels []string, admit func() bool) error
	// Report publishes a switch or failed switch. It may run on the send
	// path under a thread's action lock, so it must not take one.
	Report func(Report)
	// ThreadNotice writes a timeline notice in one thread. Same lock rule as
	// Report.
	ThreadNotice func(threadID, text string)
}

// Option configures a Coordinator.
type Option func(*Coordinator)

// WithCheckInterval sets the period of the waiting-thread check.
func WithCheckInterval(d time.Duration) Option {
	return func(c *Coordinator) { c.interval = d }
}
