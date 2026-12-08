package git

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Committed-object handoff for a workflow element placed on another computer.
// Objects cross with WriteTransferObjects / ImportTransferObjects; these are
// the reads and the one checked mutation around them. Nothing here fetches,
// pushes, resets or touches a branch other than the run-owned one named.

// workflowHandoffRefPrefix holds the commits a handoff imported, so git keeps
// them while the run decides what to do with them, and keeps a result the run
// could not adopt recoverable by name.
const workflowHandoffRefPrefix = "refs/ao/workflow-remote/"

var handoffRefName = regexp.MustCompile(`^[0-9a-f][0-9a-f-]{7,63}$`)

// ErrHandoffMoved is a fast-forward refused because the workspace is no
// longer where the dispatched work started: its HEAD moved, or it has
// uncommitted changes. The output commit stays pinned and recoverable.
var ErrHandoffMoved = errors.New("the workspace moved since the work was sent")

// ErrHandoffNotDescendant is an output commit that does not build on the
// commit the work was sent at.
var ErrHandoffNotDescendant = errors.New("the returned commit does not descend from the commit the work started at")

// CommitExists reports whether sha names a commit in the repository at cwd.
func (c *Core) CommitExists(ctx context.Context, cwd, sha string) (bool, error) {
	if !validTransferOID(sha) {
		return false, fmt.Errorf("invalid commit id %q", sha)
	}
	result, err := c.runSpec(commandSpec{binary: "git", cwd: cwd, ctx: ctx, args: []string{"cat-file", "-e", sha + "^{commit}"}})
	if err != nil {
		return false, err
	}
	switch result.exitCode {
	case 0:
		return true, nil
	case 1, 128:
		return false, nil
	}
	return false, commandFailure("git cat-file", result)
}

// IsAncestor reports whether ancestor is ancestor-or-equal of descendant.
func (c *Core) IsAncestor(ctx context.Context, cwd, ancestor, descendant string) (bool, error) {
	if !validTransferOID(ancestor) || !validTransferOID(descendant) {
		return false, errors.New("invalid commit id")
	}
	result, err := c.runSpec(commandSpec{binary: "git", cwd: cwd, ctx: ctx, args: []string{"merge-base", "--is-ancestor", ancestor, descendant}})
	if err != nil {
		return false, err
	}
	switch result.exitCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, commandFailure("git merge-base", result)
}

// TransferHaves lists commits this repository holds that a sender may treat
// as already present: the local branch tips and HEAD, newest first, at most
// maxTransferHaveCommits. A pack built against them omits what they reach.
func (c *Core) TransferHaves(ctx context.Context, cwd string) ([]string, error) {
	stdout, _, err := c.executeSpec(commandSpec{binary: "git", cwd: cwd, ctx: ctx, args: []string{
		"for-each-ref", "--sort=-committerdate", "--format=%(objectname)",
		"--count=" + fmt.Sprint(maxTransferHaveCommits-1), "refs/heads/",
	}})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var haves []string
	add := func(oid string) {
		oid = strings.TrimSpace(oid)
		if validTransferOID(oid) && !seen[oid] && len(haves) < maxTransferHaveCommits {
			seen[oid] = true
			haves = append(haves, oid)
		}
	}
	if head, err := c.HeadSHA(cwd); err == nil {
		add(head)
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		add(line)
	}
	return haves, nil
}

// PinHandoffCommit records sha under the handoff's own ref so it stays
// reachable. name is the dispatch identity.
func (c *Core) PinHandoffCommit(ctx context.Context, cwd, name, sha string) error {
	if !handoffRefName.MatchString(name) || !validTransferOID(sha) {
		return errors.New("invalid handoff ref")
	}
	_, _, err := c.executeInert(ctx, cwd, "update-ref", workflowHandoffRefPrefix+name, sha)
	return err
}

// UnpinHandoffCommit removes a handoff ref once its commit is adopted.
func (c *Core) UnpinHandoffCommit(ctx context.Context, cwd, name string) error {
	if !handoffRefName.MatchString(name) {
		return errors.New("invalid handoff ref")
	}
	_, _, err := c.executeInert(ctx, cwd, "update-ref", "-d", workflowHandoffRefPrefix+name)
	return err
}

// HandoffRef is the ref name PinHandoffCommit writes for name.
func HandoffRef(name string) string { return workflowHandoffRefPrefix + name }

