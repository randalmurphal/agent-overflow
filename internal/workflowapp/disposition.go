package workflowapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
)

type dispositionAction string

const (
	dispositionMerge   dispositionAction = "merged"
	dispositionPR      dispositionAction = "pr"
	dispositionDiscard dispositionAction = "discarded"

	dispositionManual    = "manual"
	dispositionAutoPR    = "auto-pr"
	dispositionAutoMerge = "auto-merge"
)

// The disposition entry points take the context of their owner: the
// caller's for a person's action, the service's lifetime for AutoDispose.
// Its values reach the forge calls a PR disposition makes; its cancellation
// stops nothing once the branch is pushed.

func (s *Service) MergeItem(ctx context.Context, itemID string) (DispositionReceipt, error) {
	return s.runDisposition(ctx, itemID, dispositionMerge, dispositionManual)
}

func (s *Service) CreateItemPR(ctx context.Context, itemID string) (DispositionReceipt, error) {
	return s.runDisposition(ctx, itemID, dispositionPR, dispositionManual)
}

func (s *Service) DiscardItem(ctx context.Context, itemID string) (DispositionReceipt, error) {
	return s.runDisposition(ctx, itemID, dispositionDiscard, dispositionManual)
}

func (s *Service) runDisposition(ctx context.Context, itemID string, action dispositionAction, policy string) (DispositionReceipt, error) {
	s.dispositionMu.Lock()
	defer s.dispositionMu.Unlock()

	database, err := s.store()
	if err != nil {
		return DispositionReceipt{}, err
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return DispositionReceipt{}, fmt.Errorf("workflow disposition: item id is required")
	}
	item, err := database.GetWorkItem(itemID)
	if err != nil {
		return DispositionReceipt{}, err
	}
	if err := validateDispositionState(item, action); err != nil {
		return DispositionReceipt{}, err
	}
	if len(item.Disposition) > 0 {
		if policy != dispositionManual {
			var receipt DispositionReceipt
			if err := json.Unmarshal(item.Disposition, &receipt); err != nil {
				return DispositionReceipt{}, fmt.Errorf("workflow disposition %s decode existing receipt: %w", itemID, err)
			}
			return receipt, nil
		}
		return DispositionReceipt{}, fmt.Errorf("workflow disposition %s: item already has a receipt", itemID)
	}

	receipt, dispositionErr := s.applyDisposition(ctx, item, action, policy)
	if dispositionErr != nil && receipt.Action == "" && item.State == string(engine.StateDone) {
		var parkErr error
		if s.deps.ParkDisposition == nil {
			parkErr = errors.New("workflow disposition engine unavailable")
		} else {
			parkErr = s.deps.ParkDisposition(item.ID)
		}
		return DispositionReceipt{}, errors.Join(dispositionErr, parkErr)
	}
	if dispositionErr == nil && receipt.Action != "" && item.State == string(engine.StateNeedsHuman) && item.Reason == string(engine.ReasonDisposition) {
		var resolveErr error
		if s.deps.ResolveDisposition == nil {
			resolveErr = errors.New("workflow disposition engine unavailable")
		} else {
			resolveErr = s.deps.ResolveDisposition(item.ID)
		}
		dispositionErr = errors.Join(dispositionErr, resolveErr)
	}
	return receipt, dispositionErr
}

func validateDispositionState(item store.WorkItem, action dispositionAction) error {
	if item.ParentItemID != "" {
		return fmt.Errorf(
			"workflow disposition %s: this run was called by %s; dispose the run that called it",
			item.ID, item.ParentItemID,
		)
	}
	state := engine.State(item.State)
	switch action {
	case dispositionMerge, dispositionPR:
		parkedDisposition := state == engine.StateNeedsHuman && item.Reason == string(engine.ReasonDisposition)
		if state != engine.StateDone && !parkedDisposition {
			return fmt.Errorf("workflow disposition %s: %s requires item state done or needs-human(disposition), got %s(%s)", item.ID, action, state, item.Reason)
		}
	case dispositionDiscard:
		if state != engine.StateDone && state != engine.StateFailed && state != engine.StateCancelled && state != engine.StateNeedsHuman {
			return fmt.Errorf("workflow disposition %s: discard is invalid from state %s", item.ID, state)
		}
	default:
		return fmt.Errorf("workflow disposition %s: unknown action %q", item.ID, action)
	}
	return nil
}

