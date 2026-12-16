package codexthread

import (
	"context"
	"sync"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workgroup"
)

// LiveSession is the Codex portion of one root-owned provider session.
type LiveSession struct {
	Token   string
	Session *codex.Session
}

// Deps supplies root-owned lifecycle, session, store, and event seams.
type Deps struct {
	// Context is the owner's lifetime, required: it ends at shutdown.
	Context        func() context.Context
	IsShuttingDown func() bool
	ShutdownError  error
	Session        func(threadID string) (LiveSession, bool)
	// LockThread takes the thread's action lock, which a session restart
	// holds from its stop through its start.
	LockThread func(ctx context.Context, threadID string) (unlock func(), err error)
	// BeginStoreWork, when set, admits post-probe SQLite work against the
	// app's shutdown store barrier so Shutdown joins it before closing SQLite
	// and refuses it once store teardown begins.
	BeginStoreWork func(ctx context.Context) (done func(), ok bool)
	Store          *store.Store
	Emit           func(eventchan.Event)
}

// Service owns Codex provider-thread reconciliation and cumulative-cost reads.
type Service struct {
	deps  Deps
	store *store.Store

	// costWork joins the cost readers; Close stops it under costMu, where
	// NoteThreadCost admits them.
	costWork workgroup.Group
	costMu   sync.Mutex
	// costInflight is each thread's cost read slot; New makes it, so the
	// first cost operation can be a switch's settle.
	costInflight map[string]*threadCostRead
	// costRetryDelays are the waits before each re-read of a figure while
	// billing settles (NoteThreadCost).
	costRetryDelays [3]time.Duration
}

// threadCostRead is one thread's in-flight cumulative-cost read slot.
type threadCostRead struct {
	cancel context.CancelFunc
	wake   chan struct{}
	dirty  bool
	token  string
	epoch  uint64
	// done closes when the slot is released (releaseThreadCostReadLocked):
	// no read of it writes after that.
	done chan struct{}
	// settling marks the slot a session switch holds (SettleThreadCost):
	// no read loop runs on it, and a settle that lands meanwhile only marks
	// it dirty.
	settling bool
}

// New constructs a Codex provider-thread service.
func New(deps Deps) *Service {
	return &Service{
		deps: deps, store: deps.Store, costInflight: make(map[string]*threadCostRead),
		costRetryDelays: [...]time.Duration{15 * time.Second, 60 * time.Second, 120 * time.Second},
	}
}

func (a *Service) lifeCtx() context.Context {
	return a.deps.Context()
}

func (a *Service) isShuttingDown() bool {
	return a != nil && a.deps.IsShuttingDown != nil && a.deps.IsShuttingDown()
}

func (a *Service) shutdownError() error {
	if a != nil && a.deps.ShutdownError != nil {
		return a.deps.ShutdownError
	}
	return context.Canceled
}

func (a *Service) session(threadID string) (LiveSession, bool) {
	if a == nil || a.deps.Session == nil {
		return LiveSession{}, false
	}
	return a.deps.Session(threadID)
}

func (a *Service) emit(evt eventchan.Event) {
	if a != nil && a.deps.Emit != nil {
		a.deps.Emit(evt)
	}
}

// Close stops admission, cancels cost reads and timers, and joins their workers
// before the owning application closes provider transports or SQLite.
func (a *Service) Close() {
	a.costMu.Lock()
	a.costWork.Stop()
	for _, slot := range a.costInflight {
		if slot.cancel != nil {
			slot.cancel()
		}
	}
	a.costMu.Unlock()
	a.costWork.Wait()
}
