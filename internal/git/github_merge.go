package git

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"agent-overflow/internal/forgeapi"
)

// GitHub's merge actions (ForgeMerger). Approve is an approving REST
// review pinned to the head; Unapprove dismisses the viewer's approving
// review (found with ViewerApproval when the caller has no id); Merge is
// mergePullRequest (then the head branch's REST delete
// when asked) or enablePullRequestAutoMerge; CancelAutoMerge is
// disablePullRequestAutoMerge; UpdateBranch is updatePullRequestBranch;
// MarkReady is markPullRequestReadyForReview. The PR-scoped mutations
// first read the PR's node id (PRMergeTarget), so each costs two GraphQL
// requests. Forge errors are returned as the transport reported them, for
// ExplainForgeError. Readiness and MergeOptions are derived in
// github_readiness.go. See docs/specs/pull-requests.md.

// githubPRTargetQuery reads what a merge action addresses: the PR's node
// id, its head branch and whether that is a fork's, whether the
// repository deletes merged branches itself, and whether the base merges
// only through a merge queue and the PR is in it.
var githubPRTargetQuery = forgeapi.NewDocument(forgeapi.ForgeGitHub, `query PRMergeTarget($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    deleteBranchOnMerge
    pullRequest(number: $number) { id headRefName isCrossRepository isMergeQueueEnabled isInMergeQueue }
  }
}`)

// The merge queue's mutations. A merge on a queue's base joins it now
// (enqueuePullRequest, which GitHub refuses unless the PR can join at
// once) or when ready (enablePullRequestAutoMerge with no method: the
// queue's applies), as GitHub's Merge when ready does.
var (
	githubEnqueuePRMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation EnqueuePR($pullRequestID: ID!, $expectedHeadOid: GitObjectID!) {
  enqueuePullRequest(input: {pullRequestId: $pullRequestID, expectedHeadOid: $expectedHeadOid}) { mergeQueueEntry { id } }
}`)
	githubDequeuePRMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation DequeuePR($pullRequestID: ID!) {
  dequeuePullRequest(input: {id: $pullRequestID}) { mergeQueueEntry { id } }
}`)
	githubEnableQueuedAutoMergeMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation EnableQueuedAutoMerge($pullRequestID: ID!, $expectedHeadOid: GitObjectID!) {
  enablePullRequestAutoMerge(input: {pullRequestId: $pullRequestID, expectedHeadOid: $expectedHeadOid}) { pullRequest { isInMergeQueue autoMergeRequest { enabledAt } } }
}`)
)

var githubMergePRMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation MergePR($pullRequestID: ID!, $method: PullRequestMergeMethod!, $expectedHeadOid: GitObjectID!) {
  mergePullRequest(input: {pullRequestId: $pullRequestID, mergeMethod: $method, expectedHeadOid: $expectedHeadOid}) { pullRequest { merged mergeCommit { oid } } }
}`)

var githubEnableAutoMergeMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation EnableAutoMerge($pullRequestID: ID!, $method: PullRequestMergeMethod!, $expectedHeadOid: GitObjectID!) {
  enablePullRequestAutoMerge(input: {pullRequestId: $pullRequestID, mergeMethod: $method, expectedHeadOid: $expectedHeadOid}) { pullRequest { autoMergeRequest { enabledAt } } }
}`)

var githubMergePRMessageMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation MergePRMessage($pullRequestID: ID!, $method: PullRequestMergeMethod!, $expectedHeadOid: GitObjectID!, $commitHeadline: String!, $commitBody: String!) {
  mergePullRequest(input: {pullRequestId: $pullRequestID, mergeMethod: $method, expectedHeadOid: $expectedHeadOid, commitHeadline: $commitHeadline, commitBody: $commitBody}) { pullRequest { merged mergeCommit { oid } } }
}`)

var githubEnableAutoMergeMessageMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation EnableAutoMergeMessage($pullRequestID: ID!, $method: PullRequestMergeMethod!, $expectedHeadOid: GitObjectID!, $commitHeadline: String!, $commitBody: String!) {
  enablePullRequestAutoMerge(input: {pullRequestId: $pullRequestID, mergeMethod: $method, expectedHeadOid: $expectedHeadOid, commitHeadline: $commitHeadline, commitBody: $commitBody}) { pullRequest { autoMergeRequest { enabledAt } } }
}`)

var githubDisableAutoMergeMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation DisableAutoMerge($pullRequestID: ID!) {
  disablePullRequestAutoMerge(input: {pullRequestId: $pullRequestID}) { pullRequest { autoMergeRequest { enabledAt } } }
}`)

var githubDismissReviewMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation DismissReview($reviewID: ID!, $message: String!) {
  dismissPullRequestReview(input: {pullRequestReviewId: $reviewID, message: $message}) { pullRequestReview { state } }
}`)

var githubUpdateBranchMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation UpdatePRBranch($pullRequestID: ID!, $expectedHeadOid: GitObjectID!) {
  updatePullRequestBranch(input: {pullRequestId: $pullRequestID, expectedHeadOid: $expectedHeadOid}) { pullRequest { id } }
}`)

var githubMarkReadyMutation = forgeapi.NewDocument(forgeapi.ForgeGitHub, `mutation MarkPRReady($pullRequestID: ID!) {
  markPullRequestReadyForReview(input: {pullRequestId: $pullRequestID}) { pullRequest { isDraft } }
}`)

// githubViewerApprovalQuery reads the reviewers' standing verdicts, for
// the viewer's own approval: latestOpinionatedReviews keeps an approval a
// later comment would hide in latestReviews.
var githubViewerApprovalQuery = forgeapi.NewDocument(forgeapi.ForgeGitHub, `query ViewerApproval($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) { latestOpinionatedReviews(first: 100) { nodes { id state viewerDidAuthor } } }
  }
}`)

// githubUnapproveMessage is the dismissal message Unapprove leaves on the
// review; GitHub requires one.
const githubUnapproveMessage = "Approval withdrawn"

// BranchKeptError is a merge GitHub completed whose requested head branch
// delete then failed. Outcome is the merge; Err is the delete's forge
// error. A caller that sees it reports the merge as done and the branch
// as still present.
type BranchKeptError struct {
	Outcome MergeOutcome
	Branch  string
	Err     error
}

func (e *BranchKeptError) Error() string {
	return fmt.Sprintf("merged, but the branch %s was not deleted: %v", e.Branch, e.Err)
}

func (e *BranchKeptError) Unwrap() error { return e.Err }

// githubPRTarget is PRMergeTarget's answer.
type githubPRTarget struct {
	ID                  string
	HeadRefName         string
	IsCrossRepository   bool
	DeleteBranchOnMerge bool
	IsMergeQueueEnabled bool
	IsInMergeQueue      bool
}

