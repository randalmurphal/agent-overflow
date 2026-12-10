package forgeapp

import (
	"context"
	"errors"
	"log"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/pump"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// The PR list pump: one per backend, the Pull requests page's list of the
// open PRs of every forge project (docs/specs/pull-requests.md, "The
// page"). It shares the PR pump's shape (pumpCore): refcounted handles
// tied to their connections, paused while every handle is hidden, one
// sequence. A tick reads each project with its forge's fixed request set
// and publishes, and stores, each project as its read lands
// (pr_list_tick.go). The store's copy (pr_list_store.go) answers a
// subscribe before any forge read, and the pump holds nothing once its
// last subscriber leaves.

// ErrTooManyPRListSubscriptions is returned once the list handle cap
// (maxPRUpdateHandles) is hit.
var ErrTooManyPRListSubscriptions = errors.New("pr list: too many active subscriptions")

// ForgeProject is one of this backend's projects whose origin names a
// repository on a supported forge: the Pull requests page lists its PRs
// and pipelines. Error is set, with Repo zero, when git could not read the
// origin (missing directory, corrupt config, git or I/O failure); the PR
// list keeps the repository and rows it read before beside it.
type ForgeProject struct {
	ProjectID string               `json:"projectId"`
	Name      string               `json:"name"`
	Path      string               `json:"path"`
	Repo      gitops.RepoReference `json:"repo"`
	Error     string               `json:"error,omitempty"`
}

// PRListSnapshot is the pulls:updated frame and SubscribePRList's
// snapshot: every forge project's rows, and Error when the projects
// themselves could not be read. Seq orders frames against a subscribe's snapshot; FetchedAt
// (RFC 3339) is when it was assembled. Stale is a snapshot served from the
// stored copy while a refresh runs: a subscribe's answer when a project's
// stored read is older than the PR update interval or missing, and the
// pump's frames until its first tick read every project.
type PRListSnapshot struct {
	Seq       uint64          `json:"seq"`
	FetchedAt string          `json:"fetchedAt"`
	Stale     bool            `json:"stale"`
	Error     string          `json:"error,omitempty"`
	Projects  []ProjectPRList `json:"projects"`
}

// ProjectPRList is one project's rows, sorted (sortPRListItems). A failed
// read keeps the rows last read beside the failure: Error is the
// caller-safe sentence and ErrorKind, Reserve and ResumeAt its kind fields
// (PRUpdatedEvent's), ErrorDetails the correlation id and raw error behind
// it for "Details", and the other projects are unaffected. ReadAt (RFC
// 3339) is when the request of the rows' read started, "" before a read
// landed. DetailError is
// the caller-safe sentence of a detail request that failed while the
// list read: the rows list and the fields it fills read as unknown.
type ProjectPRList struct {
	ProjectID string               `json:"projectId"`
	Name      string               `json:"name"`
	Repo      gitops.RepoReference `json:"repo"`
	Rows      []PRListItem         `json:"rows"`
	ReadAt    string               `json:"readAt,omitempty"`
	Error     string               `json:"error,omitempty"`
	ErrorKind string               `json:"errorKind,omitempty"`
	// ErrorDetails is nil with no Error, and for a project whose origin
	// could not be read (Error is then that failure's own text).
	ErrorDetails *ForgeErrorDetail `json:"errorDetails,omitempty"`
	Reserve      bool              `json:"reserve,omitempty"`
	ResumeAt     string            `json:"resumeAt,omitempty"`
	DetailError  string            `json:"detailError,omitempty"`
}

// PRListItem is one row: the forge's row, its attention state, group and
// reason (prAttention), and the detail fields as the page shows them:
// Approvals given and required, Unresolved threads and CI, the head
// pipeline's normalized status; nil or "" while unknown.
type PRListItem struct {
	gitops.PRListRow
	State      string       `json:"state"`
	Group      string       `json:"group"`
	Reason     *PRReason    `json:"reason"`
	Approvals  *PRApprovals `json:"approvals"`
	Unresolved *int         `json:"unresolved"`
	CI         string       `json:"ci"`
	// Tickets are the tickets of this computer's trackers that the title
	// and head branch name, as the read that landed the row found them
	// (prRowTickets).
	Tickets []store.KeyedTicket `json:"tickets,omitempty"`
}

// PRApprovals is a row's approvals standing and the approvals its base
// (GitHub) or project rules (GitLab) require.
type PRApprovals struct {
	Given    int `json:"given"`
	Required int `json:"required"`
}

// PRListSubscriptionResult answers SubscribePRList.
type PRListSubscriptionResult struct {
	ID       string         `json:"id"`
	Snapshot PRListSnapshot `json:"snapshot"`
}

type prListPump struct {
	pumpCore
	// gen is the pump's listGen: it owns the stored copy until another
	// pump starts.
	gen uint64
	// The tick's state (pr_list_tick.go), under Service.mu:
	// snapshot and encoded the last published frame, forge and forgeErr
	// the projects the running or last tick read, projects each
	// repository's rows and failure by key. seeded is the store's copy
	// loaded; landed every project of the first tick read once, which
	// ends Stale.
	snapshot PRListSnapshot
	encoded  []byte
	forge    []ForgeProject
	forgeErr error
	projects map[string]*prListProjectState
	seeded   bool
	landed   bool
}

type prListHandle struct {
	tie transport.Tie
	ref *pump.Handle[prPumpRequest]
}

// PRListCleanupKey is the connection cleanup key of a PR list handle.
func PRListCleanupKey(id string) string { return "pr-list:" + id }

// SubscribePRList starts the list pump, or joins it, and answers at once:
// with the pump's last frame when it published one, else the snapshot
// assembled from the stored copy (pr_list_store.go). The pump starts
// after that read, so its first tick, the user's action and so
// interactive, follows the answer with a frame per project as each read
// lands. The subscription ends with the calling
// connection. Routed to the selected computer like SubscribePRUpdates;
// the handle calls route home, and the caller pins them to the computer
// that answered.
//
// conn is the caller's connection (transport.CallerConnection); the
// handle's release is tied to it.
func (s *Service) SubscribePRList(ctx context.Context, conn *transport.ConnState) (PRListSubscriptionResult, error) {
	if s.deps.ShuttingDown() {
		return PRListSubscriptionResult{}, s.deps.ShutdownError
	}
	id, pump, start, published, seq, err := s.takePRListHandle(conn)
	if err != nil {
		return PRListSubscriptionResult{}, err
	}
	if start {
		// The pump's first forge read follows the answer: it starts once
		// the stored copy is read, on every path out.
		defer s.wg.Go(func() { s.pumpPRList(pump) })
	}
	if published != nil {
		return PRListSubscriptionResult{ID: id, Snapshot: *published}, nil
	}
	// The sequence was taken before the store is read: a frame the pump
	// publishes meanwhile is newer than what this read can see, and
	// outranks it.
	snapshot, err := s.storedPRListSnapshot(ctx)
	if err != nil {
		s.unsubscribePRList(id)
		return PRListSubscriptionResult{}, err
	}
	snapshot.Seq = seq
	return PRListSubscriptionResult{ID: id, Snapshot: snapshot}, nil
}

// takePRListHandle registers one handle on the live pump, creating it
// when there is none; start is true when the caller launches it.
// published is the pump's last frame when it has one; otherwise seq is
// the sequence the caller's stored snapshot carries. The handle is tied
// to conn as it is published; a connection that is closing gets none,
// and no pump is created for it.
func (s *Service) takePRListHandle(conn *transport.ConnState) (id string, pump *prListPump, start bool, published *PRListSnapshot, seq uint64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listHandles == nil {
		s.listHandles = make(map[string]*prListHandle)
	}
	if len(s.listHandles) >= maxPRUpdateHandles {
		return "", nil, false, nil, 0, ErrTooManyPRListSubscriptions
	}
	handle, err := bindPumpHandle(conn, "pr list", PRListCleanupKey, s.unsubscribePRList)
	if err != nil {
		return "", nil, false, nil, 0, err
	}
	id, tie := handle.id, handle.tie
	pump = s.list
	if pump == nil || pump.DeadLocked() {
		s.listGen++
		pump = &prListPump{pumpCore: s.newPumpCore(), gen: s.listGen, projects: map[string]*prListProjectState{}}
		s.list = pump
		start = true
	}
	s.listHandles[id] = &prListHandle{tie: tie, ref: pump.TakeLocked()}
	if pump.snapshot.Seq != 0 {
		snapshot := pump.snapshot
		return id, pump, start, &snapshot, 0, nil
	}
	return id, pump, start, nil, s.nextPRUpdateSeqLocked(), nil
}

// SetPRListActive reports whether one subscriber shows the list; the pump
// reads nothing while every subscriber is hidden. An unknown id is a
// no-op.
func (s *Service) SetPRListActive(ctx context.Context, subscriptionID string, active bool) error {
	s.mu.Lock()
	if handle, ok := s.listHandles[subscriptionID]; ok {
		handle.ref.VoteLocked(active)
	}
	s.mu.Unlock()
	return nil
}

// RefreshPRList has the pump read every project now, as the user's
// action. Per-project failures are in the frames that follow.
func (s *Service) RefreshPRList(ctx context.Context, subscriptionID string) error {
	if s.deps.ShuttingDown() {
		return s.deps.ShutdownError
	}
	s.mu.Lock()
	_, ok := s.listHandles[subscriptionID]
	pump := s.list
	live := ok && pump != nil && !pump.DeadLocked()
	s.mu.Unlock()
	if !live {
		return errPRUpdatesUnknownSubscription
	}
	return pump.Request(ctx, prPumpRequest{snapshot: true})
}

// UnsubscribePRList releases a subscription, from whichever connection
// asks; the connection that subscribed is untied with the handle.
func (s *Service) UnsubscribePRList(ctx context.Context, subscriptionID string) error {
	s.unsubscribePRList(subscriptionID)
	return nil
}

func (s *Service) unsubscribePRList(id string) {
	s.mu.Lock()
	handle, ok := s.listHandles[id]
	pump := s.list
	if !ok || pump == nil {
		s.mu.Unlock()
		return
	}
	delete(s.listHandles, id)
	handle.tie.Untie()
	if handle.ref.ReleaseLocked() {
		s.list = nil
	}
	s.mu.Unlock()
}

// dropPRListPump stops a pump whose goroutine exited, forgets it with
// every handle on it when it exited on its own, and drops what it held: a
// request still waiting on it is refused, and the next subscribe reads the
// store.
func (s *Service) dropPRListPump(pump *prListPump) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pump.StopLocked()
	if s.list == pump {
		s.list = nil
		for id, handle := range s.listHandles {
			delete(s.listHandles, id)
			handle.tie.Untie()
		}
	}
	pump.snapshot, pump.encoded = PRListSnapshot{}, nil
	pump.forge, pump.forgeErr, pump.projects = nil, nil, nil
}

