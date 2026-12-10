package forgeapp

import (
	"context"
	"io"
	"sync"
	"time"

	"agent-overflow/internal/cilog"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workgroup"
)

// PRListStore is the stored copy of the PR list (store.PRListProject, one
// row per forge repository).
type PRListStore interface {
	ListPRListProjects() (map[string]store.PRListProject, error)
	PutPRListProject(project store.PRListProject) error
	TouchPRListProjectReadAt(repoKey string, readAt int64) (bool, error)
	DeletePRListProjectsExcept(keep []string) (int64, error)
}

// Deps are what the pumps use from the application. Every func is read
// when it is called, never captured at construction: the store, the git
// core, the data directory and the lifetime are set during Start, after a
// bare caller may have built the Service.
type Deps struct {
	// Context is the application's lifetime; it ends at shutdown and
	// stops every pump.
	Context func() context.Context
	// Git is the forge client every read and CI action goes through.
	Git func() *gitops.Core
	// Store is the PR list's stored copy.
	Store func() PRListStore
	// Projects lists this backend's forge projects, in the sidebar's order.
	Projects func(ctx context.Context) ([]ForgeProject, error)
	// RowTickets is each row's tickets of this computer's trackers, by row,
	// nil for none.
	RowTickets func(repoKey, projectID string, rows []gitops.PRListRow) [][]store.KeyedTicket
	// Emit sends one pump frame to the clients.
	Emit func(Event)
	// ShuttingDown reports that shutdown began; a call then fails with
	// ShutdownError.
	ShuttingDown func() bool
	// CILogDir is the CI log directory under the data directory, "" while
	// the data directory is not known. The cache lives in its "cache".
	CILogDir func() string
	// ShutdownError is the error a call refused at shutdown returns.
	ShutdownError error
}

// Timing overrides the pumps' cadences; a zero field keeps the default
// (ConfigureIsolation's PR intervals).
type Timing struct {
	Interval          time.Duration
	RetryBase         time.Duration
	CILiveInterval    time.Duration
	CIFollowInterval  time.Duration
	CILogWaitInterval time.Duration
}

// Fakes stand in for the forge in the tests of the Service's callers; a
// nil field keeps the forge.
type Fakes struct {
	Snapshot func(ctx context.Context, pr gitops.PRReference) (PRSnapshot, error)
	CI       func(ctx context.Context, pr gitops.PRReference, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error)
	Pipeline func(ctx context.Context, repo gitops.RepoReference, id string, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error)
	List     func(ctx context.Context, repo gitops.RepoReference) ([]gitops.PRListRow, error)
	Projects func(ctx context.Context) ([]ForgeProject, error)
	// CILogStream answers job log downloads; CILogStreams, when set,
	// overrides whether the forge streams running logs.
	CILogStream  func(ctx context.Context, repo gitops.RepoReference, req gitops.CIJobLogRequest, begin func(gitops.CIJobLogStart) (io.Writer, error)) (bool, error)
	CILogStreams *bool
	// Stagger replaces the random delay added to a rate limit's resume time.
	Stagger func() time.Duration
}

// Service owns every forge pump of one backend: the review pane's PR
// pumps, the Pipelines tab's pipeline pumps and the Pull requests page's
// list pump, their CI phases and followed logs, the PR list's stored copy
// and the CI log cache.
type Service struct {
	deps Deps

	// pumps index active PR-scope polling by PR key
	// ("<forge>:<namespace>/<repo>:<number>"). Each PR owns ONE
	// low-cadence poller and one change-detection state however many
	// callers watch it, and emits only when the normalized snapshot (or
	// its failure) changes. handles maps each caller's wire-visible
	// SubscribePRUpdates id to its reference on that pump, which is what
	// UnsubscribePRUpdates, SetPRUpdatesActive, and the per-connection
	// cleanup act on. Both maps are guarded by mu; wg tracks pump goroutines
	// so Close drains them before returning. A pump starts from any
	// goroutine (a subscribe, a CI action) while that drain or a test waits,
	// so wg is a workgroup.Group; it is never closed, so Go always starts its
	// member. seq stamps every stored pump state so a subscriber can order
	// the frames it sees against the state its subscribe returned; it is
	// GLOBAL rather than per-pump because a pump can be replaced under its
	// key (a dead pump's successor), and a per-pump counter would restart at
	// zero, letting the dead one's late frames outrank the replacement's
	// fresh state.
	mu        sync.Mutex
	pumps     map[string]*prUpdatePump
	handles   map[string]*prUpdateHandle
	seq       uint64
	wg        workgroup.Group
	interval  time.Duration
	retryBase time.Duration
	// ciLiveInterval, ciFollowInterval and ciLogWaitInterval are the CI
	// phase cadences (see ciInterval); zero keeps the defaults.
	ciLiveInterval    time.Duration
	ciFollowInterval  time.Duration
	ciLogWaitInterval time.Duration
	fetchFn           func(context.Context, gitops.PRReference) (PRSnapshot, error)
	// ciFetchFn and ciLogStreamFn stand in for the forge in tests, like
	// fetchFn; ciLogStreams overrides the forge's answer when set.
	ciFetchFn     func(ctx context.Context, pr gitops.PRReference, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error)
	ciLogStreamFn func(ctx context.Context, repo gitops.RepoReference, req gitops.CIJobLogRequest, begin func(gitops.CIJobLogStart) (io.Writer, error)) (bool, error)
	ciLogStreams  *bool
	// staggerFn replaces the random delay added to a rate limit's resume
	// time (prUpdateStagger), for tests.
	staggerFn func() time.Duration

	// pipelines index the pipeline pumps (pipeline_pump.go) by
	// pipelineKey, and pipelineHandles each SubscribePipeline caller's
	// reference, as pumps and handles do for PRs. pipelineFetchFn stands
	// in for the forge's ReadPipeline in tests.
	pipelines       map[string]*pipelinePump
	pipelineHandles map[string]*pipelineHandle
	pipelineFetchFn func(ctx context.Context, repo gitops.RepoReference, id string, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error)
	// ciActions holds the pipelines a CI action is running on, by
	// ciActionKey (ci_actions.go): one at a time per pipeline.
	ciActions map[string]bool

	// list is this backend's PR list pump (pr_list.go), nil while no
	// page subscribes, and listHandles its subscribers. The list fetch
	// hooks stand in for the forge in tests.
	list           *prListPump
	listHandles    map[string]*prListHandle
	listProjectsFn func(ctx context.Context) ([]ForgeProject, error)
	listFetchFn    func(ctx context.Context, repo gitops.RepoReference) ([]gitops.PRListRow, error)
	// listGen counts the writers of the PR list's stored copy started (each
	// list pump and the boot prefetch), under mu: the latest owns the copy
	// (commitPRListStore). listStore serializes that copy's writes and
	// prunes with their ownership checks. listStoreHook, for tests, runs at
	// each change's stages: "enter" before listStore is taken, "owned"
	// once the writer is found to own the copy.
	listGen       uint64
	listStore     sync.Mutex
	listStoreHook func(stage string)

	// ciLogStore is the CI job log cache (ci_log_cache.go), opened on
	// first use, once the data directory is known.
	ciLogOnce  sync.Once
	ciLogStore *cilog.Store
}

