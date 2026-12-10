package forgeapp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"time"

	"agent-overflow/internal/cilog"
	gitops "agent-overflow/internal/git"
)

// The log half of the CI phase (ci_phase.go). A followed job's log is
// downloaded into the CI log cache (ci_log_cache.go), pinned there while
// anyone follows it, and reported as its index: line and byte counts, the
// job's rows and the version its lines belong to. Its text never rides a
// frame; the frontend reads the lines it shows through GetPRCILogLines.

// maxPRCILogFollowsPerHandle bounds the jobs one subscription follows. A
// follow pins its log in the cache past the cache bound and costs one
// forge request per tick, serially, so an unbounded list is the same
// exhaustion surface maxPRUpdateHandles closes. A pane shows one log;
// this is far above any real UI.
const maxPRCILogFollowsPerHandle = 16

// ErrTooManyPRCILogFollows is returned when one call asks a subscription
// to follow more jobs than maxPRCILogFollowsPerHandle. Typed like
// ErrTooManyPRUpdateSubscriptions: retrying the same call never fixes it.
var ErrTooManyPRCILogFollows = fmt.Errorf("pr updates: too many CI log follows (limit %d)", maxPRCILogFollowsPerHandle)

// PRCILogEvent is the "pr:ci_log" frame for one followed job: its whole
// state, emitted whenever any of it changed. A log is one entity per
// repository and job (RepoKey, JobID: the cache's key), and the frame
// names the pump that follows it: PRKey for a PR pump, PipelineKey (with
// PRKey empty) for a pipeline pump.
type PRCILogEvent struct {
	PRKey       string `json:"prKey"`
	PipelineKey string `json:"pipelineKey,omitempty"`
	RepoKey     string `json:"repoKey"`
	JobID       string `json:"jobId"`
	PRCILogState
}

// PRCILogState is one followed job's log as the pump currently holds it:
// the index of the version in the CI log cache, never its text, which
// GetPRCILogLines reads a window at a time. A reader holding lines of
// version Version-1 keeps the first StableLines of them and reads the rest
// again; lines of any other version are read again. Sections are the
// job's rows (GitHub steps, GitLab sections) with their line ranges; a
// GitHub job's steps are listed before its log exists. Available is false
// while the forge cannot serve the log: it has not published it yet
// (GitHub answers 404 until the job's log blob exists, in practice once
// the job completed); the version held from before, if any, stays
// readable. Downloading is a download the forge cut off, resumed on the
// next poll. Error is the caller-safe summary of the last failure, with
// its kind fields (see PRUpdatedEvent).
type PRCILogState struct {
	Version     uint64          `json:"version"`
	TotalLines  int             `json:"totalLines"`
	TotalBytes  int64           `json:"totalBytes"`
	StableLines int             `json:"stableLines"`
	Sections    []cilog.Section `json:"sections"`
	Available   bool            `json:"available"`
	Downloading bool            `json:"downloading"`
	Error       string          `json:"error"`
	ErrorKind   string          `json:"errorKind"`
	Reserve     bool            `json:"reserve"`
	ResumeAt    string          `json:"resumeAt"`
	Seq         uint64          `json:"seq"`
}

// PRCILogFollowResult answers SetPRCILogFollows with the current state of
// every job the call asked to follow, keyed by job id.
type PRCILogFollowResult struct {
	Logs map[string]PRCILogState `json:"logs"`
}

// prCILogFollow is one followed job's log state, refcounted across the
// handles following it. Guarded by Service.mu; store and key are
// fixed at creation.
type prCILogFollow struct {
	refs  int
	store *cilog.Store
	key   cilog.Key
	// fetched is false until the first poll decided something about this
	// job (downloaded its log, found it unpublished, or failed).
	fetched bool
	// available: the forge served the log at the last fetch.
	available bool
	// downloading: a download was cut off after it made progress; the
	// next poll resumes it.
	downloading bool
	index       cilog.Index
	// fail is the active failure, as the pump's fail.
	fail prForgeFailure
	// wasLive is the job's liveness at the last poll; pendingFinal marks
	// the live-to-terminal transition until the final log is in hand.
	wasLive       bool
	pendingFinal  bool
	finalAttempts int
	seq           uint64
}

