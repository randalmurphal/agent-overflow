package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/transport"
)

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
	return a.reviewDiffService().Open(ctx, conn, action, transport.ScopeGitOperate, gitdiff.Options{IgnoreWhitespace: ignoreWhitespace}, func(string) (*gitdiff.Sides, error) {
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
	return a.reviewDiffService().Open(ctx, conn, action, transport.ScopeGitOperate, gitdiff.Options{IgnoreWhitespace: ignoreWhitespace}, func(string) (*gitdiff.Sides, error) {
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
// retry (Service.NotePRReadFailed), so an automatic read that fails cannot chain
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
			a.forgeService().NotePRReadFailed(pr)
		}
		return "", fmt.Errorf("%s: %w", action, err)
	}
	return workspace, nil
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