func (s *Service) applyDisposition(ctx context.Context, item store.WorkItem, action dispositionAction, policy string) (DispositionReceipt, error) {
	receipt := DispositionReceipt{Action: string(action), Policy: policy, At: s.deps.Now().UnixMilli()}
	cleanupAuto := false
	var project store.Project
	if action == dispositionDiscard {
		discarded, err := s.discardTree(item)
		if err != nil {
			return DispositionReceipt{}, err
		}
		receipt.Discarded = &discarded
	} else {
		var err error
		project, err = s.validateDispositionWorktree(item)
		if err != nil {
			return DispositionReceipt{}, err
		}
		cleanupAuto, err = cleanupAutoFor(item)
		if err != nil {
			return DispositionReceipt{}, err
		}
		if err := s.landDisposition(ctx, &receipt, item, project, action); err != nil {
			return DispositionReceipt{}, err
		}
	}

	if err := s.persistReceipt(item.ID, receipt); err != nil {
		return receipt, err
	}
	if cleanupAuto {
		s.cleanupAfterLanding(&receipt, item, project)
	}
	s.emitDispositionState(item.ID)
	return receipt, nil
}

// cleanupAfterLanding is `cleanup: auto`: the landed run's tree gives up its
// checkouts. The landing stands whatever happens here, so a checkout left on
// disk marks the receipt and is reported instead of failing the disposition.
// The receipt records how many checkouts went; a failure to save that record
// is reported too, since the stored receipt then says less than the answer.
func (s *Service) cleanupAfterLanding(receipt *DispositionReceipt, item store.WorkItem, project store.Project) {
	members, err := s.RunTree(item.ID)
	var result CleanupResult
	if err == nil {
		result, err = s.cleanupTreeLocked(project, members)
	}
	for _, kept := range result.Retained {
		err = errors.Join(err, fmt.Errorf("kept %s: %s", kept.Path, kept.Reason))
	}
	receipt.WorktreesRemoved = len(result.Removed)
	receipt.CleanupFailed = err != nil
	if !receipt.CleanupFailed && receipt.WorktreesRemoved == 0 {
		return
	}
	report := "workflow disposition landed but automatic worktree cleanup failed"
	if persistErr := s.persistReceipt(item.ID, *receipt); persistErr != nil {
		err = errors.Join(err, fmt.Errorf("persist cleanup receipt: %w", persistErr))
		if !receipt.CleanupFailed {
			report = "workflow disposition landed and its worktrees were removed, but the run's receipt could not record the cleanup"
		}
	}
	if err == nil {
		return
	}
	s.deps.Logf("workflow disposition %s landed; automatic cleanup: %v", item.ID, err)
	if s.deps.EmitError != nil {
		s.deps.EmitError(engine.ErrorEvent{ItemID: item.ID, Error: report})
	}
}

func (s *Service) emitDispositionState(itemID string) {
	if s.deps.EmitState == nil {
		return
	}
	database, err := s.store()
	if err != nil {
		s.deps.Logf("workflow disposition %s: reload before state emit: %v", itemID, err)
		return
	}
	current, err := database.GetWorkItem(itemID)
	if err != nil {
		s.deps.Logf("workflow disposition %s: reload before state emit: %v", itemID, err)
		return
	}
	s.deps.EmitState(engine.StateEvent{
		ItemID: current.ID, ProjectID: current.ProjectID,
		From: engine.State(current.State), To: engine.State(current.State), Reason: engine.Reason(current.Reason),
	})
}

func (s *Service) landDisposition(ctx context.Context, receipt *DispositionReceipt, item store.WorkItem, project store.Project, action dispositionAction) error {
	base, err := s.dispositionBase(item)
	if err != nil {
		return err
	}
	receipt.Base = base
	client, err := s.git()
	if err != nil {
		return err
	}
	switch action {
	case dispositionMerge:
		merged, err := client.MergeBranch(project.Path, base, item.Branch)
		if err != nil {
			return fmt.Errorf("workflow disposition %s refused: %w", item.ID, err)
		}
		receipt.Mode, receipt.SHA = merged.Mode, merged.SHA
		return nil
	case dispositionPR:
		sha, err := client.HeadSHA(item.WorktreePath)
		if err != nil {
			return fmt.Errorf("workflow disposition %s read PR head: %w", item.ID, err)
		}
		if err := client.PushUnattended(item.WorktreePath); err != nil {
			return fmt.Errorf("workflow disposition %s push: %w", item.ID, err)
		}
		// The push is the first remote effect: from here the PR is opened
		// and recorded whether or not the caller still waits.
		ctx = context.WithoutCancel(ctx)
		prRef, err := client.CreatePR(
			ctx, item.WorktreePath, item.Goal,
			fmt.Sprintf("Created from Agent Overflow workflow %s.", item.WorkflowID), base, false,
		)
		if err != nil {
			// An earlier attempt can have opened the PR and stopped before
			// its receipt was written. That PR is the branch's one open PR
			// into this base; a PR into any other base is not this landing.
			existing, lookupErr := client.ListOpenPRs(ctx, item.WorktreePath, item.Branch)
			var intended []gitops.GitPR
			for _, pr := range existing {
				if pr.BaseBranch == base {
					intended = append(intended, pr)
				}
			}
			if lookupErr != nil || len(intended) != 1 {
				return errors.Join(fmt.Errorf("workflow disposition %s create PR: %w", item.ID, err), lookupErr)
			}
			prRef = intended[0].URL
		}
		receipt.PRRef, receipt.SHA = prRef, sha
		return nil
	case dispositionDiscard:
		fallthrough
	default:
		return fmt.Errorf("workflow disposition %s: %q does not land a branch", item.ID, action)
	}
}