// prCILogWork is one followed job's work for a tick, decided under the
// lock: whether to ask the forge, and the job its rows are computed for.
type prCILogWork struct {
	jobID string
	store *cilog.Store
	key   cilog.Key
	live  bool
	fetch bool
	job   cilog.Job
}

// prCILogOutcome is what a tick did for one job, folded in under the lock.
type prCILogOutcome struct {
	work     prCILogWork
	fetched  bool
	result   cilog.FetchResult
	err      error
	index    cilog.Index
	indexErr error
}

// pollPRCILogs advances every followed job: decides under the lock what
// each needs, downloads and indexes outside it, and folds the results in.
// forced jobs (an RPC's) are fetched whatever their state; any other job
// held by a rate limit waits for its release. Every follow's index is
// read each tick, since its rows move with the pipeline's step states as
// well as with the log.
func (s *Service) pollCILogs(ctx context.Context, phase *ciPhase, forced map[string]bool) []PRCILogEvent {
	now := time.Now()
	s.mu.Lock()
	if phase.core.DeadLocked() || len(phase.follows) == 0 {
		s.mu.Unlock()
		return nil
	}
	work := make([]prCILogWork, 0, len(phase.follows))
	for jobID, follow := range phase.follows {
		job := gitops.FindCIJob(phase.ci, jobID)
		// A job the current pipeline no longer lists (the head moved on)
		// is terminal for following purposes: one final fetch, then idle.
		live := phase.ciKnown && job != nil && gitops.CIJobLive(job.Status)
		if follow.wasLive && !live {
			follow.pendingFinal = true
			follow.finalAttempts = 0
		}
		follow.wasLive = live
		held := !forced[jobID] && now.Before(follow.fail.release)
		fetch := !held && (live || forced[jobID] || !follow.fetched || follow.pendingFinal || follow.downloading || follow.fail.rateLimited())
		work = append(work, prCILogWork{jobID: jobID, store: follow.store, key: follow.key, live: live, fetch: fetch, job: ciLogJob(job)})
	}
	s.mu.Unlock()

	outcomes := make([]prCILogOutcome, 0, len(work))
	for _, w := range work {
		outcomes = append(outcomes, s.advanceCILog(ctx, phase.repo, w))
	}

	var events []PRCILogEvent
	s.mu.Lock()
	defer s.mu.Unlock()
	if phase.core.DeadLocked() {
		return nil
	}
	for _, out := range outcomes {
		follow := phase.follows[out.work.jobID]
		if follow == nil {
			// Unfollowed while the fetch ran.
			continue
		}
		if event, ok := s.foldCILogLocked(phase, follow, out, forced[out.work.jobID]); ok {
			events = append(events, event)
		}
	}
	return events
}

// advanceCILog downloads one job's log when the tick asks for it and
// reads its index. A log whose file went from under the cache (a user
// cleared it) was dropped by the read, so it is downloaded again now.
func (s *Service) advanceCILog(ctx context.Context, repo gitops.RepoReference, w prCILogWork) prCILogOutcome {
	out := prCILogOutcome{work: w}
	fetch := func() {
		out.fetched = true
		out.result, out.err = w.store.Fetch(ctx, w.key, s.ciLogSource(repo, w.jobID))
	}
	if w.fetch {
		fetch()
	}
	out.index, out.indexErr = w.store.Index(w.key, w.job)
	if errors.Is(out.indexErr, cilog.ErrLogGone) && out.err == nil {
		fetch()
		out.index, out.indexErr = w.store.Index(w.key, w.job)
	}
	return out
}