// New returns a Service with no pump running.
func New(deps Deps) *Service {
	return &Service{
		deps:    deps,
		pumps:   make(map[string]*prUpdatePump),
		handles: make(map[string]*prUpdateHandle),
	}
}

// SetTiming overrides the pump cadences. It is called before the first
// subscribe (ConfigureIsolation).
func (s *Service) SetTiming(t Timing) {
	s.interval = t.Interval
	s.retryBase = t.RetryBase
	s.ciLiveInterval = t.CILiveInterval
	s.ciFollowInterval = t.CIFollowInterval
	s.ciLogWaitInterval = t.CILogWaitInterval
}

// Cadence is the pump cadences in effect: the Timing overrides, and the
// defaults where none is set.
func (s *Service) Cadence() Timing {
	return Timing{
		Interval:          s.prUpdatePollInterval(),
		RetryBase:         s.prUpdateRetryBase(),
		CILiveInterval:    s.prCILiveInterval(),
		CIFollowInterval:  s.prCIFollowInterval(),
		CILogWaitInterval: s.prCILogWaitInterval(),
	}
}

// SetFakes stands fakes in for the forge, for the tests of the Service's
// callers. A nil field keeps what an earlier call set. It is called
// before the first subscribe.
func (s *Service) SetFakes(f Fakes) {
	if f.Snapshot != nil {
		s.fetchFn = f.Snapshot
	}
	if f.CI != nil {
		s.ciFetchFn = f.CI
	}
	if f.Pipeline != nil {
		s.pipelineFetchFn = f.Pipeline
	}
	if f.List != nil {
		s.listFetchFn = f.List
	}
	if f.Projects != nil {
		s.listProjectsFn = f.Projects
	}
	if f.CILogStream != nil {
		s.ciLogStreamFn = f.CILogStream
	}
	if f.CILogStreams != nil {
		s.ciLogStreams = f.CILogStreams
	}
	if f.Stagger != nil {
		s.staggerFn = f.Stagger
	}
}

// git is the forge client.
func (s *Service) git() *gitops.Core { return s.deps.Git() }

// projects lists the forge projects the PR list reads.
func (s *Service) projects(ctx context.Context) ([]ForgeProject, error) {
	if s.listProjectsFn != nil {
		return s.listProjectsFn(ctx)
	}
	return s.deps.Projects(ctx)
}

// Close releases every subscription of every pump, stops the pumps and
// joins their goroutines and the boot prefetch. Shutdown calls it once
// the transport drained, so no subscribe can start a pump after it.
func (s *Service) Close() {
	s.closePRUpdatePumps()
}

// Holds counts what the pumps hold: each kind's handles and pumps, and
// whether the list pump exists.
type Holds struct {
	PRHandles       int
	PRPumps         int
	PipelineHandles int
	Pipelines       int
	ListHandles     int
	List            bool
}

// Holds reports what the pumps hold now.
func (s *Service) Holds() Holds {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Holds{
		PRHandles:       len(s.handles),
		PRPumps:         len(s.pumps),
		PipelineHandles: len(s.pipelineHandles),
		Pipelines:       len(s.pipelines),
		ListHandles:     len(s.listHandles),
		List:            s.list != nil,
	}
}
