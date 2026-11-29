package app

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadapp"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
)

// The Pull requests page's "Open with agent" (docs/specs/pull-requests.md,
// "The page"): the threads already on a PR, and a new thread in a worktree
// on its head. A thread opened here in a linked worktree is recorded in
// thread_pull_requests, which is how the badge, "Threads on this MR" and
// the merged-PR cleanup find it: git status reports no PR for a fork's
// pr/N branch.

// PRThreadsRequest names a PR and its head branch as the page's list row
// holds them: HeadRefName is the source branch, CrossRepository a head in
// another repository (a fork), whose local branch is pr/N.
type PRThreadsRequest struct {
	ProjectID       string             `json:"projectId"`
	PR              gitops.PRReference `json:"pr"`
	HeadRefName     string             `json:"headRefName"`
	CrossRepository bool               `json:"crossRepository"`
}

// PRThread is one thread on a PR: its state as the sidebar shows it, the
// branch it works on and when it last changed (unix milliseconds).
type PRThread struct {
	ThreadID       string `json:"threadId"`
	Title          string `json:"title"`
	Status         string `json:"status"`
	WorktreeBranch string `json:"worktreeBranch"`
	UpdatedAt      int64  `json:"updatedAt"`
}

// ListThreadsOnPR lists the threads tracking req.PR (thread_pull_requests,
// in any project) and the project's threads on its local head branch
// (HeadRefName, or pr/N for a fork's head), each once, most recently
// updated first. Archived threads are left out.
//
//ao:scope git:operate
//ao:route selected
//ao:callerbound
func (a *App) ListThreadsOnPR(ctx context.Context, req PRThreadsRequest) ([]PRThread, error) {
	if err := a.requireScope(ctx, transport.ScopeThreadsRead, "ListThreadsOnPR lists threads"); err != nil {
		return nil, err
	}
	if err := req.PR.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.ProjectID) == "" {
		return nil, errors.New("list threads on PR: project is required")
	}
	branch := prLocalHead(req.HeadRefName, req.CrossRepository, req.PR.Number)
	tracked, err := a.store.ListThreadPullRequestsForPR(req.PR.Forge, req.PR.Host, req.PR.Project(), req.PR.Number)
	if err != nil {
		return nil, fmt.Errorf("list threads on PR: %w", err)
	}
	var threads []store.Thread
	seen := map[string]bool{}
	for _, row := range tracked {
		thread, err := a.store.GetOwnedThread(row.ThreadID)
		var moved *store.ThreadTransferError
		switch {
		case errors.As(err, &moved), errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return nil, fmt.Errorf("list threads on PR: %w", err)
		}
		if !thread.Archived && !seen[thread.ID] {
			seen[thread.ID] = true
			threads = append(threads, thread)
		}
	}
	if branch != "" {
		project, err := a.store.ListThreadsByProject(req.ProjectID)
		if err != nil {
			return nil, fmt.Errorf("list threads on PR: %w", err)
		}
		for _, thread := range project {
			if thread.Branch == branch && !seen[thread.ID] {
				seen[thread.ID] = true
				threads = append(threads, thread)
			}
		}
	}
	tools := a.threadTools()
	projector := tools.newThreadProjector()
	out := make([]PRThread, 0, len(threads))
	for _, thread := range threads {
		live, err := tools.LiveState(ctx, thread.ID)
		if err != nil {
			return nil, fmt.Errorf("list threads on PR: %w", err)
		}
		out = append(out, PRThread{
			ThreadID:       thread.ID,
			Title:          thread.Title,
			Status:         threadtools.State(projector.thread(thread), live),
			WorktreeBranch: thread.Branch,
			UpdatedAt:      thread.UpdatedAt,
		})
	}
	slices.SortStableFunc(out, func(x, y PRThread) int { return cmp.Compare(y.UpdatedAt, x.UpdatedAt) })
	return out, nil
}

// prLocalHead is the local branch a PR's head is checked out on: its head
// branch, or pr/N for a fork's.
func prLocalHead(headRefName string, crossRepository bool, number int) string {
	if crossRepository {
		return gitops.PRLocalBranch(number)
	}
	return strings.TrimSpace(headRefName)
}

// OpenPRThreadRequest is "New thread on BRANCH": the project the PR's
// repository is checked out in, the PR as the list row holds it, and the
// identity the merged-PR cleanup tracks it by (URL; NodeID, which GitHub's
// state reads need).
type OpenPRThreadRequest struct {
	ProjectID       string             `json:"projectId"`
	PR              gitops.PRReference `json:"pr"`
	HeadRefName     string             `json:"headRefName"`
	CrossRepository bool               `json:"crossRepository"`
	URL             string             `json:"url"`
	NodeID          string             `json:"nodeId"`
	Title           string             `json:"title"`
	// Seed is the composer draft the thread opens with ("Reviewing !N:
	// TITLE URL"); saved here, inside the same rollback as the worktree and
	// the record, so a thread is never left seedless or a branch behind.
	Seed string `json:"seed"`
}