// foldCILogLocked applies one job's outcome to its follow and returns
// the frame to emit when its state changed, or on the first decision.
func (s *Service) foldCILogLocked(phase *ciPhase, follow *prCILogFollow, out prCILogOutcome, forced bool) (PRCILogEvent, bool) {
	before := prCILogStateLocked(follow)
	first := !follow.fetched
	var failure error
	if out.fetched {
		switch {
		case out.err == nil:
			follow.fetched = true
			follow.downloading = out.result.Partial
			if !out.result.Partial {
				follow.available = true
				follow.pendingFinal = false
				follow.finalAttempts = 0
			}
		case errors.Is(out.err, gitops.ErrCIJobLogNotFound):
			// The forge has not published the job's log yet: GitHub answers
			// 404 until the log blob exists, which in practice is once the
			// job completed, while the API can still report it running.
			// That is a wait, not a failure: the follow keeps asking at the
			// pace prCIInterval sets and shows the job as waiting, over the
			// log the cache holds from before, if any.
			follow.fetched = true
			follow.available = false
			follow.downloading = false
			if !out.work.live {
				follow.pendingFinal = true
				follow.finalAttempts++
			}
		default:
			failure = out.err
		}
	}
	switch {
	case out.indexErr == nil:
		follow.index = out.index
	case errors.Is(out.indexErr, cilog.ErrNoLog):
		follow.index = cilog.Index{Sections: cilog.SectionsWithoutLog(follow.key, out.work.job)}
	case failure == nil:
		failure = fmt.Errorf("read CI log: %w", out.indexErr)
	}
	switch {
	case failure != nil:
		fail := phase.failure(failure)
		if follow.pendingFinal && !fail.rateLimited() {
			follow.finalAttempts++
			if follow.finalAttempts >= prCILogFinalAttempts {
				follow.pendingFinal = false
			} else if !forced {
				// A failure right after completion may pass; the follow
				// cadence tries again quietly.
				return PRCILogEvent{}, false
			}
		}
		// A failed fetch is an answer: a terminal job is not asked again
		// until someone re-sends the follow (the Refresh button), or a
		// rate limit's release.
		follow.fetched = true
		follow.downloading = false
		if follow.fail.key != fail.key {
			follow.fail = fail
			log.Printf("pr updates: ci log failed for %s job=%s (id: %s): %v", phase.name(), out.work.jobID, fail.correlationID, failure)
		}
	case out.fetched:
		follow.fail = prForgeFailure{}
	}
	after := prCILogStateLocked(follow)
	if (!first || !follow.fetched) && reflect.DeepEqual(before, after) {
		return PRCILogEvent{}, false
	}
	follow.seq = s.nextPRUpdateSeqLocked()
	after.Seq = follow.seq
	return PRCILogEvent{PRKey: phase.prKey, PipelineKey: phase.pipelineKey, RepoKey: phase.repo.Key(), JobID: out.work.jobID, PRCILogState: after}, true
}

// prCILogStateLocked is a follow as the wire reports it.
func prCILogStateLocked(follow *prCILogFollow) PRCILogState {
	sections := follow.index.Sections
	if sections == nil {
		sections = []cilog.Section{}
	}
	return PRCILogState{
		Version:     follow.index.Version,
		TotalLines:  follow.index.TotalLines,
		TotalBytes:  follow.index.TotalBytes,
		StableLines: follow.index.StableLines,
		Sections:    sections,
		Available:   follow.available,
		Downloading: follow.downloading,
		Error:       follow.fail.wire,
		ErrorKind:   follow.fail.kind,
		Reserve:     follow.fail.reserve,
		ResumeAt:    follow.fail.resumeAt,
		Seq:         follow.seq,
	}
}

// releaseFollowsLocked drops every follow a handle holds (its follows);
// the caller clears its set.
func releaseFollowsLocked(phase *ciPhase, follows map[string]bool) {
	for jobID := range follows {
		dropFollowLocked(phase, jobID)
	}
}

