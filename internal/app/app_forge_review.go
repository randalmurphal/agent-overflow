package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/pump"
	"agent-overflow/internal/transport"
)

const defaultPRUpdateInterval = 45 * time.Second

// MaxPRUpdateInterval is the longest IsolationConfig.PRUpdateInterval: a
// pump's retry (pump.NextDelay) and the CI retry double a delay it caps.
const MaxPRUpdateInterval = time.Duration(math.MaxInt64 / 2)

// defaultPRUpdateRetryBase is the first retry delay after a failed poll;
// it doubles per failure up to the regular interval. A forge that was
// unreachable for one call (DNS not up yet at boot, a dropped connection)
// is usually back within seconds, and a pane should not wait out a whole
// interval to find out.
const defaultPRUpdateRetryBase = 5 * time.Second

// maxPRUpdateHandles bounds the outstanding SubscribePRUpdates handles for
// the whole app. Each distinct PR behind them costs a poll goroutine that
// sends forge requests every tick, so an unbounded handle map is a
// resource-exhaustion surface reachable by anything that can call the
// binding in a loop — a compromised renderer, a caller that never
// unsubscribes. Review panes are counted in single digits; this is three
// orders of magnitude above any real UI, and matches maxGitWatchHandles.
const maxPRUpdateHandles = 256

// ErrTooManyPRUpdateSubscriptions is returned once the handle cap is hit.
// Typed so the frontend can tell it apart from a PR that failed to fetch —
// this one is never fixed by retrying the same call.
var ErrTooManyPRUpdateSubscriptions = errors.New("pr updates: too many active subscriptions")

// PRUpdateSubscriptionResult is the wire shape returned by
// SubscribePRUpdates. ID is the per-caller handle used to unsubscribe and
// to report visibility; PRKey is the entity key "pr:updated" events are
// addressed by, which the frontend routes on.
//
// Error carries the pump's ACTIVE failure: the same caller-safe summary
// the last "pr:updated" frame carried, never the forge's own text, with
// its ErrorKind, Reserve and ResumeAt (see PRUpdatedEvent). The pump dedups
// identical failures, so a subscriber joining an outage gets no frame of
// its own; without this it would show the pump's stale snapshot with no
// banner until the forge recovered or failed differently. Seq stamps the
// pump state this result was read from, so the caller can tell a frame it
// missed during the join from one already folded in.
type PRUpdateSubscriptionResult struct {
	ID      string                `json:"id"`
	PRKey   string                `json:"prKey"`
	Detail  gitops.PRDetail       `json:"detail"`
	Threads []gitops.ReviewThread `json:"threads"`
	Events  []gitops.ReviewEvent  `json:"events"`
	// ReactionsUnavailable is the sentence saying the threads carry no
	// reactions because their read failed, and ThreadsTruncated the one
	// saying the threads are the first of more (gitops.PRRead).
	ReactionsUnavailable string `json:"reactionsUnavailable,omitempty"`
	ThreadsTruncated     string `json:"threadsTruncated,omitempty"`
	HeadSHA              string `json:"headSHA"`
	Error                string `json:"error"`
	ErrorKind            string `json:"errorKind"`
	Reserve              bool   `json:"reserve"`
	ResumeAt             string `json:"resumeAt"`
	Seq                  uint64 `json:"seq"`
	// CI is the pump's pipeline, nil until its first CI poll has answered
	// (the frame then follows on pr:ci_updated); CIError is the CI poll's
	// active failure, the same caller-safe summary as Error, with its kind
	// in CIErrorKind, CIReserve and CIResumeAt.
	CI          *gitops.CIPipeline `json:"ci"`
	CIError     string             `json:"ciError"`
	CIErrorKind string             `json:"ciErrorKind"`
	CIReserve   bool               `json:"ciReserve"`
	CIResumeAt  string             `json:"ciResumeAt"`
}

// PRUpdatedEvent is the shape pushed on the "pr:updated" channel, once per
// observed change per PR regardless of how many callers subscribed to it.
//
// It carries no subscription id on purpose: a pull request is one entity,
// and addressing its updates per subscriber is what let two panes on the
// same PR hold private copies that disagreed. Error is a fetch failure the
// consumer shows as state on the PR it names — an unreachable forge is a
// fact about the PR, not a log line — and is emitted (and cleared) only on
// change, like the snapshot itself. It is a CALLER-SAFE summary plus a
// correlation id (a setup failure's own message, which names the login to
// fix), never the forge's own text: see prForgeFailure. ErrorKind says
// which surface shows it: transient, rate_limited, setup or forge.
// ResumeAt (RFC 3339) is set for rate_limited only: when polling resumes,
// and Reserve marks a pause that keeps the pool's last tenth for the
// user's own actions rather than an exhausted pool.
//
// Seq is the pump-state sequence this frame was stamped with, under the
// same mutex that stored the state. A subscriber compares it against the
// Seq its SubscribePRUpdates result carried: anything at or below is
// already in that snapshot, anything above is a frame the join missed.
type PRUpdatedEvent struct {
	PRKey   string                `json:"prKey"`
	Detail  gitops.PRDetail       `json:"detail"`
	Threads []gitops.ReviewThread `json:"threads"`
	Events  []gitops.ReviewEvent  `json:"events"`
	// ReactionsUnavailable and ThreadsTruncated are as on
	// PRUpdateSubscriptionResult.
	ReactionsUnavailable string `json:"reactionsUnavailable,omitempty"`
	ThreadsTruncated     string `json:"threadsTruncated,omitempty"`
	HeadSHA              string `json:"headSHA"`
	Error                string `json:"error,omitempty"`
	ErrorKind            string `json:"errorKind,omitempty"`
	Reserve              bool   `json:"reserve,omitempty"`
	ResumeAt             string `json:"resumeAt,omitempty"`
	Seq                  uint64 `json:"seq"`
}

