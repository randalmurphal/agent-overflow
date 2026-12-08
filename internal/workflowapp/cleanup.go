package workflowapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/engine"
)

// Cleanup removes the checkouts a resolved run tree still holds and keeps
// every branch, so the work stays reachable. It is what `cleanup: auto` does
// after a landing, and what a person or agent asks for on a run whose
// checkouts outlived it (`cleanup: manual`, a cancelled run, or an automatic
// cleanup that left something behind). Discard is the only path that deletes
// branches (discard_apply.go).
//
// Removal is never forced: a checkout carrying uncommitted or untracked work,
// or one a working thread occupies, is kept and reported. A checkout already
// gone from disk counts as removed, so a retry finishes what an earlier
// attempt left.

// The reasons a non-forced cleanup gives for leaving a checkout on disk, in
// the words the user reads. Workflow cleanup and project deletion report them,
// and project deletion's preview predicts them, so they are written once.
const (
	RetainedNotRegistered  = "git no longer tracks this path as a worktree of the project"
	RetainedRepositoryGone = "the project's repository is no longer on disk, so git cannot remove this checkout"
)

// RetainedWorktree is a checkout cleanup left on disk, and why.
type RetainedWorktree struct {
	Path   string
	Branch string
	Reason string
}

// CleanupResult is what one run-tree cleanup removed and what it kept.
type CleanupResult struct {
	Removed  []string
	Retained []RetainedWorktree
	// FollowUp is what failed after git removed a checkout (moving its
	// threads, closing its terminals). The checkout is gone, so it is in
	// Removed and never in Retained.
	FollowUp error
}

// CheckoutRemover removes one registered checkout without force. An error with
// removed false is a refusal and keeps the checkout; with removed true git
// deleted it and a follow-up (moving its threads, closing its terminals)
// failed after.
type CheckoutRemover func(path string) (removed bool, err error)

// RemoveCheckouts removes every checkout in targets that git registers, never
// forced, and reports the ones still on disk afterwards with why. A target
// with no path (a kept branch) or at the project checkout itself is skipped. A
// target already gone from disk counts as cleared without being named in
// Removed. The error is a registry read failure, before anything was removed.
func (s *Service) RemoveCheckouts(
	projectPath string, targets []WorktreeTarget, label string, remove CheckoutRemover,
) (CleanupResult, error) {
	result := CleanupResult{Removed: make([]string, 0), Retained: make([]RetainedWorktree, 0)}
	checkouts := make([]WorktreeTarget, 0, len(targets))
	for _, target := range targets {
		if strings.TrimSpace(target.Path) != "" && !gitops.SameFilesystemPath(projectPath, target.Path) {
			checkouts = append(checkouts, target)
		}
	}
	if len(checkouts) == 0 {
		return result, nil
	}
	registry, err := s.ReadWorktrees(projectPath, label)
	if err != nil {
		return result, err
	}
	var followUps []error
	for _, target := range checkouts {
		branch, registered := RegisteredWorktreeBranch(registry, target)
		if !registered {
			// git no longer knows this path, or there is no repository left to
			// ask. A directory still there is reported, so nobody is told a
			// cleanup happened that did not.
			if !WorktreeDirectoryPresent(target.Path) {
				continue
			}
			reason := RetainedNotRegistered
			if !registry.Present {
				reason = RetainedRepositoryGone
			}
			result.Retained = append(result.Retained, RetainedWorktree{Path: target.Path, Branch: branch, Reason: reason})
			continue
		}
		removed, err := remove(target.Path)
		if err != nil && !removed {
			result.Retained = append(result.Retained, RetainedWorktree{
				Path: target.Path, Branch: branch, Reason: s.explainRetained(target.Path, err),
			})
			continue
		}
		result.Removed = append(result.Removed, target.Path)
		if err != nil {
			followUps = append(followUps, fmt.Errorf("removed %s: %w", target.Path, err))
		}
	}
	result.FollowUp = errors.Join(followUps...)
	return result, nil
}

