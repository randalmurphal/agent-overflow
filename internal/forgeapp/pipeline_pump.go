package forgeapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/pump"
	"agent-overflow/internal/transport"
)

// The pipeline pump: one pipeline of a repository by id, for the Pull
// requests page's Pipelines tab (docs/specs/pull-requests.md). It is the
// PR pump's CI phase without a PR: the same pipeline poll, log follows and
// cadence (ci_phase.go), one pump per (repository, pipeline id)
// however many panes show it, refcounted, tied to each caller's
// connection, and paused while every caller is hidden. A terminal
// pipeline is read again at the PR update interval while visible, since a
// job retried on the forge restarts it with nothing else to say so.

// ErrTooManyPipelineSubscriptions is returned once the pipeline handle cap
// (maxPRUpdateHandles) is hit.
var ErrTooManyPipelineSubscriptions = errors.New("pipelines: too many active subscriptions")

// PipelineSubscriptionResult answers SubscribePipeline: the handle, the
// key ci:pipeline_updated frames name, the pump's pipeline (nil while its
// first read failed) with its active failure, and the sequence that state
// was stamped with, as PRUpdateSubscriptionResult's.
type PipelineSubscriptionResult struct {
	ID        string             `json:"id"`
	Key       string             `json:"key"`
	Pipeline  *gitops.CIPipeline `json:"pipeline"`
	Error     string             `json:"error"`
	ErrorKind string             `json:"errorKind"`
	Reserve   bool               `json:"reserve"`
	ResumeAt  string             `json:"resumeAt"`
	Seq       uint64             `json:"seq"`
}

// PipelineUpdatedEvent is the "ci:pipeline_updated" frame: the pipeline
// when it changed, or a read failure when that changed (the caller-safe
// summary and its kind fields, as PRCIUpdatedEvent's).
type PipelineUpdatedEvent struct {
	Key       string             `json:"key"`
	Pipeline  *gitops.CIPipeline `json:"pipeline,omitempty"`
	Error     string             `json:"error,omitempty"`
	ErrorKind string             `json:"errorKind,omitempty"`
	Reserve   bool               `json:"reserve,omitempty"`
	ResumeAt  string             `json:"resumeAt,omitempty"`
	Seq       uint64             `json:"seq"`
}

type pipelinePump struct {
	key  string
	repo gitops.RepoReference
	id   string
	pumpCore
	ciPhase
}

// pipelineHandle is one caller's reference on a pipeline pump, as
// prUpdateHandle is on a PR pump.
type pipelineHandle struct {
	tie     transport.Tie
	pump    *pipelinePump
	ref     *pump.Handle[prPumpRequest]
	follows map[string]bool
}

// pipelineKey is the entity key of a repository's pipeline: the
// repository key and the pipeline id. Keys are compared, never parsed.
func pipelineKey(repo gitops.RepoReference, id string) string {
	return repo.Key() + ":pipeline:" + id
}

// PipelineCleanupKey is the connection cleanup key of a pipeline handle.
func PipelineCleanupKey(id string) string { return "pipeline:" + id }

// FetchPipeline reads one pipeline of repo (git.Core.ReadPipeline), with
// the steps of the jobs stepsFor names; prev is the pipeline last read,
// for the forge's conditional requests.
func (s *Service) FetchPipeline(ctx context.Context, repo gitops.RepoReference, id string, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error) {
	if s.pipelineFetchFn != nil {
		return s.pipelineFetchFn(ctx, repo, id, prev, stepsFor)
	}
	return s.git().ReadPipeline(ctx, repo, id, prev, stepsFor)
}