type prUpdateSnapshot struct {
	Detail               gitops.PRDetail       `json:"detail"`
	Threads              []gitops.ReviewThread `json:"threads"`
	Events               []gitops.ReviewEvent  `json:"events"`
	ReactionsUnavailable string                `json:"reactionsUnavailable,omitempty"`
	ThreadsTruncated     string                `json:"threadsTruncated,omitempty"`
}

// prUpdatePump is the App's per-PR poller: one ticker, one
// change-detection state, one wire stream, shared by every caller of that
// PR via refs. The goroutine exits when done is closed (the last caller
// unsubscribed) or the app's lifetime context ends.
//
// refs, active, dead, last, lastSnapshot, fail, graced and seq are all
// guarded by App.prUpdates.mu. The change-detection state is under
// the lock rather than owned by the goroutine because a JOINING subscriber
// reads it: it is handed the pump's own snapshot, its own active failure,
// and the sequence both were stamped with, instead of fetching one — which
// is what makes "one PR, one snapshot" true across subscribers rather than
// merely true per fetch. The poll's critical section is a compare and a few
// assignments — the fetch itself stays outside it. `dead` is set by the
// goroutine's own teardown: a pump whose loop exited (app lifetime context,
// panic) polls nothing ever again, so a caller must not be handed a
// reference on it — it would get a subscription that never emits and a
// visibility vote nothing reads.
type prUpdatePump struct {
	prKey string
	pr    gitops.PRReference
	// pumpCore is the goroutine's lifetime, the subscribers' refs and
	// visibility votes (paused while EVERY subscriber of this PR reports
	// itself hidden, so one visible client keeps the pump running for all
	// of them), the sequence and the request channel.
	pumpCore

	// last is the encoded form used for change detection; lastSnapshot is
	// the same observation decoded, kept so a joiner is served without
	// re-parsing (and without re-fetching). fail is the active fetch
	// failure (zero when healthy): its key is the dedup key and never
	// reaches the wire, its wire summary and kind are what the matching
	// frame carried and what a joiner is handed. graced marks a transient
	// failure the pump held back because a snapshot is on screen; the
	// retry reports it if it fails again. seq stamps the state this pump
	// currently holds, so a frame is orderable against the reference a
	// joiner took. readFailed is set by a local read of this PR that
	// failed (prRevisionWorkspace): the next successful poll emits even
	// when unchanged, and that frame is a pane's cue to retry.
	last         []byte
	lastSnapshot prUpdateSnapshot
	fail         prForgeFailure
	graced       bool
	readFailed   bool

	// The CI phase (app_ci_phase.go): the head pipeline and the followed
	// logs, under the same lock. ciStamp is the prCIStamp of the snapshot
	// the pipeline was last polled under; a snapshot poll that moves it
	// marks the phase dirty.
	ciPhase
	ciStamp string
}

// prUpdateReference is one caller's take on a pump: the handle plus the
// pump state AS OF the moment the reference was registered, all read in the
// one critical section so the three cannot describe different observations.
type prUpdateReference struct {
	id       string
	snapshot prUpdateSnapshot
	fail     prForgeFailure
	seq      uint64
	ci       *gitops.CIPipeline
	ciFail   prForgeFailure
}

// prUpdateHandle is one caller's reference on a pump. active mirrors the
// caller's last SetPRUpdatesActive report so a repeated call cannot
// double-count, and an unsubscribe releases exactly what that caller held.
//
// It names the pump by POINTER, not by PR key: a dead pump is replaced in
// the map by a fresh one under the same key, and a key-addressed handle
// would then decrement — and eventually tear down — a pump it never
// referenced.
type prUpdateHandle struct {
	// tie binds the handle's release to the connection that subscribed;
	// every removal of the handle unties it.
	tie  transport.Tie
	pump *prUpdatePump
	// ref is the handle on the pump core: its visibility vote and release.
	ref *pump.Handle[prPumpRequest]
	// follows are the job ids this caller follows the logs of
	// (SetPRCILogFollows); each holds one ref on the pump's follow.
	follows map[string]bool
}

// prUpdateKey is the entity key for a pull/merge request
// (gitops.PRReference.Key). It is the frontend's PR sourceKey minus its
// "pr:" prefix, deliberately: one spelling of "which PR" across the wire.
func prUpdateKey(pr gitops.PRReference) string {
	return pr.Key()
}

// GetPRDetail reads a PR's detail for the user who asked.
//
//ao:scope git:operate
//ao:route selected
func (a *App) GetPRDetail(ctx context.Context, pr gitops.PRReference) (gitops.PRDetail, error) {
	if a.shuttingDown.Load() {
		return gitops.PRDetail{}, ErrShuttingDown
	}
	if err := pr.Validate(); err != nil {
		return gitops.PRDetail{}, err
	}
	return a.gitCore().GetPRDetail(forgeapi.WithInteractive(ctx), pr)
}

// OpenPRDiff opens the PR's three-dot diff (merge base of the recorded base
// and the head, to the head) at rev, the revision of the PR snapshot the caller
// shows, computed in the referenced clone. userInitiated is whether a person
// asked for the read (prRevisionWorkspace).
//
//ao:scope git:operate
func (a *App) OpenPRDiff(ctx context.Context, ws WorkspaceRef, pr gitops.PRReference, rev gitops.PRRevision, ignoreWhitespace, userInitiated bool) (ReviewDiffOpened, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	const action = "open PR diff"
	workspace, err := a.prRevisionWorkspace(ctx, action, ws, pr, rev, userInitiated)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	return a.openReviewDiff(ctx, conn, action, transport.ScopeGitOperate, gitdiff.Options{IgnoreWhitespace: ignoreWhitespace}, func(string) (*gitdiff.Sides, error) {
		return gitdiff.MergeBaseSides(ctx, workspace, rev.BaseSHA, rev.HeadSHA)
	})
}

