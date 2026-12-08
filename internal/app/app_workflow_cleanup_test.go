package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflowtools"
)

// A run disposed under `cleanup: manual` keeps its worktree until someone asks
// for it to go. The cleanup keeps a checkout with uncommitted work and marks
// the receipt; the retry after that work is dealt with removes it, keeps the
// branch, and clears the mark.
func TestWorkflowCleanupItemFinishesAManualCleanupOnRetry(t *testing.T) {
	t.Parallel()
	app, bus := setupE2EApp(t)
	app.setTestEmitHook(bus.emit)
	repo := initMainGitRepo(t)
	projectRow := testutil.EnsureProject(t, app.store, repo)
	item := createDoneWorkflowWorktree(t, app, projectRow, "manual-cleanup")
	if _, err := app.WorkflowCleanupItem(t.Context(), item.ID); err == nil {
		t.Fatal("cleanup removed the checkout of a run that is not disposed yet")
	}
	if _, err := app.WorkflowMergeItem(t.Context(), item.ID); err != nil {
		t.Fatal(err)
	}
	if detail, err := app.WorkflowGetItem(item.ID); err != nil || !detail.TreeCheckout {
		t.Fatalf("disposed detail treeCheckout = %v, %v; want true", detail.TreeCheckout, err)
	}
	writeDispositionFile(t, item.WorktreePath, "notes.txt", "not committed\n")

	kept, err := app.WorkflowCleanupItem(t.Context(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept.Removed) != 0 || len(kept.Retained) != 1 || kept.Retained[0].Path != item.WorktreePath ||
		kept.Retained[0].Branch != item.Branch || kept.Retained[0].Reason != gitops.RetainedDirtyReason(1) {
		t.Fatalf("first cleanup = %+v", kept)
	}
	if receipt := storedWorkflowReceipt(t, app, item.ID); !receipt.CleanupFailed {
		t.Fatalf("receipt = %+v, want it marked", receipt)
	}

	if err := os.Remove(filepath.Join(item.WorktreePath, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	before := len(bus.allEvents())
	removed, err := app.WorkflowCleanupItem(t.Context(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed.Removed, []string{item.WorktreePath}) || len(removed.Retained) != 0 {
		t.Fatalf("retry = %+v", removed)
	}
	if receipt := storedWorkflowReceipt(t, app, item.ID); receipt.CleanupFailed || receipt.Action != "merged" {
		t.Fatalf("retry receipt = %+v, want the mark cleared", receipt)
	}
	stored, err := app.store.GetWorkItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.WorktreePath != "" || stored.Branch != item.Branch || stored.BaseBranch != item.BaseBranch {
		t.Fatalf("workspace = %q %q %q", stored.WorktreePath, stored.Branch, stored.BaseBranch)
	}
	if _, err := os.Stat(item.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("worktree stat = %v, want not-exist", err)
	}
	if detail, err := app.WorkflowGetItem(item.ID); err != nil || detail.TreeCheckout {
		t.Fatalf("cleaned detail treeCheckout = %v, %v; want false", detail.TreeCheckout, err)
	}
	if err := testutil.RunGitAllowError(repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+item.Branch); err != nil {
		t.Fatalf("branch %s was deleted: %v", item.Branch, err)
	}
	refreshed := false
	for _, event := range bus.allEvents()[before:] {
		if state, ok := event.Data.(engine.StateEvent); ok && event.Name == "workflow:item-state" && state.ItemID == item.ID {
			refreshed = true
		}
	}
	if !refreshed {
		t.Fatal("cleanup did not emit an item-state refresh")
	}
}

// run_control cleanup reaches the same cleanup. It removes files, so a
// read-only phase is refused it even with start-run; a phase that may write
// cleans only the runs it started, and an interactive session any run of its
// project.
func TestWorkflowRunControlCleanupHonorsTheCallersReach(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := initMainGitRepo(t)
	projectRow := testutil.EnsureProject(t, app.store, repo)
	own := createCancelledWorkflowWorktree(t, app, projectRow, "own", "caller-item/orchestrate/1")
	foreign := createCancelledWorkflowWorktree(t, app, projectRow, "foreign", "")

	phaseCtx := transport.WithCallerScope(context.Background(), transport.CallerScope{
		Kind: transport.ScopeKindPhase, ThreadID: "phase-thread", ProjectID: projectRow.ID,
		ItemID: "caller-item", PhaseID: "orchestrate", Grants: []string{string(def.GrantStartRun)},
	})
	cleanup := func(ctx context.Context, caller workflowtools.Caller, runID string) (any, error) {
		return app.workflowToolsServer().Call(ctx, caller, "run_control",
			json.RawMessage(`{"run_id":"`+runID+`","action":"cleanup"}`))
	}
	readOnly := workflowtools.Caller{ThreadID: "phase-thread", Phase: true, ReadOnly: true, Grants: []string{string(def.GrantStartRun)}}
	if _, err := cleanup(phaseCtx, readOnly, own.ID); err == nil {
		t.Fatal("a read-only phase cleaned up a run")
	} else if code, _, _ := errorsx.PublicDetails(err); code != workflowtools.CodeReadOnly {
		t.Fatalf("read-only refusal code = %q (%v)", code, err)
	}
	writer := workflowtools.Caller{ThreadID: "phase-thread", Phase: true, Grants: []string{string(def.GrantStartRun)}}
	if _, err := cleanup(phaseCtx, writer, foreign.ID); err == nil {
		t.Fatal("a phase cleaned up a run it did not start")
	}
	for _, item := range []store.WorkItem{own, foreign} {
		if _, err := os.Stat(item.WorktreePath); err != nil {
			t.Fatalf("a refused cleanup touched %s: %v", item.WorktreePath, err)
		}
	}

	result, err := cleanup(phaseCtx, writer, own.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cleaned := result.(workflowtools.CleanedUp); !slices.Equal(cleaned.Removed, []string{own.WorktreePath}) {
		t.Fatalf("phase cleanup = %+v", cleaned)
	}
	interactiveCtx := transport.WithCallerScope(context.Background(), transport.CallerScope{
		Kind: transport.ScopeKindInteractive, ThreadID: "thread-1", ProjectID: projectRow.ID,
	})
	result, err = cleanup(interactiveCtx, workflowtools.Caller{ThreadID: "thread-1"}, foreign.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cleaned := result.(workflowtools.CleanedUp); !slices.Equal(cleaned.Removed, []string{foreign.WorktreePath}) {
		t.Fatalf("interactive cleanup = %+v", cleaned)
	}
}

func createCancelledWorkflowWorktree(t *testing.T, app *App, projectRow store.Project, itemID, sourceRef string) store.WorkItem {
	t.Helper()
	worktreePath := filepath.Join(t.TempDir(), itemID)
	branch := "workflow-" + itemID
	if err := app.gitCore().CreateWorktreeFromBranch(projectRow.Path, worktreePath, "main", branch); err != nil {
		t.Fatal(err)
	}
	item := store.WorkItem{
		ID: itemID, ProjectID: projectRow.ID, Goal: "stop " + itemID,
		WorkflowID: "wf", WorkflowScope: "shared", State: string(engine.StateCancelled),
		WorktreePath: worktreePath, Branch: branch, BaseBranch: "main",
		Source: "manual", CreatedAt: 1, StartedAt: 2, EndedAt: 3,
	}
	if sourceRef != "" {
		item.Source, item.SourceRef = "agent", sourceRef
	}
	if err := app.store.CreateWorkItem(item); err != nil {
		t.Fatal(err)
	}
	return item
}

func storedWorkflowReceipt(t *testing.T, app *App, itemID string) WorkflowDispositionReceipt {
	t.Helper()
	stored, err := app.store.GetWorkItem(itemID)
	if err != nil {
		t.Fatal(err)
	}
	var receipt WorkflowDispositionReceipt
	if err := json.Unmarshal(stored.Disposition, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

// Cleanup removes files, so it starts nothing once shutdown has begun.
func TestWorkflowCleanupItemRefusesDuringShutdown(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := initMainGitRepo(t)
	projectRow := testutil.EnsureProject(t, app.store, repo)
	item := createDoneWorkflowWorktree(t, app, projectRow, "shutdown-cleanup")
	if _, err := app.WorkflowMergeItem(t.Context(), item.ID); err != nil {
		t.Fatal(err)
	}
	app.shuttingDown.Store(true)
	defer app.shuttingDown.Store(false)
	if _, err := app.WorkflowCleanupItem(t.Context(), item.ID); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("cleanup during shutdown = %v, want ErrShuttingDown", err)
	}
	if _, err := os.Stat(item.WorktreePath); err != nil {
		t.Fatalf("worktree stat = %v, want it kept", err)
	}
}

// What removeProjectWorktree returns says whether git deleted the checkout:
// a follow-up failure comes after the deletion, any other error refused it.
func TestWorktreeRemovedReadsTheRemovalOutcome(t *testing.T) {
	t.Parallel()
	followUp := fmt.Errorf("cleanup: %w", &errWorktreeRemovedFollowUp{err: errors.New("close terminals failed")})
	for _, test := range []struct {
		err  error
		want bool
	}{
		{err: nil, want: true},
		{err: followUp, want: true},
		{err: errors.New("worktree has uncommitted changes"), want: false},
	} {
		if got := worktreeRemoved(test.err); got != test.want {
			t.Errorf("worktreeRemoved(%v) = %v, want %v", test.err, got, test.want)
		}
	}
}