// SubscribePipeline starts following one pipeline of repo and returns its
// current state and the handle that releases it. The first caller reads
// the pipeline (its action, so interactive) and creates the pump; a
// joiner is handed the pump's own state without a forge call. A failed
// first read still creates the pump, carrying the failure, which retries.
// The subscription is released when the calling connection drops.
//
// conn is the caller's connection (transport.CallerConnection); the
// handle's release is tied to it.
func (s *Service) SubscribePipeline(ctx context.Context, conn *transport.ConnState, repo gitops.RepoReference, id string) (PipelineSubscriptionResult, error) {
	if s.deps.ShuttingDown() {
		return PipelineSubscriptionResult{}, s.deps.ShutdownError
	}
	if err := repo.Validate(); err != nil {
		return PipelineSubscriptionResult{}, err
	}
	if err := gitops.ValidateCIJobID(id); err != nil {
		return PipelineSubscriptionResult{}, fmt.Errorf("pipeline id: %w", err)
	}
	key := pipelineKey(repo, id)
	result, joined, err := s.joinPipelinePump(key, conn)
	if err != nil {
		return PipelineSubscriptionResult{}, err
	}
	if !joined {
		pipeline, readErr := s.FetchPipeline(forgeapi.WithInteractive(ctx), repo, id, nil, nil)
		if readErr != nil && ctx.Err() != nil {
			return PipelineSubscriptionResult{}, readErr
		}
		var start *pipelinePump
		result, start, err = s.createPipelinePump(repo, id, key, pipeline, readErr, conn)
		if err != nil {
			return PipelineSubscriptionResult{}, err
		}
		if start != nil {
			s.wg.Go(func() { s.pumpPipeline(start) })
		}
	}
	return result, nil
}

func (s *Service) ensurePipelineMapsLocked() {
	if s.pipelines == nil {
		s.pipelines = make(map[string]*pipelinePump)
	}
	if s.pipelineHandles == nil {
		s.pipelineHandles = make(map[string]*pipelineHandle)
	}
}

func (s *Service) livePipelinePumpLocked(key string) *pipelinePump {
	pump, ok := s.pipelines[key]
	if !ok || pump.DeadLocked() {
		return nil
	}
	return pump
}

func (s *Service) joinPipelinePump(key string, conn *transport.ConnState) (PipelineSubscriptionResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensurePipelineMapsLocked()
	if len(s.pipelineHandles) >= maxPRUpdateHandles {
		return PipelineSubscriptionResult{}, false, ErrTooManyPipelineSubscriptions
	}
	pump := s.livePipelinePumpLocked(key)
	if pump == nil {
		return PipelineSubscriptionResult{}, false, nil
	}
	handle, err := bindPumpHandle(conn, "pipelines", PipelineCleanupKey, s.unsubscribePipeline)
	if err != nil {
		return PipelineSubscriptionResult{}, false, err
	}
	return s.takePipelineReferenceLocked(pump, handle), true, nil
}