// ListPRCommits returns the commits a PR carries at rev (`base..head`,
// newest first, capped) and how many it carries (BranchCommitList),
// computed from the referenced clone. userInitiated is whether a person
// asked for the read (prRevisionWorkspace).
//
//ao:scope git:operate
func (a *App) ListPRCommits(ws WorkspaceRef, pr gitops.PRReference, rev gitops.PRRevision, userInitiated bool) (BranchCommitList, error) {
	ctx := a.lifeCtx()
	workspace, err := a.prRevisionWorkspace(ctx, "list PR commits", ws, pr, rev, userInitiated)
	if err != nil {
		return BranchCommitList{}, err
	}
	return gitdiff.ListCommitsRange(ctx, workspace, rev.BaseSHA, rev.HeadSHA)
}

// OpenPRCommitDiff opens the patch of a contiguous run of the PR's commits
// at rev: from the first parent of firstSHA (the older end) to lastSHA, read
// from the referenced clone (gitdiff.CommitRangeSides). Both ends must be in
// the commit list ListPRCommits answers for rev, firstSHA no newer than
// lastSHA. firstSHA == lastSHA is one commit's own change (first-parent
// diff); a run of more than one commit covering the whole list is refused,
// because OpenPRDiff reads the whole PR. userInitiated is whether a person
// asked for the read (prRevisionWorkspace).
//
//ao:scope git:operate
func (a *App) OpenPRCommitDiff(ctx context.Context, ws WorkspaceRef, pr gitops.PRReference, rev gitops.PRRevision, firstSHA, lastSHA string, ignoreWhitespace, userInitiated bool) (ReviewDiffOpened, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	const action = "open PR commit diff"
	workspace, err := a.prRevisionWorkspace(ctx, action, ws, pr, rev, userInitiated)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	return a.openReviewDiff(ctx, conn, action, transport.ScopeGitOperate, gitdiff.Options{IgnoreWhitespace: ignoreWhitespace}, func(string) (*gitdiff.Sides, error) {
		return gitdiff.CommitRangeSides(ctx, workspace, rev.BaseSHA, rev.HeadSHA, firstSHA, lastSHA)
	})
}

// prCloneWorkspace resolves the clone a PR read runs in: the caller's
// workspace, which must be a git repository. Every PR a review pane shows
// comes from its workspace's git status, so the clone always exists; a
// resolution failure is the caller's to see.
func (a *App) prCloneWorkspace(ctx context.Context, action string, ws WorkspaceRef) (string, error) {
	workspace, err := a.reviewWorkspace(action, ws)
	if err != nil {
		return "", err
	}
	isRepo, err := gitdiff.IsGitRepository(ctx, workspace)
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	if !isRepo {
		return "", fmt.Errorf("%s: workspace is not a git repository", action)
	}
	return workspace, nil
}

// prRevisionWorkspace is the shared entry of a PR read at rev: it resolves
// the clone and makes rev's commits present in it (EnsurePRObjects).
// userInitiated is whether a person asked for this read: only then may the
// fetch ask for credentials, and only then does a failure arm the PR pump's
// retry (notePRReadFailed), so an automatic read that fails cannot chain
// into another one on every poll.
func (a *App) prRevisionWorkspace(ctx context.Context, action string, ws WorkspaceRef, pr gitops.PRReference, rev gitops.PRRevision, userInitiated bool) (string, error) {
	if a.shuttingDown.Load() {
		return "", ErrShuttingDown
	}
	if err := pr.Validate(); err != nil {
		return "", err
	}
	if err := rev.Validate(); err != nil {
		return "", err
	}
	workspace, err := a.prCloneWorkspace(ctx, action, ws)
	if err != nil {
		return "", err
	}
	ensure := a.gitCore().EnsurePRObjectsUnattended
	if userInitiated {
		ensure = a.gitCore().EnsurePRObjects
	}
	if err := ensure(workspace, pr, rev); err != nil {
		if userInitiated {
			a.notePRReadFailed(pr)
		}
		return "", fmt.Errorf("%s: %w", action, err)
	}
	return workspace, nil
}

// notePRReadFailed has the PR's live pump emit its next successful poll
// even when nothing changed: the commits a read could not fetch are worth
// asking for again once the forge has answered, and that frame is when the
// reader retries. No pump, no reader to tell.
func (a *App) notePRReadFailed(pr gitops.PRReference) {
	a.prUpdates.mu.Lock()
	defer a.prUpdates.mu.Unlock()
	if pump := a.livePRUpdatePumpLocked(prUpdateKey(pr)); pump != nil {
		pump.readFailed = true
	}
}

// ListPRReviewThreads reads a PR's review threads for the user who asked.
//
//ao:scope git:operate
//ao:route selected
func (a *App) ListPRReviewThreads(ctx context.Context, pr gitops.PRReference) ([]gitops.ReviewThread, error) {
	if a.shuttingDown.Load() {
		return nil, ErrShuttingDown
	}
	if err := pr.Validate(); err != nil {
		return nil, err
	}
	return a.gitCore().ListReviewThreads(forgeapi.WithInteractive(ctx), pr)
}