// dropFollowLocked releases one handle's ref on a follow; a job nobody
// follows any more is unpinned, so the cache bound applies to its log.
func dropFollowLocked(phase *ciPhase, jobID string) {
	follow := phase.follows[jobID]
	if follow == nil {
		return
	}
	follow.refs--
	if follow.refs <= 0 {
		delete(phase.follows, jobID)
		follow.store.Unpin(follow.key)
	}
}

// SetPRCILogFollows replaces the set of CI job logs one PR subscription
// follows (SetPipelineFollows for a pipeline's). The pump polls every
// requested job now, so the reply carries each job's current log; from
// then on the pump keeps a live job's log moving through "pr:ci_log"
// frames until the job completes and its final log is in hand. An empty
// list stops following. Re-sending a job id fetches it again.
func (s *Service) SetPRCILogFollows(ctx context.Context, subscriptionID string, jobIDs []string) (PRCILogFollowResult, error) {
	if s.deps.ShuttingDown() {
		return PRCILogFollowResult{}, s.deps.ShutdownError
	}
	for _, jobID := range jobIDs {
		if err := gitops.ValidateCIJobID(jobID); err != nil {
			return PRCILogFollowResult{}, err
		}
	}
	return s.setCILogFollows(ctx, jobIDs, func() (*ciPhase, *map[string]bool, bool) {
		handle, ok := s.handles[subscriptionID]
		if !ok || handle.pump.DeadLocked() {
			return nil, nil, false
		}
		return &handle.pump.ciPhase, &handle.follows, true
	})
}

// setCILogFollows replaces one handle's follow set and has its pump fetch
// the requested jobs now, so the reply is the current state. lookup runs
// under Service.mu and names the handle's phase and follow set, or
// reports the subscription unknown.
func (s *Service) setCILogFollows(ctx context.Context, jobIDs []string, lookup func() (*ciPhase, *map[string]bool, bool)) (PRCILogFollowResult, error) {
	if len(jobIDs) > maxPRCILogFollowsPerHandle {
		return PRCILogFollowResult{}, ErrTooManyPRCILogFollows
	}
	var store *cilog.Store
	if len(jobIDs) > 0 {
		var err error
		if store, err = s.CILogs(); err != nil {
			return PRCILogFollowResult{}, err
		}
	}
	s.mu.Lock()
	phase, handleFollows, ok := lookup()
	if !ok {
		s.mu.Unlock()
		return PRCILogFollowResult{}, errPRUpdatesUnknownSubscription
	}
	want := make(map[string]bool, len(jobIDs))
	for _, jobID := range jobIDs {
		want[jobID] = true
	}
	for jobID := range *handleFollows {
		if !want[jobID] {
			dropFollowLocked(phase, jobID)
			delete(*handleFollows, jobID)
		}
	}
	if *handleFollows == nil {
		*handleFollows = make(map[string]bool)
	}
	if phase.follows == nil {
		phase.follows = make(map[string]*prCILogFollow)
	}
	for jobID := range want {
		if (*handleFollows)[jobID] {
			continue
		}
		(*handleFollows)[jobID] = true
		follow := phase.follows[jobID]
		if follow == nil {
			follow = &prCILogFollow{store: store, key: CILogKey(phase.repo, jobID)}
			store.Pin(follow.key)
			phase.follows[jobID] = follow
			// A followed job's steps ride the pipeline, which the forge
			// fills only for followed jobs: poll it with this one in.
			phase.ciDirty = true
		}
		follow.refs++
	}
	s.mu.Unlock()

	result := PRCILogFollowResult{Logs: make(map[string]PRCILogState, len(jobIDs))}
	if len(jobIDs) == 0 {
		return result, nil
	}
	if err := phase.core.Request(ctx, prPumpRequest{jobIDs: jobIDs}); err != nil {
		return PRCILogFollowResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, jobID := range jobIDs {
		if follow := phase.follows[jobID]; follow != nil {
			result.Logs[jobID] = prCILogStateLocked(follow)
		}
	}
	return result, nil
}