// OpenPRThreadResult is the new thread, its worktree ("" when it runs in
// the project's own checkout) and its branch.
type OpenPRThreadResult struct {
	ThreadID     string `json:"threadId"`
	WorktreePath string `json:"worktreePath"`
	Branch       string `json:"branch"`
}

// OpenPRThread creates a thread on req.PR's head and records the PR for
// it. A head in this repository is checked out as its branch, fetched from
// origin when only origin has it; a fork's head is fetched from the forge's
// head ref into the local branch pr/N, which is refused when pr/N exists at
// another commit. The thread runs in a new worktree on that branch, or,
// when a checkout already has the branch, in that checkout as it stands
// (prHeadCheckout): git checks a branch out in one place at a time. A
// failure at any step, creating the thread included, removes the thread and
// takes back the worktree it cut and a local branch this call created
// (pr/N, or the local branch of a head only origin had) as far as they are
// still the call's own, and returns the cause; a checkout the call found is
// never touched. The frontend seeds the thread's draft.
//
//ao:scope git:operate
//ao:route selected
//ao:budget 12m
func (a *App) OpenPRThread(ctx context.Context, req OpenPRThreadRequest) (OpenPRThreadResult, error) {
	if a.shuttingDown.Load() {
		return OpenPRThreadResult{}, ErrShuttingDown
	}
	if err := a.requireScope(ctx, transport.ScopeThreadsOperate, "OpenPRThread creates a thread"); err != nil {
		return OpenPRThreadResult{}, err
	}
	if err := validateOpenPRThread(req); err != nil {
		return OpenPRThreadResult{}, err
	}
	project, err := a.store.GetProject(req.ProjectID)
	if err != nil {
		return OpenPRThreadResult{}, fmt.Errorf("open PR thread: %w", err)
	}
	repo, err := a.projectForgeRepository(ctx, project.ID)
	if err != nil {
		return OpenPRThreadResult{}, fmt.Errorf("open PR thread: %w", err)
	}
	if repo.Key() != req.PR.Repository().Key() {
		return OpenPRThreadResult{}, fmt.Errorf("open PR thread: %s is not a pull request of %s, the repository of %s", req.PR.Key(), repo.Key(), project.Name)
	}

	branch := strings.TrimSpace(req.HeadRefName)
	// fetchedTip is the commit pr/N was made at when this call made it, ""
	// when it did not.
	fetchedTip := ""
	if req.CrossRepository {
		var head string
		var created bool
		branch, head, created, err = a.gitCore().FetchPRBranch(ctx, project.Path, req.PR)
		if created {
			fetchedTip = head
		}
		if err != nil {
			return OpenPRThreadResult{}, errors.Join(fmt.Errorf("open PR thread: %w", err), a.dropPRBranch(project.Path, branch, fetchedTip))
		}
	} else {
		// The create path cuts a new branch when the named one does not
		// exist, which would be a thread on the wrong code.
		exists, fetchErr, err := a.gitCore().BranchToCheckOut(ctx, project.Path, branch)
		if err != nil {
			return OpenPRThreadResult{}, fmt.Errorf("open PR thread: %w", err)
		}
		if !exists {
			if fetchErr != nil {
				return OpenPRThreadResult{}, fmt.Errorf("open PR thread: branch %s is not on origin as last fetched, and fetching origin failed: %w", branch, fetchErr)
			}
			return OpenPRThreadResult{}, fmt.Errorf("open PR thread: branch %s is not on origin", branch)
		}
	}
	held, inRoot, err := a.prHeadCheckout(project, branch)
	if err != nil {
		return OpenPRThreadResult{}, errors.Join(fmt.Errorf("open PR thread: %w", err), a.dropPRBranch(project.Path, branch, fetchedTip))
	}
	opts := CreateThreadOptions{ProjectID: project.ID}
	var head *threadapp.WorktreeCut
	switch {
	case inRoot:
		opts.Branch = branch
	case held != "":
		opts.WorktreePath, opts.Branch = held, branch
	default:
		// The branch is known to exist, so it is cut as that branch and
		// never read as a typed name (a head literally named refs/tags/x
		// stays a branch).
		head = &threadapp.WorktreeCut{Target: gitops.WorktreeTarget{Ref: gitops.BranchRef(branch), Exists: true}}
	}
	// A failed creation has already taken back the worktree it cut and a
	// branch the cut made; what is left to undo is the pr/N fetched above.
	thread, cut, err := a.createThreadCutting(ctx, opts, head, false)
	if err != nil {
		return OpenPRThreadResult{}, errors.Join(fmt.Errorf("open PR thread: %w", err), a.dropPRBranch(project.Path, branch, fetchedTip))
	}
	// The pr/N this call fetched is a branch it made, as the local branch of
	// a head only origin had is one the cut made: undoing the cut deletes
	// either only while it is still at the commit it was made at.
	if cut.Tip == "" {
		cut.Tip = fetchedTip
	}
	// The record is of a thread in a linked worktree, which is what the
	// merged-PR cleanup removes. A thread in the project's own checkout has
	// none: "Threads on this MR" finds it by its branch.
	if thread.WorktreePath != "" {
		_, err = a.store.RecordOpenThreadPullRequest(store.ThreadPullRequest{
			ThreadID: thread.ID, Forge: req.PR.Forge, Host: req.PR.Host, Project: req.PR.Project(), Number: req.PR.Number,
			URL: strings.TrimSpace(req.URL), NodeID: strings.TrimSpace(req.NodeID), Branch: thread.Branch,
			WorktreePath: thread.WorktreePath, SeenOpenAt: time.Now().UnixMilli(),
		})
		if err != nil {
			cause := fmt.Errorf("open PR thread: record the pull request: %w", err)
			return OpenPRThreadResult{}, errors.Join(cause, a.rollBackCreatedThread("open PR thread", project, thread, cut))
		}
	}
	if seed := strings.TrimSpace(req.Seed); seed != "" {
		if err := a.SaveDraft(ctx, thread.ID, seed, nil, nil, nil); err != nil {
			cause := fmt.Errorf("open PR thread: seed the draft: %w", err)
			return OpenPRThreadResult{}, errors.Join(cause, a.rollBackCreatedThread("open PR thread", project, thread, cut))
		}
	}
	return OpenPRThreadResult{ThreadID: thread.ID, WorktreePath: thread.WorktreePath, Branch: thread.Branch}, nil
}