// SubmitPRReviewResult is what a submit posted. PostedReplies counts the
// held replies GitHub posted after the review (GitLab publishes them with
// it). PartialFailurePath names a failed follow-up file comment's file and
// PartialFailureThreadID a failed reply's thread (a gone thread is kind
// not_found); the drafts that did not post stay drafts.
type SubmitPRReviewResult struct {
	PostedReview           bool   `json:"postedReview"`
	PostedFileComments     int    `json:"postedFileComments"`
	PostedReplies          int    `json:"postedReplies,omitempty"`
	PartialFailurePath     string `json:"partialFailurePath,omitempty"`
	PartialFailureThreadID string `json:"partialFailureThreadId,omitempty"`
	// PartialFailure is the failed follow-up's sentence and
	// PartialFailureKind its kind (git.ExplainForgeError), never the
	// forge's raw text.
	PartialFailure     string `json:"partialFailure,omitempty"`
	PartialFailureKind string `json:"partialFailureKind,omitempty"`
	// SentDraftIDs are the named drafts a draft submit posted and marked
	// sent; EditedDraftIDs the ones it posted that changed meanwhile and
	// stay drafts. Both empty for a submit without drafts.
	SentDraftIDs   []string `json:"sentDraftIds,omitempty"`
	EditedDraftIDs []string `json:"editedDraftIds,omitempty"`
	// Posted is a draft submit's own fact that the forge took a review
	// from it; Unconfirmed that the forge did not say whether it did. Both
	// false on every answer of a submit without drafts.
	Posted      bool `json:"posted,omitempty"`
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

// mapSubmitPRReviewResult turns a submit's result into the wire answer. A
// review that landed with a failed follow-up is a result, not an error,
// and carries the follow-up's failure explained for pr and action.
func mapSubmitPRReviewResult(pr gitops.PRReference, action gitops.ForgeAction, result gitops.SubmitReviewResult, err error) (SubmitPRReviewResult, error) {
	if err == nil {
		return SubmitPRReviewResult{
			PostedReview:       result.PostedReview,
			PostedFileComments: result.PostedFileComments,
			PostedReplies:      result.PostedReplies,
		}, nil
	}
	var partial *gitops.PartialSubmitError
	if errors.As(err, &partial) {
		mapped := SubmitPRReviewResult{
			PostedReview:           partial.PostedReview,
			PostedFileComments:     partial.PostedFileComments,
			PostedReplies:          partial.PostedReplies,
			PartialFailurePath:     partial.FailedPath,
			PartialFailureThreadID: partial.FailedThreadID,
		}
		mapped.PartialFailure = partial.Err.Error()
		if explained, ok := errors.AsType[*gitops.ForgeActionError](gitops.ExplainForgeError(pr, action, partial.Err)); ok {
			mapped.PartialFailure, mapped.PartialFailureKind = explained.Message, explained.Kind
		}
		// A step the method's budget stopped before it started.
		if exceeded, ok := errors.AsType[budgetExceeded](partial.Err); ok {
			mapped.PartialFailure, mapped.PartialFailureKind = exceeded.Error()+" before the rest was sent.", methodBudgetExceededCode
		}
		// The changes-requested thread is the review's summary: when it
		// failed alone, the sentence says so.
		if partial.Verdict == gitops.SubmitStepChangesThread && partial.VerdictErr == nil {
			mapped.PartialFailure = "Its changes-requested thread did not post, so the summary is kept to send again. " + mapped.PartialFailure
		}
		if partial.VerdictErr != nil {
			action, lead := gitops.ActionApprove, " The approval did not go through either: "
			if partial.Verdict == gitops.SubmitStepChangesThread {
				action, lead = gitops.ActionReview, " The changes-requested thread did not post either: "
			}
			verdict := partial.VerdictErr.Error()
			if explained, ok := errors.AsType[*gitops.ForgeActionError](gitops.ExplainForgeError(pr, action, partial.VerdictErr)); ok {
				verdict = explained.Message
			}
			mapped.PartialFailure += lead + verdict
		}
		if partial.Unconfirmed {
			mapped.PartialFailure = "The forge did not confirm it, so it may already be on the PR; check the PR before sending it again. " + mapped.PartialFailure
			mapped.PartialFailureKind = "unconfirmed"
		}
		return mapped, nil
	}
	return SubmitPRReviewResult{}, err
}

// SetPRThreadResolved resolves (or reopens) one review thread on the
// forge. threadID is the id ListPRReviewThreads reported for it — a
// GitHub review thread node id, a GitLab discussion id — and must be a
// thread of pr's. It runs as every PR write does (app_forge_merge.go):
// admitted, then settled with the PR's pump polling at once, a write the
// forge may have applied refreshing too.
//
// The answer is the forge's, not a local flag: the pump's poll re-reads
// the thread and the pane follows it, so a failure here leaves the badge
// showing what the forge actually holds.
//
//ao:scope git:operate
//ao:route selected
func (a *App) SetPRThreadResolved(ctx context.Context, pr gitops.PRReference, threadID string, resolved bool) (PRActionResult, error) {
	if err := a.admitPRAction(pr); err != nil {
		return PRActionResult{}, err
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return PRActionResult{}, errors.New("review thread id is required")
	}
	err := a.gitCore().SetThreadResolved(forgeapi.WithInteractive(ctx), pr, threadID, resolved)
	return a.settlePRAction(ctx, pr, gitops.ActionResolve, err)
}

// SubscribePRUpdates begins polling a pull request for detail/review-thread
// changes and returns the current snapshot plus the handle that releases it.
//
// One PR gets one pump however many callers subscribe to it: the first
// acquire starts the ticker, later ones take a reference, and the last
// release tears it down. The subscription is also released automatically
// when the calling WS connection drops (transport.ConnState cleanup); the
// frontend SHOULD still unsubscribe on unmount — the connection-tied
// cleanup is the safety net for unclean disconnects.
//
// A JOINER DOES NOT FETCH. The pump already holds the PR's current
// snapshot, so a second pane opening the same PR costs zero forge
// requests and, more importantly, cannot be handed a DIFFERENT snapshot
// than the one every other subscriber of that pump is showing. One pump,
// one snapshot: the fetch happens only on the path that creates a pump, and
// even there a pump that appeared concurrently wins and its snapshot is
// what the caller gets.
//
//ao:scope git:operate
//ao:route selected
func (a *App) SubscribePRUpdates(ctx context.Context, pr gitops.PRReference) (PRUpdateSubscriptionResult, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return PRUpdateSubscriptionResult{}, err
	}
	if a.shuttingDown.Load() {
		return PRUpdateSubscriptionResult{}, ErrShuttingDown
	}
	if err := pr.Validate(); err != nil {
		return PRUpdateSubscriptionResult{}, err
	}
	prKey := prUpdateKey(pr)

	// Join first, and REFUSE first: both are decided before any forge call,
	// so neither an ordinary second pane nor a caller past the handle cap
	// spawns a process.
	ref, joined, err := a.joinPRUpdatePump(prKey, conn)
	if err != nil {
		return PRUpdateSubscriptionResult{}, err
	}
	var start *prUpdatePump
	if !joined {
		// Fetched before the pump is registered so the first subscriber sees
		// the first result. A failing forge call does not fail the
		// subscribe: the pump is created carrying that failure (the result
		// reports it, with no snapshot) and retries on the error schedule,
		// so a forge that was unreachable for one call at boot recovers
		// without anyone reloading by hand. The fetch is the caller's, so
		// it ends with the call; a call that gave up learned nothing about
		// the forge and creates no pump. Opening the pane is the user's
		// action, so the fetch is marked interactive; the pump's polls are
		// not.
		fetched, err := a.fetchPRUpdateSnapshot(forgeapi.WithInteractive(ctx), pr)
		if err != nil && ctx.Err() != nil {
			return PRUpdateSubscriptionResult{}, err
		}
		var encoded []byte
		var fail prForgeFailure
		if err != nil {
			fail = a.newPRForgeFailure(pr, err)
			log.Printf("pr updates: first fetch failed for pr=%s (id: %s): %v", prKey, fail.correlationID, err)
			fetched = prUpdateSnapshot{}
		} else if encoded, err = encodePRUpdateSnapshot(fetched); err != nil {
			return PRUpdateSubscriptionResult{}, err
		}
		ref, start, err = a.createPRUpdatePump(pr, prKey, fetched, encoded, fail, conn)
		if err != nil {
			return PRUpdateSubscriptionResult{}, err
		}
	}
	if start != nil {
		a.prUpdates.wg.Go(func() { a.pumpPRUpdates(start) })
	}

	return PRUpdateSubscriptionResult{
		ID:                   ref.id,
		PRKey:                prKey,
		Detail:               ref.snapshot.Detail,
		Threads:              ref.snapshot.Threads,
		Events:               ref.snapshot.Events,
		ReactionsUnavailable: ref.snapshot.ReactionsUnavailable,
		ThreadsTruncated:     ref.snapshot.ThreadsTruncated,
		HeadSHA:              ref.snapshot.Detail.HeadSHA,
		Error:                ref.fail.wire,
		ErrorKind:            ref.fail.kind,
		Reserve:              ref.fail.reserve,
		ResumeAt:             ref.fail.resumeAt,
		Seq:                  ref.seq,
		CI:                   ref.ci,
		CIError:              ref.ciFail.wire,
		CIErrorKind:          ref.ciFail.kind,
		CIReserve:            ref.ciFail.reserve,
		CIResumeAt:           ref.ciFail.resumeAt,
	}, nil
}