// closePRListPump releases every list handle; the caller joins the
// goroutine (closePRUpdatePumps).
func (s *Service) closePRListPump() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.listHandles))
	for id := range s.listHandles {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.unsubscribePRList(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if pump := s.list; pump != nil {
		s.list = nil
		pump.StopLocked()
	}
}

func (s *Service) pumpPRList(pump *prListPump) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("pr list: pump panic: %v", r)
		}
		s.dropPRListPump(pump)
	}()
	interval := s.prUpdatePollInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	retry := s.newPumpRetry(interval)
	missed := false
	tick := func(ctx context.Context) {
		missed = false
		failing, release := s.pollPRList(ctx, pump)
		// A failing project retries on the doubling schedule; one held by a
		// rate limit waits for its release, while the others ride the
		// ticker.
		retry.ArmBy(failing, release)
	}
	tick(forgeapi.WithInteractive(pump.Context()))
	for {
		select {
		case <-pump.Done():
			return
		case <-pump.Context().Done():
			return
		case req := <-pump.Requests():
			tick(forgeapi.WithInteractive(pump.Context()))
			req.Finish(nil)
		case <-pump.Wake():
			if pump.Paused() || !missed {
				continue
			}
			tick(pump.Context())
		case <-retry.C():
			if pump.Paused() {
				retry.FiredWhilePaused()
				missed = true
				continue
			}
			tick(pump.Context())
		case <-ticker.C:
			if pump.Paused() {
				missed = true
				continue
			}
			tick(pump.Context())
		}
	}
}