// createPipelinePump registers a pump seeded with the caller's read, or
// joins one created meanwhile, which wins: its subscribers must all start
// from its state. start is the pump whose goroutine the caller launches.
func (s *Service) createPipelinePump(repo gitops.RepoReference, id, key string, pipeline gitops.CIPipeline, readErr error, conn *transport.ConnState) (PipelineSubscriptionResult, *pipelinePump, error) {
	var fail prForgeFailure
	var encoded []byte
	if readErr != nil {
		fail = s.newRepoForgeFailure(repo, readErr)
		log.Printf("pipelines: first read failed for %s (id: %s): %v", key, fail.correlationID, readErr)
	} else {
		var err error
		if encoded, err = json.Marshal(pipeline); err != nil {
			return PipelineSubscriptionResult{}, nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensurePipelineMapsLocked()
	if len(s.pipelineHandles) >= maxPRUpdateHandles {
		return PipelineSubscriptionResult{}, nil, ErrTooManyPipelineSubscriptions
	}
	// The caller's handle comes first: a connection that is closing takes
	// none, and then no pump is made or published for it either.
	handle, err := bindPumpHandle(conn, "pipelines", PipelineCleanupKey, s.unsubscribePipeline)
	if err != nil {
		return PipelineSubscriptionResult{}, nil, err
	}
	if existing := s.livePipelinePumpLocked(key); existing != nil {
		return s.takePipelineReferenceLocked(existing, handle), nil, nil
	}
	pump := &pipelinePump{key: key, repo: repo, id: id, pumpCore: s.newPumpCore()}
	pump.ciPhase = ciPhase{
		core:        &pump.pumpCore,
		repo:        repo,
		pipelineKey: key,
		fetch: func(ctx context.Context, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error) {
			return s.FetchPipeline(ctx, repo, id, prev, stepsFor)
		},
		failure: func(err error) prForgeFailure { return s.newRepoForgeFailure(repo, err) },
		ciFail:  fail,
	}
	if readErr == nil {
		pump.ci, pump.ciKnown, pump.ciLast = pipeline, true, encoded
	}
	pump.seq = s.nextPRUpdateSeqLocked()
	result := s.takePipelineReferenceLocked(pump, handle)
	s.pipelines[key] = pump
	return result, pump, nil
}

// takePipelineReferenceLocked registers one handle against pump, tied to
// its connection in the same critical section (bindPumpHandle).
func (s *Service) takePipelineReferenceLocked(pump *pipelinePump, handle pumpHandle) PipelineSubscriptionResult {
	id := handle.id
	s.pipelineHandles[id] = &pipelineHandle{tie: handle.tie, pump: pump, ref: pump.TakeLocked()}
	result := PipelineSubscriptionResult{
		ID:        id,
		Key:       pump.key,
		Error:     pump.ciFail.wire,
		ErrorKind: pump.ciFail.kind,
		Reserve:   pump.ciFail.reserve,
		ResumeAt:  pump.ciFail.resumeAt,
		Seq:       pump.seq,
	}
	if pump.ciKnown {
		pipeline := pump.ci
		result.Pipeline = &pipeline
	}
	return result
}

// SetPipelineActive reports whether one subscriber currently shows its
// pipeline; the pump pauses while every subscriber is hidden. An unknown
// id is a no-op, as SetPRUpdatesActive's.
func (s *Service) SetPipelineActive(ctx context.Context, subscriptionID string, active bool) error {
	s.mu.Lock()
	handle, ok := s.pipelineHandles[subscriptionID]
	if ok {
		handle.ref.VoteLocked(active)
	}
	s.mu.Unlock()
	return nil
}

// SetPipelineFollows replaces the job logs one pipeline subscription
// follows, as SetPRCILogFollows does for a PR's: the pump fetches each
// requested job now and the reply carries their logs; later changes ride
// pr:ci_log frames carrying the pipeline's key.
func (s *Service) SetPipelineFollows(ctx context.Context, subscriptionID string, jobIDs []string) (PRCILogFollowResult, error) {
	if s.deps.ShuttingDown() {
		return PRCILogFollowResult{}, s.deps.ShutdownError
	}
	for _, jobID := range jobIDs {
		if err := gitops.ValidateCIJobID(jobID); err != nil {
			return PRCILogFollowResult{}, err
		}
	}
	if len(jobIDs) > maxPRCILogFollowsPerHandle {
		return PRCILogFollowResult{}, ErrTooManyPRCILogFollows
	}
	return s.setCILogFollows(ctx, jobIDs, func() (*ciPhase, *map[string]bool, bool) {
		handle, ok := s.pipelineHandles[subscriptionID]
		if !ok || handle.pump.DeadLocked() {
			return nil, nil, false
		}
		return &handle.pump.ciPhase, &handle.follows, true
	})
}

// RefreshPipeline reads a subscribed pipeline now; the change reaches
// every subscriber on ci:pipeline_updated and the error is the read's
// failure, for the button that asked.
func (s *Service) RefreshPipeline(ctx context.Context, subscriptionID string) error {
	if s.deps.ShuttingDown() {
		return s.deps.ShutdownError
	}
	s.mu.Lock()
	handle, ok := s.pipelineHandles[subscriptionID]
	if !ok || handle.pump.DeadLocked() {
		s.mu.Unlock()
		return errPRUpdatesUnknownSubscription
	}
	pump := handle.pump
	s.mu.Unlock()
	return pump.Request(ctx, prPumpRequest{ci: true})
}

// UnsubscribePipeline releases a subscription, from whichever connection
// asks; the connection that subscribed is untied with the handle.
func (s *Service) UnsubscribePipeline(ctx context.Context, subscriptionID string) error {
	s.unsubscribePipeline(subscriptionID)
	return nil
}

// unsubscribePipeline releases one handle; the last stops its pump.
// Idempotent, since the connection's cleanup may have run first.
func (s *Service) unsubscribePipeline(id string) {
	s.mu.Lock()
	handle, ok := s.pipelineHandles[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	delete(s.pipelineHandles, id)
	handle.tie.Untie()
	pump := handle.pump
	releaseFollowsLocked(&pump.ciPhase, handle.follows)
	handle.follows = nil
	if handle.ref.ReleaseLocked() && s.pipelines[pump.key] == pump {
		delete(s.pipelines, pump.key)
	}
	s.mu.Unlock()
}

// dropPipelinePump stops a pump whose goroutine exited on its own and
// removes it with every handle on it; a request still waiting on it is
// refused.
func (s *Service) dropPipelinePump(pump *pipelinePump) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pump.StopLocked()
	if s.pipelines[pump.key] == pump {
		delete(s.pipelines, pump.key)
	}
	for id, handle := range s.pipelineHandles {
		if handle.pump == pump {
			releaseFollowsLocked(&pump.ciPhase, handle.follows)
			handle.follows = nil
			delete(s.pipelineHandles, id)
			handle.tie.Untie()
		}
	}
}

// closePipelinePumps releases every pipeline handle and stops what is
// left; the caller joins the goroutines (closePRUpdatePumps).
func (s *Service) closePipelinePumps() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.pipelineHandles))
	for id := range s.pipelineHandles {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.unsubscribePipeline(id)
	}
	s.mu.Lock()
	for key, pump := range s.pipelines {
		delete(s.pipelines, key)
		pump.StopLocked()
	}
	s.mu.Unlock()
}