// joinPRUpdatePump takes a reference on the live pump for prKey, if there
// is one, and hands back ITS snapshot. joined=false means the caller must
// fetch and create one. The handle cap is enforced here so a refusal costs
// nothing.
func (a *App) joinPRUpdatePump(prKey string, conn *transport.ConnState) (ref prUpdateReference, joined bool, err error) {
	a.prUpdates.mu.Lock()
	defer a.prUpdates.mu.Unlock()
	a.ensurePRUpdateMapsLocked()
	if len(a.prUpdates.handles) >= maxPRUpdateHandles {
		return prUpdateReference{}, false, ErrTooManyPRUpdateSubscriptions
	}
	pump := a.livePRUpdatePumpLocked(prKey)
	if pump == nil {
		return prUpdateReference{}, false, nil
	}
	handle, err := bindPumpHandle(conn, "pr updates", prUpdatesCleanupKey, a.unsubscribePRUpdates)
	if err != nil {
		return prUpdateReference{}, false, err
	}
	return a.takePRUpdateReferenceLocked(pump, handle), true, nil
}

// createPRUpdatePump registers a pump seeded with the caller's fetch. The
// cap and the pump map are re-checked because the fetch happened without
// the lock: a pump created concurrently WINS, and the caller joins it and
// takes its snapshot rather than being handed the one it just fetched —
// two subscribers of one pump must never start from different snapshots,
// however narrowly they raced. start is non-nil only when a pump was
// actually created and its goroutine still has to be launched.
func (a *App) createPRUpdatePump(
	pr gitops.PRReference,
	prKey string,
	snapshot prUpdateSnapshot,
	encoded []byte,
	fail prForgeFailure,
	conn *transport.ConnState,
) (ref prUpdateReference, start *prUpdatePump, err error) {
	a.prUpdates.mu.Lock()
	defer a.prUpdates.mu.Unlock()
	a.ensurePRUpdateMapsLocked()
	if len(a.prUpdates.handles) >= maxPRUpdateHandles {
		return prUpdateReference{}, nil, ErrTooManyPRUpdateSubscriptions
	}
	// The caller's handle comes first: a connection that is closing takes
	// none, and then no pump is made or published for it either.
	handle, err := bindPumpHandle(conn, "pr updates", prUpdatesCleanupKey, a.unsubscribePRUpdates)
	if err != nil {
		return prUpdateReference{}, nil, err
	}
	if existing := a.livePRUpdatePumpLocked(prKey); existing != nil {
		return a.takePRUpdateReferenceLocked(existing, handle), nil, nil
	}
	pump := &prUpdatePump{
		prKey:        prKey,
		pr:           pr,
		pumpCore:     a.newPumpCore(),
		last:         encoded,
		lastSnapshot: snapshot,
		fail:         fail,
	}
	pump.seq = a.nextPRUpdateSeqLocked()
	pump.ciPhase = ciPhase{
		core:  &pump.pumpCore,
		repo:  pr.Repository(),
		prKey: prKey,
		fetch: func(ctx context.Context, prev *gitops.CIPipeline, stepsFor []string) (gitops.CIPipeline, error) {
			return a.fetchPRCI(ctx, pr, prev, stepsFor)
		},
		failure: func(err error) prForgeFailure { return a.newPRForgeFailure(pr, err) },
	}
	ref = a.takePRUpdateReferenceLocked(pump, handle)
	a.prUpdates.pumps[prKey] = pump
	return ref, pump, nil
}