func (s *Service) dispositionBase(item store.WorkItem) (string, error) {
	if s.deps.ProjectProfile == nil {
		return "", errors.New("workflow disposition: project profile unavailable")
	}
	projectProfile, err := s.deps.ProjectProfile(item.ProjectID)
	if err != nil {
		return "", err
	}
	base := strings.TrimSpace(projectProfile.BaseBranch)
	if base == "" {
		base = strings.TrimSpace(item.BaseBranch)
	}
	if base == "" {
		return "", fmt.Errorf("workflow disposition %s: base branch is unavailable", item.ID)
	}
	return base, nil
}

func (s *Service) validateDispositionWorktree(item store.WorkItem) (store.Project, error) {
	database, err := s.store()
	if err != nil {
		return store.Project{}, err
	}
	project, err := database.GetProject(item.ProjectID)
	if err != nil {
		return store.Project{}, err
	}
	if strings.TrimSpace(item.WorktreePath) == "" || strings.TrimSpace(item.Branch) == "" {
		return store.Project{}, fmt.Errorf("workflow disposition %s: item branch or worktree is missing", item.ID)
	}
	info, err := os.Stat(item.WorktreePath)
	if err != nil {
		return store.Project{}, fmt.Errorf("workflow disposition %s: inspect worktree: %w", item.ID, err)
	}
	if !info.IsDir() {
		return store.Project{}, fmt.Errorf("workflow disposition %s: worktree is not a directory", item.ID)
	}
	client, err := s.git()
	if err != nil {
		return store.Project{}, err
	}
	worktrees, err := client.ListWorktrees(project.Path)
	if err != nil {
		return store.Project{}, err
	}
	found := false
	for _, worktree := range worktrees {
		if gitops.SameFilesystemPath(worktree.Path, item.WorktreePath) && worktree.Branch == item.Branch {
			found = true
			break
		}
	}
	if !found {
		return store.Project{}, fmt.Errorf("workflow disposition %s: worktree is not registered on branch %q", item.ID, item.Branch)
	}
	changes, err := client.CountWorkingTreeChanges(item.WorktreePath)
	if err != nil {
		return store.Project{}, fmt.Errorf("workflow disposition %s: inspect item worktree: %w", item.ID, err)
	}
	if changes > 0 {
		return store.Project{}, fmt.Errorf("workflow disposition %s: item worktree is dirty (%d changed files)", item.ID, changes)
	}
	return project, nil
}

func cleanupAutoFor(item store.WorkItem) (bool, error) {
	if len(item.Snapshot) == 0 || item.WorktreePath == "" {
		return false, nil
	}
	var snapshot engine.Snapshot
	if err := json.Unmarshal(item.Snapshot, &snapshot); err != nil {
		return false, fmt.Errorf("workflow disposition %s: decode cleanup policy: %w", item.ID, err)
	}
	return snapshot.Workflow.Cleanup == def.CleanupAuto, nil
}

// AutoDispose applies the live profile's automatic disposition, or does
// nothing when the item is ineligible or the profile is manual.
func (s *Service) AutoDispose(itemID string) error {
	database, err := s.store()
	if err != nil {
		return err
	}
	item, err := database.GetWorkItem(itemID)
	if err != nil {
		if s.deps.ParkDisposition != nil {
			err = errors.Join(err, s.deps.ParkDisposition(itemID))
		}
		return fmt.Errorf("load item: %w", err)
	}
	if item.State != string(engine.StateDone) || item.WorktreePath == "" || len(item.Disposition) > 0 || item.ParentItemID != "" {
		return nil
	}
	if s.deps.ProjectProfile == nil {
		return errors.New("load live workflow profile: project profile unavailable")
	}
	projectProfile, err := s.deps.ProjectProfile(item.ProjectID)
	if err != nil {
		failure := fmt.Errorf("load live workflow profile: %w", err)
		if s.deps.ParkDisposition != nil {
			failure = errors.Join(failure, s.deps.ParkDisposition(item.ID))
		}
		return failure
	}
	var action dispositionAction
	switch projectProfile.Disposition {
	case dispositionManual, "":
		return nil
	case dispositionAutoPR:
		action = dispositionPR
	case dispositionAutoMerge:
		action = dispositionMerge
	default:
		s.deps.Logf("workflow auto-disposition %s: unsupported policy %q", itemID, projectProfile.Disposition)
		return nil
	}
	_, err = s.runDisposition(s.deps.Context(), itemID, action, projectProfile.Disposition)
	return err
}
