package forgeapp

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/pump"
)

// The CI phase every pump that shows a pipeline owns: the PR pump's head
// pipeline (pr_ci.go) and a pipeline pump's one pipeline
// (pipeline_pump.go). It holds the pipeline last fetched and the logs
// of the jobs somebody is watching, so one pipeline costs one poller
// however many panes show it, pauses with them, and emits each
// observation once. Cadence follows what can still change: nothing while
// the pipeline and every job are terminal (the owner re-arms it),
// prCILiveInterval while the pipeline or a job is queued or running (a
// followed running job's log included, unless its forge streams it) and
// for ciActionFollowWindow after a CI action touched it, at a failed
// capability read's retry deadline while the pipeline carries
// actionsUnavailable,
// prCIFollowInterval while a followed job is live on a forge that streams
// running logs, its final log is still being fetched or a download it was
// cut off in resumes, and prCILogWaitInterval while a completed job's log
// stays unpublished after the quick tries. The logs themselves are in
// ci_log.go.
//
// Everything below runs on the owning pump's goroutine, including the work
// an RPC asks for through its requests: one writer per pump keeps frame
// order equal to sequence order, which a log's versions depend on.

// MaxPRCILiveInterval is the longest Timing.CILiveInterval: the
// CI retry starts from it and doubles.
const MaxPRCILiveInterval = time.Duration(math.MaxInt64 / 2)

const (
	defaultPRCILiveInterval   = 10 * time.Second
	defaultPRCIFollowInterval = 5 * time.Second
	// prCILogFinalAttempts bounds the fast phase of the wait for a
	// completed job's log: that many tries at prCIFollowInterval. A forge
	// that still answers 404 (GitHub publishes the log some time after the
	// job reports complete) is then asked at prCILogWaitInterval for as long
	// as the follow stands. Any other failure is shown once the fast phase
	// ran out.
	prCILogFinalAttempts = 6
)

// ciPhase is one pump's pipeline and followed logs, guarded by
// Service.mu but for retryDelay, which only the pump goroutine
// touches. Its configuration is fixed at creation: the repository the
// pipeline and its job logs belong to, the keys its log frames carry (a
// PR pump's PR key, or a pipeline pump's key), how to fetch the pipeline
// and how to word a failure.
type ciPhase struct {
	core        *pumpCore
	repo        gitops.RepoReference
	prKey       string
	pipelineKey string
	fetch       func(ctx context.Context, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error)
	failure     func(err error) prForgeFailure

	// ci is the last pipeline fetched (meaningful once ciKnown), ciLast its
	// encoding for change detection, ciFail the active fetch failure.
	// ciDirty is set by an owner that saw the pipeline move and by a new
	// follow (whose steps the next pipeline poll fills). follows holds the
	// logs being watched, by job id.
	ci      gitops.CIPipeline
	ciKnown bool
	ciLast  []byte
	ciFail  prForgeFailure
	ciDirty bool
	follows map[string]*prCILogFollow
	// retryDelay is the doubling delay while the pipeline fetch fails.
	retryDelay time.Duration
	// actedAt is when a CI action last touched the pipeline
	// (ci_actions.go); for ciActionFollowWindow after it the phase
	// polls at the live cadence.
	actedAt time.Time
}

// name is the phase in log lines.
func (p *ciPhase) name() string {
	if p.pipelineKey != "" {
		return "pipeline=" + p.pipelineKey
	}
	return "pr=" + p.prKey
}

// prPumpRequest is work an RPC hands a pump goroutine through its core's
// Request: poll the snapshot (a PR pump after a merge action), the
// pipeline (ci) and fetch these jobs' logs now, paused or not. The request
// answers once the poll ran, with the pipeline poll's failure when ci was
// asked.
type prPumpRequest struct {
	snapshot bool
	ci       bool
	jobIDs   []string
}

func (s *Service) streamsCILogs(repo gitops.RepoReference) bool {
	if s.ciLogStreams != nil {
		return *s.ciLogStreams
	}
	return s.git().CILogStreams(repo)
}

func (s *Service) prCILiveInterval() time.Duration {
	if s.ciLiveInterval > 0 {
		return s.ciLiveInterval
	}
	return defaultPRCILiveInterval
}