// nextPRUpdateSeqLocked stamps the next pump state. Callers hold
// a.prUpdates.mu, which is also what orders the stamp against the store it
// belongs to: a frame's seq is assigned in the same critical section that
// published the state it carries.
func (a *App) nextPRUpdateSeqLocked() uint64 {
	a.prUpdates.seq++
	return a.prUpdates.seq
}

func (a *App) ensurePRUpdateMapsLocked() {
	if a.prUpdates.pumps == nil {
		a.prUpdates.pumps = make(map[string]*prUpdatePump)
	}
	if a.prUpdates.handles == nil {
		a.prUpdates.handles = make(map[string]*prUpdateHandle)
	}
}

// livePRUpdatePumpLocked returns the pump serving prKey, or nil when there
// is none or the one there is dead. A dead pump reads as absent: its
// goroutine has already stopped polling, so sharing it would hand back a
// handle that receives nothing. The fresh pump replaces the map entry and
// the dead one's own drop leaves it alone (it checks identity) while still
// releasing exactly the handles that referenced IT.
func (a *App) livePRUpdatePumpLocked(prKey string) *prUpdatePump {
	pump, ok := a.prUpdates.pumps[prKey]
	if !ok || pump.DeadLocked() {
		return nil
	}
	return pump
}

// takePRUpdateReferenceLocked registers one handle against pump and returns
// it with the pump's current snapshot. A new subscriber is visible until it
// says otherwise, so a pump paused by the last hidden client resumes for it
// — and resuming nudges the loop, or the poll this subscriber is waiting
// for waits out a whole tick that the pause already made it miss.
//
// handle is tied to its connection (bindPumpHandle) in the same
// critical section, so the connection's end finds it however soon it
// comes.
func (a *App) takePRUpdateReferenceLocked(pump *prUpdatePump, handle pumpHandle) prUpdateReference {
	id := handle.id
	a.prUpdates.handles[id] = &prUpdateHandle{tie: handle.tie, pump: pump, ref: pump.TakeLocked()}
	ref := prUpdateReference{
		id:       id,
		snapshot: pump.lastSnapshot,
		fail:     pump.fail,
		seq:      pump.seq,
		ciFail:   pump.ciFail,
	}
	if pump.ciKnown {
		ci := pump.ci
		ref.ci = &ci
	}
	return ref
}

// UnsubscribePRUpdates releases a subscription, from whichever connection
// asks; the connection that subscribed is untied with the handle.
//
//ao:scope git:operate
//ao:route home
func (a *App) UnsubscribePRUpdates(ctx context.Context, subscriptionID string) error {
	a.unsubscribePRUpdates(subscriptionID)
	return nil
}

func prUpdatesCleanupKey(id string) string { return "pr-updates:" + id }

// SetPRUpdatesActive reports whether ONE subscriber currently wants its PR
// polled. The frontend drives it from document visibility so a hidden
// window stops sending forge requests every tick.
//
// The reports compose: a PR's pump polls while ANY of its subscribers is
// active, and pauses only once every one of them has gone quiet. Each
// handle remembers its own last report, so repeated calls in the same
// direction are idempotent and a hidden client that unsubscribes cannot
// leave a phantom vote behind.
//
// An unknown id is a no-op, not an error: visibility flips race scope
// switches and pane disposal, and losing that race is benign.
//
//ao:scope git:operate
//ao:route home
func (a *App) SetPRUpdatesActive(subscriptionID string, active bool) error {
	a.prUpdates.mu.Lock()
	handle, ok := a.prUpdates.handles[subscriptionID]
	if ok {
		handle.ref.VoteLocked(active)
	}
	a.prUpdates.mu.Unlock()
	return nil
}

func (a *App) pumpPRUpdates(pump *prUpdatePump) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("pr updates: pump panic for pr=%s: %v", pump.prKey, r)
		}
		// Self-clean if we exited on the app lifetime context or a panic.
		// The Unsubscribe path already dropped the pump before reaching
		// here; dropping again is a benign no-op.
		a.dropPRUpdatePump(pump)
	}()
	interval := a.prUpdatePollInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// missedTick makes resume-after-pause cheap for quick hide/show flips:
	// a wake only triggers an immediate poll when a tick actually elapsed
	// while paused; otherwise the regular ticker cadence resumes untouched.
	missedTick := false
	// A retrying pump (prUpdatePumpRetry) polls again on a doubling delay from the retry base up
	// to the interval, starting with the failure it was created with; a
	// healthy one rides the ticker alone. A rate-limited pump instead waits
	// for the failure's release (the pool's resume time plus the stagger)
	// and polls nothing before it: a tick or resume that lands earlier is
	// skipped.
	retry := a.newPumpRetry(interval)
	scheduleRetry := func() {
		retrying, release := a.prUpdatePumpRetry(pump)
		retry.Arm(retrying, release)
	}
	scheduleRetry()
	// The CI phase rides its own timer, re-armed from the pump's CI state
	// after every CI poll (ciInterval): nil while nothing is live. A CI
	// tick that lands while paused is folded into the resume poll.
	var ciTick <-chan time.Time
	missedCI := false
	// runSnapshot polls the detail, threads and events once and folds the
	// answer into the retry curve; the ticker and a merge action's refresh
	// request (servePRPumpRequest) both run it. ctx is the pump's, marked
	// interactive for the request.
	runSnapshot := func(ctx context.Context) {
		event, changed := a.pollPRUpdate(ctx, pump)
		scheduleRetry()
		if changed {
			a.emitPumpEvent(&pump.pumpCore, prUpdatedChannel.With(event))
		}
	}
	// ctx is the pump's, marked interactive when a person's request asked
	// for the poll (servePumpRequest).
	runCI := func(ctx context.Context, forced map[string]bool, pollPipeline bool) {
		missedCI = false
		delay := a.runCIPhase(ctx, &pump.ciPhase, forced, pollPipeline, func(ctx context.Context) {
			if event, changed := a.pollPRCI(ctx, pump); changed {
				a.emitPumpEvent(&pump.pumpCore, prCIUpdatedChannel.With(event))
			}
		})
		if delay > 0 {
			ciTick = time.After(delay)
		} else {
			ciTick = nil
		}
	}
	// The first pipeline read happens here rather than in Subscribe so a
	// subscribe stays one forge call; the result carries CI nil until the
	// frame lands.
	runCI(pump.Context(), nil, true)
	for {
		select {
		case <-pump.Done():
			return
		case <-pump.Context().Done():
			return
		case req := <-pump.Requests():
			req.Finish(a.servePumpRequest(&pump.ciPhase, req.Body(), runSnapshot, runCI))
			continue
		case <-ciTick:
			if pump.Paused() {
				missedTick = true
				missedCI = true
				ciTick = nil
				continue
			}
			runCI(pump.Context(), nil, true)
			continue
		case <-pump.Wake():
			if pump.Paused() || !missedTick {
				continue
			}
			missedTick = false
		case <-retry.C():
			if pump.Paused() {
				// Resume polls once; the retry curve restarts from there.
				retry.FiredWhilePaused()
				missedTick = true
				continue
			}
			missedTick = false
		case <-ticker.C:
			if pump.Paused() {
				missedTick = true
				continue
			}
			missedTick = false
		}
		if retry.Held() {
			// A rate limit holds the snapshot poll until its release, which
			// the retry timer is armed for; a resume after a pause re-arms
			// it.
			continue
		}
		runSnapshot(pump.Context())
		if missedCI || a.ciWantsPoll(&pump.ciPhase) {
			runCI(pump.Context(), nil, true)
		}
	}
}