// CleanupItem removes the checkouts of a resolved root run's tree. A run is
// resolved when it was cancelled or carries a disposition receipt; any other
// terminal run still needs its checkout for the merge, PR or rerun that
// resolves it. When the run has a receipt, its cleanupFailed flag is rewritten
// to say whether anything is still on disk.
func (s *Service) CleanupItem(itemID string) (CleanupResult, error) {
	s.dispositionMu.Lock()
	defer s.dispositionMu.Unlock()

	database, err := s.store()
	if err != nil {
		return CleanupResult{}, err
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return CleanupResult{}, errors.New("workflow cleanup: item id is required")
	}
	item, err := database.GetWorkItem(itemID)
	if err != nil {
		return CleanupResult{}, err
	}
	if err := validateCleanupState(item); err != nil {
		return CleanupResult{}, err
	}
	members, err := s.RunTree(item.ID)
	if err != nil {
		return CleanupResult{}, err
	}
	for _, member := range members {
		if discardStops(member) {
			return CleanupResult{}, fmt.Errorf(
				"workflow cleanup %s: run %s is still %s; cancel it before cleaning up the tree",
				item.ID, member.ID, member.State)
		}
	}
	project, err := database.GetProject(item.ProjectID)
	if err != nil {
		return CleanupResult{}, err
	}
	result, cleanupErr := s.cleanupTreeLocked(project, members)
	// A follow-up failure leaves nothing on disk, so it does not mark the
	// receipt; it still reaches the caller.
	failed := cleanupErr != nil || len(result.Retained) > 0
	cleanupErr = errors.Join(cleanupErr, result.FollowUp)
	if len(item.Disposition) > 0 {
		var receipt DispositionReceipt
		if err := json.Unmarshal(item.Disposition, &receipt); err != nil {
			return result, errors.Join(cleanupErr, fmt.Errorf("workflow cleanup %s: decode receipt: %w", item.ID, err))
		}
		if receipt.CleanupFailed != failed {
			receipt.CleanupFailed = failed
			if err := s.persistReceipt(item.ID, receipt); err != nil {
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
	}
	s.emitDispositionState(item.ID)
	return result, cleanupErr
}

func validateCleanupState(item store.WorkItem) error {
	if item.ParentItemID != "" {
		return fmt.Errorf(
			"workflow cleanup %s: this run was called by %s; clean up the run that called it",
			item.ID, item.ParentItemID)
	}
	state := engine.State(item.State)
	switch state {
	case engine.StateCancelled:
		return nil
	case engine.StateDone, engine.StateFailed:
		if len(item.Disposition) > 0 {
			return nil
		}
		if state == engine.StateDone {
			return fmt.Errorf(
				"workflow cleanup %s: the run is done but not disposed; merge it, create a PR or discard it first",
				item.ID)
		}
		return fmt.Errorf(
			"workflow cleanup %s: the failed run still needs its worktree to rerun; rerun or discard it first",
			item.ID)
	case engine.StateNeedsHuman, engine.StateRunning:
	}
	return fmt.Errorf(
		"workflow cleanup %s: the run is %s; only a cancelled or disposed run can be cleaned up",
		item.ID, describeState(item))
}

func describeState(item store.WorkItem) string {
	if item.Reason == "" {
		return item.State
	}
	return item.State + "(" + item.Reason + ")"
}

// cleanupTreeLocked removes every checkout the tree's members and units hold,
// and clears the stored path of each one that is gone from disk afterwards.
// Branches are kept, so each member's branch and base stay on its record.
// The caller holds dispositionMu.
func (s *Service) cleanupTreeLocked(project store.Project, members []store.WorkItem) (CleanupResult, error) {
	targets, err := s.treeWorktrees(members, "", project.Path)
	if err != nil {
		return CleanupResult{Removed: make([]string, 0), Retained: make([]RetainedWorktree, 0)}, err
	}
	result, err := s.RemoveCheckouts(project.Path, targets, "workflow cleanup", func(path string) (bool, error) {
		if s.deps.RemoveWorktreeKeepingBranch == nil {
			return false, errors.New("workflow cleanup: worktree remover unavailable")
		}
		return s.deps.RemoveWorktreeKeepingBranch(project.ID, project.Path, path)
	})
	if err != nil {
		return result, err
	}
	// Every checkout target not retained is gone from disk now: removed here,
	// or already gone before.
	kept := make(map[string]bool, len(result.Retained))
	for _, retained := range result.Retained {
		kept[gitops.CanonicalPath(retained.Path)] = true
	}
	cleared := make(map[string]bool, len(targets))
	for _, target := range targets {
		if strings.TrimSpace(target.Path) == "" {
			continue
		}
		if key := gitops.CanonicalPath(target.Path); !kept[key] {
			cleared[key] = true
		}
	}
	return result, s.clearRemovedWorkspaces(members, cleared)
}

// explainRetained says why a checkout survived its removal: its uncommitted
// work when it has any, otherwise the remover's own words.
func (s *Service) explainRetained(path string, removeErr error) string {
	if client, err := s.git(); err == nil {
		if changes, err := client.CountWorkingTreeChanges(path); err == nil && changes > 0 {
			return gitops.RetainedDirtyReason(changes)
		}
	}
	return removeErr.Error()
}

// clearRemovedWorkspaces clears the stored path of every member and unit whose
// checkout is in cleared, keeping its branch. Paths shared by several members
// clear on each of them.
func (s *Service) clearRemovedWorkspaces(members []store.WorkItem, cleared map[string]bool) error {
	database, err := s.store()
	if err != nil {
		return err
	}
	gone := func(path string) bool {
		return strings.TrimSpace(path) != "" && cleared[gitops.CanonicalPath(path)]
	}
	var errs []error
	for _, member := range members {
		if gone(member.WorktreePath) {
			if err := database.UpdateWorkItemWorkspace(member.ID, "", member.Branch, member.BaseBranch); err != nil {
				errs = append(errs, fmt.Errorf("clear run %s worktree path: %w", member.ID, err))
			}
		}
		units, err := database.ListWorkItemUnits(member.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("list fan-out units of %s: %w", member.ID, err))
			continue
		}
		for _, unit := range units {
			if !gone(unit.WorktreePath) {
				continue
			}
			if err := database.AttachWorkItemUnitWorkspace(
				unit.ItemID, unit.PhaseID, unit.Attempt, unit.UnitID, unit.Branch, "",
			); err != nil {
				errs = append(errs, fmt.Errorf("clear unit %q worktree path: %w", unit.UnitID, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Service) persistReceipt(itemID string, receipt DispositionReceipt) error {
	database, err := s.store()
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("workflow disposition %s encode receipt: %w", itemID, err)
	}
	return database.UpdateWorkItemDisposition(itemID, encoded)
}