// pollPipeline polls the pipeline and words a change as its frame.
func (s *Service) pollPipeline(ctx context.Context, pump *pipelinePump) (PipelineUpdatedEvent, bool) {
	result, changed := s.pollCIPhase(ctx, &pump.ciPhase, nil)
	if !changed {
		return PipelineUpdatedEvent{}, false
	}
	return PipelineUpdatedEvent{
		Key:       pump.key,
		Pipeline:  result.pipeline,
		Error:     result.fail.wire,
		ErrorKind: result.fail.kind,
		Reserve:   result.fail.reserve,
		ResumeAt:  result.fail.resumeAt,
		Seq:       result.seq,
	}, true
}

func (s *Service) pumpPipeline(pump *pipelinePump) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("pipelines: pump panic for %s: %v", pump.key, r)
		}
		s.dropPipelinePump(pump)
	}()
	// The slow tick reads a terminal pipeline again; the CI phase's own
	// timer runs it faster while anything is live, retries a failing
	// read, and holds for a rate limit.
	ticker := time.NewTicker(s.prUpdatePollInterval())
	defer ticker.Stop()
	var ciTick <-chan time.Time
	arm := func(delay time.Duration) {
		if delay > 0 {
			ciTick = time.After(delay)
		} else {
			ciTick = nil
		}
	}
	missed := false
	run := func(ctx context.Context, forced map[string]bool, poll bool) {
		missed = false
		arm(s.runCIPhase(ctx, &pump.ciPhase, forced, poll, func(ctx context.Context) {
			if event, changed := s.pollPipeline(ctx, pump); changed {
				s.emitPumpEvent(&pump.pumpCore, event)
			}
		}))
	}
	// The subscribe read the pipeline: the first turn waits for the
	// cadence it asks for (a failed read's retry included).
	arm(s.ciInterval(&pump.ciPhase))
	for {
		select {
		case <-pump.Done():
			return
		case <-pump.Context().Done():
			return
		case req := <-pump.Requests():
			req.Finish(s.servePumpRequest(&pump.ciPhase, req.Body(), nil, run))
		case <-ciTick:
			if pump.Paused() {
				missed, ciTick = true, nil
				continue
			}
			run(pump.Context(), nil, true)
		case <-ticker.C:
			if pump.Paused() {
				missed = true
				continue
			}
			// A background read before a rate limit's release asks nothing
			// (pollCIPhase); the phase's timer is armed for the release.
			run(pump.Context(), nil, true)
		case <-pump.Wake():
			if pump.Paused() || !missed {
				continue
			}
			run(pump.Context(), nil, true)
		}
	}
}