// FastForwardHandoff moves the run branch checked out in the worktree at
// worktree, a registered worktree of projectPath, from expected to target.
// It refuses, leaving everything as it was, unless git still lists that
// worktree with branch checked out, the worktree is clean, its HEAD is
// exactly expected, and target descends from expected. The branch moves by a
// compare-and-set on its ref, so a worktree switched to another branch
// meanwhile never moves that branch; the files follow only while the
// worktree still has the run branch checked out. Hooks do not run: this
// adopts work another computer already did.
func (c *Core) FastForwardHandoff(ctx context.Context, projectPath, worktree, branch, expected, target string) error {
	if !validTransferOID(expected) || !validTransferOID(target) {
		return errors.New("invalid commit id")
	}
	if err := validateBranchName(branch); err != nil {
		return err
	}
	if err := c.handoffOnBranch(ctx, projectPath, worktree, branch); err != nil {
		return err
	}
	head, err := c.HeadSHA(worktree)
	if err != nil {
		return fmt.Errorf("read workspace HEAD: %w", err)
	}
	if head == target {
		// Adopted already, by an earlier settlement a restart interrupted:
		// done only when the files are the target's too.
		if changes, err := c.CountWorkingTreeChangesInert(ctx, worktree); err != nil {
			return fmt.Errorf("read workspace changes: %w", err)
		} else if changes > 0 {
			return fmt.Errorf("%w: HEAD is at %s, but the worktree has %d changes from it", ErrHandoffMoved, target, changes)
		}
		return nil
	}
	if head != expected {
		return fmt.Errorf("%w: HEAD is %s, the work started at %s", ErrHandoffMoved, head, expected)
	}
	changes, err := c.CountWorkingTreeChangesInert(ctx, worktree)
	if err != nil {
		return fmt.Errorf("read workspace changes: %w", err)
	}
	if changes > 0 {
		return fmt.Errorf("%w: %d uncommitted changes", ErrHandoffMoved, changes)
	}
	descends, err := c.IsAncestor(ctx, worktree, expected, target)
	if err != nil {
		return err
	}
	if !descends {
		return ErrHandoffNotDescendant
	}
	ref := "refs/heads/" + branch
	if _, _, err := c.executeInert(ctx, projectPath, "update-ref", "-m", "agent-overflow: adopt workflow output", ref, target, expected); err != nil {
		return fmt.Errorf("%w: branch %s is no longer at %s: %v", ErrHandoffMoved, branch, expected, err)
	}
	// The ref moved; the files follow only on a worktree that still has it,
	// and the ref goes back when they cannot.
	if err := c.handoffOnBranch(ctx, projectPath, worktree, branch); err != nil {
		return errors.Join(err, c.undoHandoffRef(ctx, projectPath, ref, expected, target))
	}
	if _, _, err := c.executeInert(ctx, worktree, "read-tree", "-m", "-u", expected, target); err != nil {
		return errors.Join(fmt.Errorf("update the files to %s: %w", target, err), c.undoHandoffRef(ctx, projectPath, ref, expected, target))
	}
	return nil
}

// handoffUndoWait bounds the rollback of an adoption that could not finish.
const handoffUndoWait = 10 * time.Second

// undoHandoffRef moves ref back from target to expected. It runs even when
// ctx has ended, the likeliest reason the adoption failed, under its own
// short bound.
func (c *Core) undoHandoffRef(ctx context.Context, projectPath, ref, expected, target string) error {
	undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handoffUndoWait)
	defer cancel()
	if _, _, err := c.executeInert(undoCtx, projectPath, "update-ref", "-m", "agent-overflow: undo workflow output adoption", ref, expected, target); err != nil {
		return fmt.Errorf("move %s back to %s: %w", ref, expected, err)
	}
	return nil
}

// handoffOnBranch checks that git lists worktree as a worktree of projectPath
// with branch checked out.
func (c *Core) handoffOnBranch(ctx context.Context, projectPath, worktree, branch string) error {
	entries, err := c.listWorktreeEntriesContext(ctx, projectPath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if SameFilesystemPath(entry.Path, worktree) {
			if entry.Branch != branch {
				return fmt.Errorf("%w: the worktree has %q checked out, not the run branch %q", ErrHandoffMoved, entry.Branch, branch)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: %s is no longer a worktree of %s", ErrHandoffMoved, worktree, projectPath)
}