func (s *Service) prCIFollowInterval() time.Duration {
	if s.ciFollowInterval > 0 {
		return s.ciFollowInterval
	}
	return defaultPRCIFollowInterval
}

// prCILogWaitInterval paces a followed job's log the forge has still not
// published after prCILogFinalAttempts tries: the snapshot cadence.
func (s *Service) prCILogWaitInterval() time.Duration {
	if s.ciLogWaitInterval > 0 {
		return s.ciLogWaitInterval
	}
	return s.prUpdatePollInterval()
}

// ciInterval is the delay until the phase's next poll, 0 for none: the
// shortest cadence anything still changing asks for. While the pipeline
// fetch fails the phase retries on a doubling delay from the live cadence
// up to the snapshot interval, reset once it succeeds. A rate-limited
// pipeline or log waits for its failure's release instead. A live
// followed job's log is asked for at the follow cadence where the forge
// streams it, and at the live cadence elsewhere.
func (s *Service) ciInterval(phase *ciPhase) time.Duration {
	streams := s.streamsCILogs(phase.repo)
	s.mu.Lock()
	defer s.mu.Unlock()
	if phase.ciFail.rateLimited() {
		phase.retryDelay = 0
		return pump.HeldUntil(phase.ciFail.release)
	}
	if phase.ciFail.failing() {
		if phase.retryDelay == 0 {
			phase.retryDelay = s.prCILiveInterval()
		} else {
			phase.retryDelay = min(phase.retryDelay*2, s.prUpdatePollInterval())
		}
		return phase.retryDelay
	}
	phase.retryDelay = 0
	var next time.Duration
	consider := func(interval time.Duration) {
		if next == 0 || interval < next {
			next = interval
		}
	}
	for _, follow := range phase.follows {
		switch {
		case follow.fail.rateLimited():
			consider(pump.HeldUntil(follow.fail.release))
		case follow.downloading:
			consider(s.prCIFollowInterval())
		case follow.pendingFinal && follow.finalAttempts < prCILogFinalAttempts:
			consider(s.prCIFollowInterval())
		case follow.pendingFinal:
			consider(s.prCILogWaitInterval())
		case follow.wasLive && streams:
			consider(s.prCIFollowInterval())
		case follow.wasLive:
			consider(s.prCILiveInterval())
		}
	}
	if (phase.ciKnown && gitops.CIPipelineLive(phase.ci)) || time.Since(phase.actedAt) < ciActionFollowWindow {
		consider(s.prCILiveInterval())
	}
	if phase.ciKnown && phase.ci.ActionsUnavailable != "" {
		consider(ciCapabilityRetryDelay(phase.ci.ActionsRetryAt))
	}
	return next
}

// ciCapabilityRetryMax caps the wait before a pipeline whose capability
// read failed is read again, the capability backoff's own cap.
const ciCapabilityRetryMax = 15 * time.Minute

// ciCapabilityRetryDelay is the wait until a failed capability read may
// be asked again (git's backoff deadline, retryAt), so the pipeline is
// read once per backoff step and its flags return without a person
// asking: at least a moment, so a deadline just passed is not a busy
// loop, and at most ciCapabilityRetryMax.
func ciCapabilityRetryDelay(retryAt time.Time) time.Duration {
	return min(max(time.Until(retryAt), 10*time.Millisecond), ciCapabilityRetryMax)
}

func (s *Service) ciWantsPoll(phase *ciPhase) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return phase.ciDirty || !phase.ciKnown
}

// ciPollResult is a pipeline poll that changed what the phase shows: the
// new pipeline, or the new failure, and the sequence it was stamped with.
type ciPollResult struct {
	pipeline *gitops.CIPipeline
	fail     prForgeFailure
	seq      uint64
}