// prTarget reads ref's node id and head for a mutation.
func (f *githubForge) prTarget(ctx context.Context, ref PRReference) (*forgeapi.Client, githubPRTarget, error) {
	client, err := f.writeClient(ctx, ref.Host)
	if err != nil {
		return nil, githubPRTarget{}, err
	}
	vars, err := githubPullVars(ref)
	if err != nil {
		return nil, githubPRTarget{}, err
	}
	var raw struct {
		Repository *struct {
			DeleteBranchOnMerge bool `json:"deleteBranchOnMerge"`
			PullRequest         *struct {
				ID                  string `json:"id"`
				HeadRefName         string `json:"headRefName"`
				IsCrossRepository   bool   `json:"isCrossRepository"`
				IsMergeQueueEnabled bool   `json:"isMergeQueueEnabled"`
				IsInMergeQueue      bool   `json:"isInMergeQueue"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if _, err := client.GraphQL(ctx, githubPRTargetQuery, vars, &raw); err != nil {
		return nil, githubPRTarget{}, err
	}
	if raw.Repository == nil || raw.Repository.PullRequest == nil || raw.Repository.PullRequest.ID == "" {
		return nil, githubPRTarget{}, fmt.Errorf("GitHub answered no pull request %s#%d on %s", ref.Project(), ref.Number, ref.Host)
	}
	pull := raw.Repository.PullRequest
	return client, githubPRTarget{
		ID: pull.ID, HeadRefName: pull.HeadRefName, IsCrossRepository: pull.IsCrossRepository, DeleteBranchOnMerge: raw.Repository.DeleteBranchOnMerge,
		IsMergeQueueEnabled: pull.IsMergeQueueEnabled, IsInMergeQueue: pull.IsInMergeQueue,
	}, nil
}

// validMergeHead checks a head sha argument.
func validMergeHead(headSHA string) (string, error) {
	headSHA = strings.TrimSpace(headSHA)
	if !mergeHeadSHAPattern.MatchString(headSHA) {
		return "", errors.New("the action requires the head commit sha the caller saw")
	}
	return headSHA, nil
}

// Approve submits an approving review pinned to headSHA (commit_id), the
// head the viewer saw. GitHub does not refuse an approval of a head that
// has moved: the review lands on that commit and shows as outdated.
func (f *githubForge) Approve(ctx context.Context, ref PRReference, headSHA string) error {
	headSHA, err := validMergeHead(headSHA)
	if err != nil {
		return err
	}
	if _, _, err := splitGitHubProject(ref.Project()); err != nil {
		return err
	}
	client, err := f.writeClient(ctx, ref.Host)
	if err != nil {
		return err
	}
	return postGitHubReview(ctx, client, ref, githubReviewIn{Event: githubReviewEvent(ReviewVerdictApprove), CommitID: headSHA})
}

// errNoApprovalToWithdraw is the refusal of an Unapprove that finds no
// standing approval of the viewer's.
var errNoApprovalToWithdraw = errors.New("no approving review of the viewer's")

// Unapprove dismisses the viewer's own standing approval, with a message
// GitHub requires, and reads the review's state back. The review is
// resolved here (ViewerApproval: the viewer's APPROVED entry of
// latestOpinionatedReviews), never named by the caller, so no other
// login's review and no review of another pull request can be dismissed
// through it. With no standing approval the answer is a *ForgeActionError
// of kind refused, "You have no approval to withdraw.", and nothing is
// dismissed.
func (f *githubForge) Unapprove(ctx context.Context, ref PRReference) error {
	client, err := f.writeClient(ctx, ref.Host)
	if err != nil {
		return err
	}
	approvalID, err := viewerApprovalID(ctx, client, ref)
	if err != nil {
		return err
	}
	var raw struct {
		Dismiss *struct {
			PullRequestReview *struct {
				State string `json:"state"`
			} `json:"pullRequestReview"`
		} `json:"dismissPullRequestReview"`
	}
	if _, err := client.GraphQL(ctx, githubDismissReviewMutation, map[string]any{"reviewID": approvalID, "message": githubUnapproveMessage}, &raw); err != nil {
		return err
	}
	if raw.Dismiss == nil || raw.Dismiss.PullRequestReview == nil {
		return fmt.Errorf("GitHub reported no state for review %s after dismissing it", approvalID)
	}
	if state := raw.Dismiss.PullRequestReview.State; !strings.EqualFold(state, "DISMISSED") {
		return fmt.Errorf("GitHub reported review %s as %s after dismissing it", approvalID, state)
	}
	return nil
}

// viewerApprovalID is the node id of the viewer's standing approval of
// ref.
func viewerApprovalID(ctx context.Context, client *forgeapi.Client, ref PRReference) (string, error) {
	reviews, err := githubOpinions(ctx, client, ref)
	if err != nil {
		return "", err
	}
	for _, review := range reviews {
		if review.ViewerDidAuthor && strings.EqualFold(review.State, "APPROVED") && review.ID != "" {
			return review.ID, nil
		}
	}
	return "", &ForgeActionError{Kind: ForgeErrorRefused, Message: "You have no approval to withdraw.", Err: errNoApprovalToWithdraw}
}

// Merge merges with req.Method only while the head is req.HeadSHA
// (expectedHeadOid), or with req.AutoMerge arms auto-merge with that
// method and head. After a merge, req.DeleteBranch deletes the head branch
// unless the repository deletes merged branches itself; a fork's branch
// is not the repository's to delete, so asking for it is refused before
// merging. A delete that fails after the merge returns the merge's
// outcome with a *BranchKeptError. A merge GitHub answers without merging
// returns neither Merged nor AutoMerge and deletes nothing; the caller
// follows the PR's next poll.
func (f *githubForge) Merge(ctx context.Context, ref PRReference, req MergeRequest) (MergeOutcome, error) {
	if err := req.Validate(); err != nil {
		return MergeOutcome{}, err
	}
	client, target, err := f.prTarget(ctx, ref)
	if err != nil {
		return MergeOutcome{}, err
	}
	if target.IsMergeQueueEnabled {
		return joinGitHubMergeQueue(ctx, client, ref, target, req)
	}
	if req.Method == "" {
		return MergeOutcome{}, fmt.Errorf("%s#%d merges with a method: its base has no merge queue", ref.Project(), ref.Number)
	}
	vars := map[string]any{"pullRequestID": target.ID, "method": githubMergeMethodEnum(req.Method), "expectedHeadOid": strings.TrimSpace(req.HeadSHA)}
	mergeDoc, autoDoc := githubMergePRMutation, githubEnableAutoMergeMutation
	if m := req.CommitMessage; m != nil {
		// The edited message rides its own operations, so a merge that
		// leaves the default sends the same request as before.
		vars["commitHeadline"], vars["commitBody"] = m.Title, m.Body
		mergeDoc, autoDoc = githubMergePRMessageMutation, githubEnableAutoMergeMessageMutation
	}
	if req.AutoMerge {
		var raw struct {
			Enable *struct {
				PullRequest *struct {
					AutoMergeRequest *struct {
						EnabledAt string `json:"enabledAt"`
					} `json:"autoMergeRequest"`
				} `json:"pullRequest"`
			} `json:"enablePullRequestAutoMerge"`
		}
		if _, err := client.GraphQL(ctx, autoDoc, vars, &raw); err != nil {
			return MergeOutcome{}, err
		}
		if raw.Enable == nil || raw.Enable.PullRequest == nil || raw.Enable.PullRequest.AutoMergeRequest == nil {
			return MergeOutcome{}, fmt.Errorf("GitHub reported no auto-merge on %s#%d after enabling it", ref.Project(), ref.Number)
		}
		return MergeOutcome{AutoMerge: true}, nil
	}
	if req.DeleteBranch && target.IsCrossRepository {
		return MergeOutcome{}, fmt.Errorf("the head branch of %s#%d is in another repository, so it cannot be deleted from here", ref.Project(), ref.Number)
	}
	var raw struct {
		Merge *struct {
			PullRequest *struct {
				Merged      bool          `json:"merged"`
				MergeCommit *githubOIDRaw `json:"mergeCommit"`
			} `json:"pullRequest"`
		} `json:"mergePullRequest"`
	}
	if _, err := client.GraphQL(ctx, mergeDoc, vars, &raw); err != nil {
		return MergeOutcome{}, err
	}
	if raw.Merge == nil || raw.Merge.PullRequest == nil {
		return MergeOutcome{}, fmt.Errorf("GitHub reported no pull request state after merging %s#%d", ref.Project(), ref.Number)
	}
	if !raw.Merge.PullRequest.Merged {
		return MergeOutcome{}, nil
	}
	outcome := MergeOutcome{Merged: true}
	if commit := raw.Merge.PullRequest.MergeCommit; commit != nil {
		outcome.SHA = commit.OID
	}
	if req.DeleteBranch && !target.DeleteBranchOnMerge {
		if err := deleteGitHubBranch(ctx, client, ref, target.HeadRefName); err != nil {
			return outcome, &BranchKeptError{Outcome: outcome, Branch: target.HeadRefName, Err: err}
		}
	}
	return outcome, nil
}

// joinGitHubMergeQueue is Merge on a base that merges only through its
// merge queue, which this app never merges around: a PR already queued
// is answered as armed (gh: "already queued to merge"), a merge now joins
// the queue at the head the caller saw, and an auto-merge arms GitHub's
// join-when-ready. Each answers AutoMerge, as the GitLab train does: the
// forge merges the PR when its turn comes. The queue's own method and
// branch handling apply, so req.Method and DeleteBranch are not sent; an
// edited commit message, which the queue takes no parameter for, is
// refused before the write.
func joinGitHubMergeQueue(ctx context.Context, client *forgeapi.Client, ref PRReference, target githubPRTarget, req MergeRequest) (MergeOutcome, error) {
	if req.CommitMessage != nil {
		return MergeOutcome{}, &ForgeActionError{Kind: ForgeErrorRefused, Message: "This branch merges through a merge queue, which takes no commit message."}
	}
	if target.IsInMergeQueue {
		return MergeOutcome{AutoMerge: true}, nil
	}
	vars := map[string]any{"pullRequestID": target.ID, "expectedHeadOid": strings.TrimSpace(req.HeadSHA)}
	if req.AutoMerge {
		var raw struct {
			Enable *struct {
				PullRequest *struct {
					IsInMergeQueue   bool `json:"isInMergeQueue"`
					AutoMergeRequest *struct {
						EnabledAt string `json:"enabledAt"`
					} `json:"autoMergeRequest"`
				} `json:"pullRequest"`
			} `json:"enablePullRequestAutoMerge"`
		}
		if _, err := client.GraphQL(ctx, githubEnableQueuedAutoMergeMutation, vars, &raw); err != nil {
			return MergeOutcome{}, err
		}
		// A PR that could merge now joins the queue at once instead.
		if pull := raw.Enable; pull != nil && pull.PullRequest != nil && (pull.PullRequest.IsInMergeQueue || pull.PullRequest.AutoMergeRequest != nil) {
			return MergeOutcome{AutoMerge: true}, nil
		}
		return MergeOutcome{}, fmt.Errorf("GitHub reported %s#%d neither queued nor set to join its merge queue", ref.Project(), ref.Number)
	}
	var raw struct {
		Enqueue *struct {
			Entry *struct {
				ID string `json:"id"`
			} `json:"mergeQueueEntry"`
		} `json:"enqueuePullRequest"`
	}
	if _, err := client.GraphQL(ctx, githubEnqueuePRMutation, vars, &raw); err != nil {
		return MergeOutcome{}, err
	}
	if raw.Enqueue == nil || raw.Enqueue.Entry == nil {
		return MergeOutcome{}, fmt.Errorf("GitHub reported no merge queue entry for %s#%d after adding it", ref.Project(), ref.Number)
	}
	return MergeOutcome{AutoMerge: true}, nil
}

// dequeueGitHubPR takes a queued PR out of its base's merge queue.
func dequeueGitHubPR(ctx context.Context, client *forgeapi.Client, ref PRReference, target githubPRTarget) error {
	var raw struct {
		Dequeue *struct {
			Entry *struct {
				ID string `json:"id"`
			} `json:"mergeQueueEntry"`
		} `json:"dequeuePullRequest"`
	}
	if _, err := client.GraphQL(ctx, githubDequeuePRMutation, map[string]any{"pullRequestID": target.ID}, &raw); err != nil {
		return err
	}
	if raw.Dequeue == nil || raw.Dequeue.Entry == nil {
		return fmt.Errorf("GitHub reported no merge queue entry for %s#%d after removing it", ref.Project(), ref.Number)
	}
	return nil
}

// deleteGitHubBranch deletes refs/heads/branch of ref's repository. A
// branch already gone (422 "Reference does not exist") is deleted.
func deleteGitHubBranch(ctx context.Context, client *forgeapi.Client, ref PRReference, branch string) error {
	if strings.TrimSpace(branch) == "" {
		return errors.New("GitHub reported no head branch to delete")
	}
	segments := strings.Split(branch, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	path := githubRepoPath(ref.Repository()) + "/git/refs/heads/" + strings.Join(segments, "/")
	_, err := client.JSON(ctx, forgeapi.Request{Method: http.MethodDelete, Path: path}, nil)
	if status, ok := errors.AsType[*forgeapi.StatusError](err); ok && status.Status == http.StatusUnprocessableEntity &&
		strings.Contains(strings.ToLower(forgeBodyMessage(status.Body)), "reference does not exist") {
		return nil
	}
	return err
}

// CancelAutoMerge disarms the PR's auto-merge and reads back that none is
// armed.
func (f *githubForge) CancelAutoMerge(ctx context.Context, ref PRReference) error {
	client, target, err := f.prTarget(ctx, ref)
	if err != nil {
		return err
	}
	if target.IsInMergeQueue {
		// Removal from the queue is the queued PR's cancel, as on the
		// GitLab train.
		return dequeueGitHubPR(ctx, client, ref, target)
	}
	var raw struct {
		Disable *struct {
			PullRequest *struct {
				AutoMergeRequest *struct {
					EnabledAt string `json:"enabledAt"`
				} `json:"autoMergeRequest"`
			} `json:"pullRequest"`
		} `json:"disablePullRequestAutoMerge"`
	}
	if _, err := client.GraphQL(ctx, githubDisableAutoMergeMutation, map[string]any{"pullRequestID": target.ID}, &raw); err != nil {
		return err
	}
	if raw.Disable == nil || raw.Disable.PullRequest == nil {
		return fmt.Errorf("GitHub reported no pull request state after canceling auto-merge on %s#%d", ref.Project(), ref.Number)
	}
	if raw.Disable.PullRequest.AutoMergeRequest != nil {
		return fmt.Errorf("GitHub still reports auto-merge armed on %s#%d after canceling it", ref.Project(), ref.Number)
	}
	return nil
}

// UpdateBranch merges the base into the head while the head is headSHA
// (GitHub's default update method). GitHub runs it asynchronously; the
// next poll shows the new head.
func (f *githubForge) UpdateBranch(ctx context.Context, ref PRReference, headSHA string) error {
	headSHA, err := validMergeHead(headSHA)
	if err != nil {
		return err
	}
	client, target, err := f.prTarget(ctx, ref)
	if err != nil {
		return err
	}
	var raw struct {
		Update *struct {
			PullRequest *struct {
				ID string `json:"id"`
			} `json:"pullRequest"`
		} `json:"updatePullRequestBranch"`
	}
	if _, err := client.GraphQL(ctx, githubUpdateBranchMutation, map[string]any{"pullRequestID": target.ID, "expectedHeadOid": headSHA}, &raw); err != nil {
		return err
	}
	if raw.Update == nil || raw.Update.PullRequest == nil {
		return fmt.Errorf("GitHub reported no pull request after updating the branch of %s#%d", ref.Project(), ref.Number)
	}
	return nil
}

// MarkReady takes the PR out of draft and reads back that it is not one.
// An answer that does not say so leaves the write unconfirmed.
func (f *githubForge) MarkReady(ctx context.Context, ref PRReference) error {
	client, target, err := f.prTarget(ctx, ref)
	if err != nil {
		return err
	}
	var raw struct {
		Ready *struct {
			PullRequest *struct {
				IsDraft bool `json:"isDraft"`
			} `json:"pullRequest"`
		} `json:"markPullRequestReadyForReview"`
	}
	if _, err := client.GraphQL(ctx, githubMarkReadyMutation, map[string]any{"pullRequestID": target.ID}, &raw); err != nil {
		return writeOutcome(err)
	}
	if raw.Ready == nil || raw.Ready.PullRequest == nil {
		return &UnconfirmedWriteError{Err: fmt.Errorf("GitHub reported no pull request state after marking %s#%d ready", ref.Project(), ref.Number)}
	}
	if raw.Ready.PullRequest.IsDraft {
		return &UnconfirmedWriteError{Err: fmt.Errorf("GitHub still reports %s#%d as a draft after marking it ready", ref.Project(), ref.Number)}
	}
	return nil
}