// prHeadCheckout is the checkout of project that has branch checked out:
// the path of a linked worktree, or inRoot for the project's own checkout.
// Neither when no checkout has it. Checkouts are read from git, so a
// worktree made outside the app is one too.
func (a *App) prHeadCheckout(project store.Project, branch string) (held string, inRoot bool, err error) {
	worktrees, err := a.gitCore().ListWorktrees(project.Path)
	if err != nil {
		return "", false, fmt.Errorf("list the checkouts of %s: %w", project.Name, err)
	}
	for _, worktree := range worktrees {
		if worktree.Branch != branch {
			continue
		}
		if gitops.SameFilesystemPath(worktree.Path, project.Path) {
			return "", true, nil
		}
		return worktree.Path, false, nil
	}
	return "", false, nil
}

func validateOpenPRThread(req OpenPRThreadRequest) error {
	if strings.TrimSpace(req.ProjectID) == "" {
		return errors.New("open PR thread: project is required")
	}
	if err := req.PR.Validate(); err != nil {
		return fmt.Errorf("open PR thread: %w", err)
	}
	if strings.TrimSpace(req.URL) == "" {
		return errors.New("open PR thread: the pull request URL is required")
	}
	// The merged-PR cleanup reads a GitHub PR's state by its node id.
	if req.PR.Forge == "github" && strings.TrimSpace(req.NodeID) == "" {
		return errors.New("open PR thread: a GitHub pull request's node id is required")
	}
	if !req.CrossRepository {
		if err := gitops.ValidateBranchName(strings.TrimSpace(req.HeadRefName)); err != nil {
			return fmt.Errorf("open PR thread: head branch: %w", err)
		}
	}
	return nil
}

// rollBackCreatedThread undoes a thread a call created (OpenPRThread,
// StartTicketThread) when a later step of the call failed: the thread, by
// the family delete (its setup stopped and joined, its link ended and the
// tracker service told), then the worktree it cut and a local branch the
// call made, as far as both are still the cut's alone
// (gitops.Core.UndoCut). A checkout or branch kept because it holds work
// that is not the cut's is named in the error with why. Every step runs;
// their failures are returned together, and logged under op.
func (a *App) rollBackCreatedThread(op string, project store.Project, thread store.Thread, cut threadapp.CutWorktree) error {
	var errs []error
	if err := a.deleteThread(thread.ID); err != nil {
		errs = append(errs, fmt.Errorf("delete thread %s: %w", thread.ID, err))
	}
	if cut.Path != "" {
		errs = append(errs, a.undoWorktreeCut(project.Path, cut.Path, cut.Branch, cut.Tip))
	}
	err := errors.Join(errs...)
	if err != nil {
		log.Printf("%s: roll back thread %s: %v", op, thread.ID, err)
	}
	return err
}

// dropPRBranch takes back the pr/N this call fetched before any worktree
// was cut on it, made at tip ("" when the call made none): only while it
// is still at tip and no checkout has it (gitops.Core.UndoCut).
func (a *App) dropPRBranch(projectPath, branch, tip string) error {
	if tip == "" {
		return nil
	}
	if err := a.gitCore().UndoCut(projectPath, "", branch, tip); err != nil {
		return fmt.Errorf("delete branch %s: %w", branch, err)
	}
	return nil
}