// pollCIPhase fetches the pipeline and folds it into the phase: compare
// and store under the lock, report only a change, dedup identical
// failures, store nothing on a dead pump. A background poll before a rate
// limit's release asks nothing; a person's request (an interactive ctx)
// still goes to the transport, whose gate decides. before runs in the
// critical section the poll starts in, once it is going ahead.
func (s *Service) pollCIPhase(ctx context.Context, phase *ciPhase, before func()) (ciPollResult, bool) {
	s.mu.Lock()
	if phase.core.DeadLocked() || (!forgeapi.IsInteractive(ctx) && time.Now().Before(phase.ciFail.release)) {
		s.mu.Unlock()
		return ciPollResult{}, false
	}
	if before != nil {
		before()
	}
	phase.ciDirty = false
	var prev *gitops.CIPipeline
	if phase.ciKnown {
		known := phase.ci
		prev = &known
	}
	// The followed jobs are the ones whose steps anyone shows.
	stepsFor := make([]string, 0, len(phase.follows))
	for jobID := range phase.follows {
		stepsFor = append(stepsFor, jobID)
	}
	s.mu.Unlock()

	pipeline, err := phase.fetch(ctx, prev, stepsFor)
	if err == nil {
		var encoded []byte
		encoded, err = json.Marshal(pipeline)
		if err == nil {
			s.mu.Lock()
			if phase.core.DeadLocked() {
				s.mu.Unlock()
				return ciPollResult{}, false
			}
			unchanged := phase.ciKnown && string(encoded) == string(phase.ciLast) && !phase.ciFail.failing()
			// The retry deadline is not on the wire, so it moves without a
			// frame: a capability read failing again sets a later one.
			phase.ci.ActionsRetryAt = pipeline.ActionsRetryAt
			var seq uint64
			if !unchanged {
				phase.ci = pipeline
				phase.ciKnown = true
				phase.ciLast = encoded
				phase.ciFail = prForgeFailure{}
				phase.core.seq = s.nextPRUpdateSeqLocked()
				seq = phase.core.seq
			}
			s.mu.Unlock()
			if unchanged {
				return ciPollResult{}, false
			}
			return ciPollResult{pipeline: &pipeline, seq: seq}, true
		}
	}
	fail := phase.failure(err)
	s.mu.Lock()
	if phase.core.DeadLocked() {
		s.mu.Unlock()
		return ciPollResult{}, false
	}
	duplicate := phase.ciFail.key == fail.key
	var seq uint64
	if !duplicate {
		phase.ciFail = fail
		phase.core.seq = s.nextPRUpdateSeqLocked()
		seq = phase.core.seq
	}
	s.mu.Unlock()
	if duplicate {
		return ciPollResult{}, false
	}
	log.Printf("pr updates: ci poll failed for %s (id: %s): %v", phase.name(), fail.correlationID, err)
	return ciPollResult{fail: fail, seq: seq}, true
}

// runCIPhase is one turn of the phase on its pump goroutine: the pipeline
// when asked or dirty (pollPipeline emits it in the owner's frame), then
// every followed log, each change emitted on pr:ci_log. It returns the
// delay until the phase wants its next turn, 0 for none.
func (s *Service) runCIPhase(ctx context.Context, phase *ciPhase, forced map[string]bool, poll bool, pollPipeline func(context.Context)) time.Duration {
	if poll || s.ciWantsPoll(phase) {
		pollPipeline(ctx)
	}
	for _, event := range s.pollCILogs(ctx, phase, forced) {
		s.emitPumpEvent(phase.core, event)
	}
	return s.ciInterval(phase)
}

// servePumpRequest runs on the pump goroutine: polls what the request asks
// for and emits what changed, then returns the pipeline poll's active
// failure when the request asked for one, the request's answer.
// runSnapshot is nil for a pump with no snapshot. The polls run under the
// pump's context, marked interactive: a person asked for them.
func (s *Service) servePumpRequest(phase *ciPhase, req prPumpRequest, runSnapshot func(ctx context.Context), runCI func(ctx context.Context, forced map[string]bool, pollPipeline bool)) error {
	ctx := forgeapi.WithInteractive(phase.core.Context())
	if req.snapshot && runSnapshot != nil {
		runSnapshot(ctx)
	}
	forced := make(map[string]bool, len(req.jobIDs))
	for _, jobID := range req.jobIDs {
		forced[jobID] = true
	}
	// A moved snapshot marks the pipeline dirty; runCI polls it then.
	runCI(ctx, forced, req.ci)
	if !req.ci {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if phase.ciFail.failing() {
		return errors.New(phase.ciFail.wire)
	}
	return nil
}