// pollPRUpdate fetches one snapshot under ctx (the pump's, marked
// interactive when a person's action asked for the poll) and folds it
// into the pump's change detection. changed=false means the observation is identical to the last
// one broadcast — including a repeat of the same failure, which must not
// re-emit every tick while a forge is down.
//
// A dead pump stores nothing, stamps nothing and emits nothing, in either
// critical section. Per PR key, sequence order must equal content order —
// that is the whole basis of the frontend's watermark — and a detached
// pump's in-flight poll began BEFORE its replacement's, so a stamp taken
// after the replacement was created would outrank fresher content. With the
// guard, a pump only stores while live and successive pumps' live windows
// for a key cannot overlap.
func (a *App) pollPRUpdate(ctx context.Context, pump *prUpdatePump) (PRUpdatedEvent, bool) {
	snapshot, err := a.fetchPRUpdateSnapshot(ctx, pump.pr)
	if err == nil {
		var encoded []byte
		encoded, err = encodePRUpdateSnapshot(snapshot)
		if err == nil {
			// The fetch ran outside the lock; only the compare-and-store is
			// inside it, because a joining subscriber reads this state.
			a.prUpdates.mu.Lock()
			if pump.DeadLocked() {
				a.prUpdates.mu.Unlock()
				return PRUpdatedEvent{}, false
			}
			pump.graced = false
			unchanged := string(encoded) == string(pump.last) && !pump.fail.failing() && !pump.readFailed
			var seq uint64
			if !unchanged {
				pump.readFailed = false
				pump.last = encoded
				pump.lastSnapshot = snapshot
				pump.fail = prForgeFailure{}
				pump.seq = a.nextPRUpdateSeqLocked()
				seq = pump.seq
				// A moved head or check summary is the pipeline moving;
				// the loop polls it right after this snapshot goes out.
				if prCIStamp(snapshot) != pump.ciStamp {
					pump.ciDirty = true
				}
			}
			a.prUpdates.mu.Unlock()
			if unchanged {
				return PRUpdatedEvent{}, false
			}
			return PRUpdatedEvent{
				PRKey:                pump.prKey,
				Detail:               snapshot.Detail,
				Threads:              snapshot.Threads,
				Events:               snapshot.Events,
				ReactionsUnavailable: snapshot.ReactionsUnavailable,
				ThreadsTruncated:     snapshot.ThreadsTruncated,
				HeadSHA:              snapshot.Detail.HeadSHA,
				Seq:                  seq,
			}, true
		}
	}
	// The verbatim text can carry forge URLs and response bodies, and
	// "pr:updated" reaches every subscriber of the PR. The wire gets a
	// caller-safe summary plus a correlation id; the full text stays in the
	// server log, the same split internal/transport makes for RPC errors.
	// The id is minted before the lock so the summary STORED for joiners
	// and the one EMITTED here are the same string.
	fail := a.newPRForgeFailure(pump.pr, err)
	// Dedup BEFORE logging: a forge that is down fails identically every
	// tick, and logging first turned one outage into a log line every 45s
	// for as long as a pane stayed open.
	a.prUpdates.mu.Lock()
	if pump.DeadLocked() {
		a.prUpdates.mu.Unlock()
		return PRUpdatedEvent{}, false
	}
	// A transient failure while a snapshot is on screen and no failure is
	// shown is held back for one retry: a dropped connection usually
	// answers the retry, and a pane should not flash a banner for it. The
	// retry's failure, of any kind, is reported; a success in between
	// clears the grace and emits nothing (the snapshot is unchanged).
	if fail.kind == forgeFailureTransient && pump.last != nil && !pump.fail.failing() && !pump.graced {
		pump.graced = true
		a.prUpdates.mu.Unlock()
		log.Printf("pr updates: poll failed for pr=%s (id: %s), retrying before reporting it: %v", pump.prKey, fail.correlationID, err)
		return PRUpdatedEvent{}, false
	}
	pump.graced = false
	duplicate := pump.fail.key == fail.key
	var seq uint64
	if !duplicate {
		pump.fail = fail
		pump.seq = a.nextPRUpdateSeqLocked()
		seq = pump.seq
	}
	a.prUpdates.mu.Unlock()
	if duplicate {
		return PRUpdatedEvent{}, false
	}
	log.Printf("pr updates: poll failed for pr=%s (id: %s): %v", pump.prKey, fail.correlationID, err)
	// last is deliberately left alone: the failure does not invalidate the
	// snapshot consumers are still showing, and a recovery that returns
	// the same content must re-emit to clear the error, which the
	// failing() check above handles.
	return PRUpdatedEvent{
		PRKey:     pump.prKey,
		Error:     fail.wire,
		ErrorKind: fail.kind,
		Reserve:   fail.reserve,
		ResumeAt:  fail.resumeAt,
		Seq:       seq,
	}, true
}

