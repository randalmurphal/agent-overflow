package workflowapp

import (
	"context"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/store"
)

// Git is the consumer-side git surface used by workflow disposition, discard,
// and PR follow-up. It deliberately excludes unrelated repository operations.
type Git interface {
	ListWorktrees(cwd string) ([]gitops.Worktree, error)
	WorkingTreeChanges(cwd string, limit int) ([]string, int, error)
	CountWorkingTreeChanges(cwd string) (int, error)
	RemoveWorktreeForce(cwd, path string, force bool) error
	DeleteBranch(cwd, branch string, force bool) error
	MergeBranch(cwd, base, head string) (gitops.MergeResult, error)
	HeadSHA(cwd string) (string, error)
	PushUnattended(cwd string) error
	CreatePR(ctx context.Context, cwd, title, body, base string, draft bool) (string, error)
	// ListOpenPRs is the open PRs whose head is branch of cwd's origin.
	ListOpenPRs(ctx context.Context, cwd, head string) ([]gitops.GitPR, error)
	// ReadPR is one forge read of the parts of a PR its caller names.
	ReadPR(ctx context.Context, ref gitops.PRReference, want gitops.PRReadParts, prev *gitops.CIPipeline, stepsFor []string) (gitops.PRRead, error)
}

type ListBranchCommitsFunc func(context.Context, string, string, string) ([]gitdiff.Commit, error)

type DispositionProfile struct {
	BaseBranch  string
	Disposition string
}

type TriageThreadInput struct {
	ID, Workspace, Branch, Title, Provider, Model string
	Project                                       store.Project
}

type Digest struct {
	WhatHappened string `json:"whatHappened"`
	WhatItNeeds  string `json:"whatItNeeds"`
}

// DispositionReceipt records what a disposition did. WorktreesRemoved counts
// the checkouts the landing's `cleanup: auto` removed; a `cleanup: manual`
// run removes none, so it stays zero and the receipt claims no cleanup.
type DispositionReceipt struct {
	Action           string         `json:"action"`
	Mode             string         `json:"mode,omitempty"`
	SHA              string         `json:"sha,omitempty"`
	PRRef            string         `json:"prRef,omitempty"`
	Base             string         `json:"base,omitempty"`
	CleanupFailed    bool           `json:"cleanupFailed,omitempty"`
	WorktreesRemoved int            `json:"worktreesRemoved,omitempty"`
	Discarded        *DiscardResult `json:"discarded,omitempty"`
	Policy           string         `json:"policy"`
	At               int64          `json:"at"`
}

type DiscardWorktree struct {
	ItemID              string
	UnitID              string
	Path                string
	Branch              string
	Base                string
	Present             bool
	Registered          bool
	DirtyFiles          []string
	DirtyFileCount      int
	UnmergedCommits     []gitdiff.Commit
	UnmergedCommitCount int
	Error               string
}

type DiscardPreview struct {
	ItemID      string
	Members     []string
	LiveMembers []string
	Worktrees   []DiscardWorktree
}

type DiscardResult struct {
	Members          []string `json:"members"`
	Cancelled        []string `json:"cancelled"`
	RemovedWorktrees []string `json:"removedWorktrees"`
	DeletedBranches  []string `json:"deletedBranches"`
}

// TreeLoss is the shared run-tree checkout projection used by run discard and
// project deletion. Exported fields let root's project-deletion adapter reuse
// the exact set without duplicating its ownership rules.
type TreeLoss struct {
	Members []store.WorkItem
	Live    []string
	Targets []WorktreeTarget
}

// WorktreeTarget is one checkout or branch a run tree owns. An empty Path is
// a branch whose checkout is already gone (a non-destructive cleanup or a
// retired fan-out unit kept it): discard still deletes it, and every
// checkout-only walker skips it.
type WorktreeTarget struct {
	ItemID string
	UnitID string
	Path   string
	Branch string
	Base   string
}

type WorktreeRegistry struct {
	Worktrees []gitops.Worktree
	Present   bool
}

type PRReviewComments struct {
	Count   int
	Threads []gitops.ReviewThread
}

type prCoordinates struct {
	Item    store.WorkItem
	Receipt DispositionReceipt
	Ref     gitops.PRReference
}