// prUpdatePumpRetry reports whether the pump polls on the retry schedule,
// and for a rate limit the release it waits for. A failed observation
// retries; a transient failure held back for one retry counts as failing,
// since the retry is what reports it. So does a PR read with no base tip:
// GitLab fills a new merge request's diff_refs in after creating it, and
// the review cannot load until a poll carries them.
func (a *App) prUpdatePumpRetry(pump *prUpdatePump) (retrying bool, release time.Time) {
	a.prUpdates.mu.Lock()
	defer a.prUpdates.mu.Unlock()
	detail := pump.lastSnapshot.Detail
	awaitingBase := detail.Number > 0 && detail.BaseRefSHA == ""
	return pump.fail.failing() || pump.graced || awaitingBase, pump.fail.release
}

// unsubscribePRUpdates releases one caller's handle. The pump (and its
// change-detection state) survives until the last handle goes. Idempotent —
// unknown ids and double-unsubscribes are no-ops, because the
// connection-cleanup safety net may have run first on disconnect.
func (a *App) unsubscribePRUpdates(id string) {
	a.prUpdates.mu.Lock()
	handle, ok := a.prUpdates.handles[id]
	if !ok {
		a.prUpdates.mu.Unlock()
		return
	}
	delete(a.prUpdates.handles, id)
	handle.tie.Untie()
	pump := handle.pump
	releaseFollowsLocked(&pump.ciPhase, handle.follows)
	handle.follows = nil
	// The last release stops the pump under the same lock pollPRUpdate
	// stores under, so a poll this pump still has in flight cannot stamp
	// state (or a sequence) after a replacement pump exists — per key,
	// sequence order must match content order, and this pump's fetch began
	// before any successor's. dropPRUpdatePump re-stops harmlessly.
	if handle.ref.ReleaseLocked() {
		// Only if it is still the pump serving this key — a superseded
		// (dead) pump was replaced in the map and must not evict its
		// successor.
		if a.prUpdates.pumps[pump.prKey] == pump {
			delete(a.prUpdates.pumps, pump.prKey)
		}
	}
	a.prUpdates.mu.Unlock()
}

// dropPRUpdatePump removes a pump whose goroutine exited on its own (app
// lifetime context, panic) along with every handle that pointed at it —
// those handles name a stream that no longer exists.
//
// The stop goes on FIRST and unconditionally, so a Subscribe that takes
// the lock after this point mints a fresh pump instead of taking a
// reference on a goroutine that has stopped, and a request a caller is
// still waiting on is refused. The residual window is a Subscribe that
// took the lock BEFORE this ran: it is unclosable from here (the goroutine
// cannot stop the pump under the lock any earlier than its own teardown),
// and its handle's later calls are refused as an unknown subscription.
func (a *App) dropPRUpdatePump(pump *prUpdatePump) {
	a.prUpdates.mu.Lock()
	defer a.prUpdates.mu.Unlock()
	pump.StopLocked()
	if a.prUpdates.pumps[pump.prKey] == pump {
		delete(a.prUpdates.pumps, pump.prKey)
	}
	for id, handle := range a.prUpdates.handles {
		if handle.pump == pump {
			releaseFollowsLocked(&pump.ciPhase, handle.follows)
			handle.follows = nil
			delete(a.prUpdates.handles, id)
			handle.tie.Untie()
		}
	}
}

func (a *App) closePRUpdatePumps() {
	a.prUpdates.mu.Lock()
	ids := make([]string, 0, len(a.prUpdates.handles))
	for id := range a.prUpdates.handles {
		ids = append(ids, id)
	}
	a.prUpdates.mu.Unlock()
	for _, id := range ids {
		a.unsubscribePRUpdates(id)
	}
	// A pump whose handles all vanished with a dropped connection can
	// outlive them; close what is left so Wait() cannot block.
	a.prUpdates.mu.Lock()
	for key, pump := range a.prUpdates.pumps {
		delete(a.prUpdates.pumps, key)
		pump.StopLocked()
	}
	a.prUpdates.mu.Unlock()
	a.closePipelinePumps()
	a.closePRListPump()
	a.prUpdates.wg.Wait()
}

func (a *App) fetchPRUpdateSnapshot(ctx context.Context, pr gitops.PRReference) (prUpdateSnapshot, error) {
	if a.prUpdates.fetchFn != nil {
		return a.prUpdates.fetchFn(ctx, pr)
	}
	// One forge read per tick: the detail, threads and events together.
	// The CI phase reads the pipeline on its own cadence (fetchPRCI).
	read, err := a.gitCore().ReadPR(ctx, pr, gitops.PRReadParts{Detail: true, Threads: true, Events: true}, nil, nil)
	if err != nil {
		return prUpdateSnapshot{}, err
	}
	return prUpdateSnapshot{Detail: read.Detail, Threads: read.Threads, Events: read.Events, ReactionsUnavailable: read.ReactionsUnavailable, ThreadsTruncated: read.ThreadsTruncated}, nil
}

func (a *App) prUpdatePollInterval() time.Duration {
	if a.prUpdates.interval > 0 {
		return a.prUpdates.interval
	}
	return defaultPRUpdateInterval
}

func (a *App) prUpdateRetryBase() time.Duration {
	if a.prUpdates.retryBase > 0 {
		return a.prUpdates.retryBase
	}
	return defaultPRUpdateRetryBase
}

func encodePRUpdateSnapshot(snapshot prUpdateSnapshot) ([]byte, error) {
	return json.Marshal(snapshot)
}
