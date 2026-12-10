package workflowapp

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
)

// cleanupFixture is a real repository with real linked worktrees, and a
// Service whose remover is git's own non-forced `worktree remove`, so every
// refusal the tests rely on is git's.
type cleanupFixture struct {
	t       *testing.T
	store   *store.Store
	path    string
	service *Service
	project store.Project
	core    *gitops.Core

	mu       sync.Mutex
	removals []string
	errors   []engine.ErrorEvent
	// followUp is what the remover reports failing after git removed a
	// checkout, as the app's thread and terminal follow-up can.
	followUp error
}

func newCleanupFixture(t *testing.T) *cleanupFixture {
	t.Helper()
	database, path := storetest.CloneFile(t)
	f := &cleanupFixture{
		t: t, store: database, path: path, core: gitops.NewCore(),
		project: testutil.EnsureProject(t, database, testutil.InitGitRepo(t)),
	}
	f.service = New(Deps{
		Store:   database,
		Context: t.Context,
		Git:     func() Git { return f.core },
		ProjectProfile: func(string) (DispositionProfile, error) {
			return DispositionProfile{BaseBranch: "main"}, nil
		},
		ParkDisposition:    func(string) error { return nil },
		ResolveDisposition: func(string) error { return nil },
		RemoveWorktreeKeepingBranch: func(_, projectPath, path string) (bool, error) {
			f.mu.Lock()
			f.removals = append(f.removals, path)
			followUp := f.followUp
			f.mu.Unlock()
			if err := f.core.RemoveWorktree(projectPath, path); err != nil {
				return false, err
			}
			return true, followUp
		},
		EmitError: func(event engine.ErrorEvent) {
			f.mu.Lock()
			f.errors = append(f.errors, event)
			f.mu.Unlock()
		},
		Now: func() time.Time { return time.UnixMilli(10_000) },
	})
	return f
}

// checkout cuts a worktree on its own branch with one commit on it.
func (f *cleanupFixture) checkout(name string) (string, string) {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), name)
	branch := "workflow/" + name
	if err := f.core.CreateWorktreeFromBranch(f.project.Path, path, "main", branch); err != nil {
		f.t.Fatal(err)
	}
	writeCleanupFile(f.t, path, name+".txt", name+"\n")
	testutil.RunGit(f.t, path, "add", ".")
	testutil.RunGit(f.t, path, "commit", "-m", name)
	return path, branch
}

func (f *cleanupFixture) run(item store.WorkItem) store.WorkItem {
	f.t.Helper()
	item.ProjectID = f.project.ID
	item.WorkflowID, item.WorkflowScope, item.Source = "campaign", "shared", "manual"
	item.Goal, item.CreatedAt, item.StartedAt, item.EndedAt = "ship it", 1, 2, 3
	if item.BaseBranch == "" {
		item.BaseBranch = "main"
	}
	if err := f.store.CreateWorkItem(item); err != nil {
		f.t.Fatal(err)
	}
	return item
}

func (f *cleanupFixture) unit(itemID, unitID, path, branch string) {
	f.t.Helper()
	if err := f.store.CreateWorkItemUnits([]store.WorkItemUnit{{
		ItemID: itemID, PhaseID: "fan", Attempt: 1, UnitID: unitID, Kind: "unit",
		Status: store.WorkItemUnitDone, Branch: branch, WorktreePath: path,
	}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *cleanupFixture) get(itemID string) store.WorkItem {
	f.t.Helper()
	item, err := f.store.GetWorkItem(itemID)
	if err != nil {
		f.t.Fatal(err)
	}
	return item
}

func (f *cleanupFixture) unitPath(itemID, unitID string) string {
	f.t.Helper()
	unit, found, err := f.store.GetWorkItemUnit(itemID, "fan", 1, unitID)
	if err != nil || !found {
		f.t.Fatalf("unit %s/%s: found=%v err=%v", itemID, unitID, found, err)
	}
	return unit.WorktreePath
}

func (f *cleanupFixture) receipt(itemID string) DispositionReceipt {
	f.t.Helper()
	var receipt DispositionReceipt
	if err := json.Unmarshal(f.get(itemID).Disposition, &receipt); err != nil {
		f.t.Fatal(err)
	}
	return receipt
}

func (f *cleanupFixture) branchExists(branch string) bool {
	return testutil.RunGitAllowError(f.project.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch) == nil
}

func receiptJSON(t *testing.T, receipt DispositionReceipt) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func writeCleanupFile(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func present(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Only a resolved root whose whole tree is at rest gives up its checkouts:
// an undisposed done run still needs its worktree to merge, an undisposed
// failed run to rerun, and a live member is still working in its own.
func TestCleanupRefusesRunsThatStillNeedTheirCheckouts(t *testing.T) {
	t.Parallel()
	merged := DispositionReceipt{Action: string(dispositionMerge), Policy: dispositionManual, At: 1}
	cases := []struct {
		name   string
		root   store.WorkItem
		child  *store.WorkItem
		target string
		want   string
	}{
		{name: "done without receipt", root: store.WorkItem{State: string(engine.StateDone)}, want: "merge it, create a PR or discard it"},
		{name: "failed without receipt", root: store.WorkItem{State: string(engine.StateFailed)}, want: "rerun or discard it"},
		{name: "parked", root: store.WorkItem{State: string(engine.StateNeedsHuman), Reason: string(engine.ReasonPaused)}, want: "needs-human(paused)"},
		{name: "running", root: store.WorkItem{State: string(engine.StateRunning)}, want: "only a cancelled or disposed run"},
		{
			name:  "running member",
			root:  store.WorkItem{State: string(engine.StateCancelled)},
			child: &store.WorkItem{State: string(engine.StateRunning), CallDepth: 1},
			want:  "is still running",
		},
		{
			name:   "called run",
			root:   store.WorkItem{State: string(engine.StateDone)},
			child:  &store.WorkItem{State: string(engine.StateCancelled), CallDepth: 1},
			target: "child",
			want:   "clean up the run that called it",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newCleanupFixture(t)
			path, branch := f.checkout("root")
			test.root.ID, test.root.WorktreePath, test.root.Branch = "root", path, branch
			if test.name == "running member" {
				test.root.Disposition = receiptJSON(t, merged)
			}
			f.run(test.root)
			if test.child != nil {
				test.child.ID, test.child.ParentItemID, test.child.ParentPhaseID, test.child.ParentAttempt = "child", "root", "call", 1
				f.run(*test.child)
			}
			target := "root"
			if test.target != "" {
				target = test.target
			}
			if _, err := f.service.CleanupItem(target); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("CleanupItem error = %v, want %q", err, test.want)
			}
			if len(f.removals) != 0 || !present(path) || f.get("root").WorktreePath != path {
				t.Fatalf("refusal touched the checkout: removals=%v present=%v", f.removals, present(path))
			}
		})
	}
}

// One cleanup removes every checkout of the tree: the root's, its units',
// and its called runs', a path two members share included. Branches stay, on
// disk and on the records, and a second cleanup has nothing left to do.
func TestCleanupRemovesTheTreeAndKeepsItsBranches(t *testing.T) {
	t.Parallel()
	f := newCleanupFixture(t)
	rootPath, rootBranch := f.checkout("root")
	unitPath, unitBranch := f.checkout("unit")
	childPath, childBranch := f.checkout("child")
	f.run(store.WorkItem{ID: "root", State: string(engine.StateCancelled), WorktreePath: rootPath, Branch: rootBranch})
	f.unit("root", "u1", unitPath, unitBranch)
	f.run(store.WorkItem{ID: "child", ParentItemID: "root", ParentPhaseID: "call", ParentAttempt: 1, CallDepth: 1, State: string(engine.StateCancelled),
		WorktreePath: childPath, Branch: childBranch, BaseBranch: rootBranch})
	// A called run stamped into its caller's checkout shares the path.
	f.run(store.WorkItem{ID: "shared", ParentItemID: "root", ParentPhaseID: "call", ParentAttempt: 1, CallDepth: 1, State: string(engine.StateCancelled),
		WorktreePath: rootPath, Branch: rootBranch, BaseBranch: rootBranch})

	result, err := f.service.CleanupItem("root")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{rootPath, unitPath, childPath}; !slices.Equal(result.Removed, want) || len(result.Retained) != 0 {
		t.Fatalf("result = %+v, want removed %v", result, want)
	}
	for _, path := range []string{rootPath, unitPath, childPath} {
		if present(path) {
			t.Errorf("%s is still on disk", path)
		}
	}
	for id, branch := range map[string]string{"root": rootBranch, "child": childBranch, "shared": rootBranch} {
		if stored := f.get(id); stored.WorktreePath != "" || stored.Branch != branch || stored.BaseBranch == "" {
			t.Errorf("%s workspace = %q %q %q, want path cleared and branch %q kept", id, stored.WorktreePath, stored.Branch, stored.BaseBranch, branch)
		}
	}
	if path := f.unitPath("root", "u1"); path != "" {
		t.Errorf("unit path = %q, want cleared", path)
	}
	for _, branch := range []string{rootBranch, unitBranch, childBranch} {
		if !f.branchExists(branch) {
			t.Errorf("branch %s was deleted", branch)
		}
	}

	again, err := f.service.CleanupItem("root")
	if err != nil || len(again.Removed) != 0 || len(again.Retained) != 0 || len(f.removals) != 3 {
		t.Fatalf("second cleanup = %+v err=%v removals=%v, want nothing to do", again, err, f.removals)
	}
}

// A checkout git refuses (uncommitted work) or no longer tracks while its
// directory remains is kept and named; one already gone from disk counts as
// removed. Every target is attempted, the receipt says whether anything is
// left, and the retry after the person deals with it clears the mark.
func TestCleanupKeepsWhatItCannotRemoveAndRetryClearsTheMark(t *testing.T) {
	t.Parallel()
	f := newCleanupFixture(t)
	rootPath, rootBranch := f.checkout("root")
	cleanPath, cleanBranch := f.checkout("clean")
	gonePath, goneBranch := f.checkout("gone")
	strayPath := filepath.Join(t.TempDir(), "stray")
	if err := os.MkdirAll(strayPath, 0o755); err != nil {
		t.Fatal(err)
	}
	writeCleanupFile(t, rootPath, "notes.txt", "uncommitted\n")
	if err := f.core.RemoveWorktree(f.project.Path, gonePath); err != nil {
		t.Fatal(err)
	}
	f.run(store.WorkItem{
		ID: "root", State: string(engine.StateDone), WorktreePath: rootPath, Branch: rootBranch,
		Disposition: receiptJSON(t, DispositionReceipt{Action: string(dispositionPR), PRRef: "https://example.test/pr/1", Policy: dispositionManual, At: 1, CleanupFailed: true}),
	})
	f.unit("root", "clean", cleanPath, cleanBranch)
	f.unit("root", "gone", gonePath, goneBranch)
	f.unit("root", "stray", strayPath, "workflow/stray")

	result, err := f.service.CleanupItem("root")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Removed, []string{cleanPath}) {
		t.Fatalf("removed = %v, want only the clean unit", result.Removed)
	}
	reasons := map[string]string{}
	for _, kept := range result.Retained {
		reasons[kept.Path] = kept.Reason
	}
	if len(reasons) != 2 || reasons[rootPath] != gitops.RetainedDirtyReason(1) || reasons[strayPath] != RetainedNotRegistered {
		t.Fatalf("retained = %+v", result.Retained)
	}
	if !f.receipt("root").CleanupFailed {
		t.Fatal("receipt does not say the cleanup left checkouts")
	}
	if f.get("root").WorktreePath != rootPath || f.unitPath("root", "stray") != strayPath {
		t.Fatal("a kept checkout lost its stored path")
	}
	if f.unitPath("root", "clean") != "" || f.unitPath("root", "gone") != "" {
		t.Fatal("a checkout no longer on disk kept its stored path")
	}
	if content, err := os.ReadFile(filepath.Join(rootPath, "notes.txt")); err != nil || string(content) != "uncommitted\n" {
		t.Fatalf("uncommitted work = %q, %v", content, err)
	}

	if err := os.Remove(filepath.Join(rootPath, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(strayPath); err != nil {
		t.Fatal(err)
	}
	retry, err := f.service.CleanupItem("root")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(retry.Removed, []string{rootPath}) || len(retry.Retained) != 0 {
		t.Fatalf("retry = %+v", retry)
	}
	if receipt := f.receipt("root"); receipt.CleanupFailed || receipt.PRRef == "" {
		t.Fatalf("retry receipt = %+v, want the mark cleared and the PR kept", receipt)
	}
	if stored := f.get("root"); stored.WorktreePath != "" || stored.Branch != rootBranch {
		t.Fatalf("root workspace = %q %q", stored.WorktreePath, stored.Branch)
	}
}

// `cleanup: auto` runs the same cleanup after a landing: a unit checkout with
// uncommitted work is kept rather than forced away, the receipt is marked and
// the failure is reported, and the landing stands.
func TestAutoCleanupAfterLandingKeepsAnUncommittedUnitCheckout(t *testing.T) {
	t.Parallel()
	f := newCleanupFixture(t)
	rootPath, rootBranch := f.checkout("root")
	unitPath, unitBranch := f.checkout("unit")
	writeCleanupFile(t, unitPath, "draft.txt", "not committed\n")
	snapshot, err := json.Marshal(engine.Snapshot{Workflow: def.Workflow{ID: "campaign", Cleanup: def.CleanupAuto}})
	if err != nil {
		t.Fatal(err)
	}
	f.run(store.WorkItem{ID: "root", State: string(engine.StateDone), WorktreePath: rootPath, Branch: rootBranch, Snapshot: snapshot})
	f.unit("root", "u1", unitPath, unitBranch)

	receipt, err := f.service.MergeItem(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Action != string(dispositionMerge) || !receipt.CleanupFailed || !f.receipt("root").CleanupFailed {
		t.Fatalf("receipt = %+v", receipt)
	}
	if present(rootPath) || f.get("root").WorktreePath != "" || f.get("root").Branch != rootBranch {
		t.Fatal("the landed run's own clean checkout was not removed with its branch kept")
	}
	if content, err := os.ReadFile(filepath.Join(unitPath, "draft.txt")); err != nil || string(content) != "not committed\n" {
		t.Fatalf("the unit's uncommitted work = %q, %v; it must be kept", content, err)
	}
	if f.unitPath("root", "u1") != unitPath {
		t.Fatal("the kept unit checkout lost its stored path")
	}
	if len(f.errors) != 1 || f.errors[0].ItemID != "root" {
		t.Fatalf("errors = %+v, want one report of the failed cleanup", f.errors)
	}
}

// The merge receipt says which checkouts the landing removed: `cleanup: auto`
// counts the run's removed worktree, durably as well as in the answer, and
// `cleanup: manual` keeps the worktree and counts none.
func TestMergeReceiptCountsOnlyTheWorktreesCleanupRemoved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		cleanup def.CleanupPolicy
		removed int
	}{
		{name: "auto", cleanup: def.CleanupAuto, removed: 1},
		{name: "manual", cleanup: def.CleanupManual, removed: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCleanupFixture(t)
			rootPath, rootBranch := f.checkout("root")
			snapshot, err := json.Marshal(engine.Snapshot{Workflow: def.Workflow{ID: "campaign", Cleanup: tc.cleanup}})
			if err != nil {
				t.Fatal(err)
			}
			f.run(store.WorkItem{ID: "root", State: string(engine.StateDone), WorktreePath: rootPath, Branch: rootBranch, Snapshot: snapshot})

			receipt, err := f.service.MergeItem(t.Context(), "root")
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Action != string(dispositionMerge) || receipt.CleanupFailed || receipt.WorktreesRemoved != tc.removed {
				t.Fatalf("receipt = %+v, want %d worktrees removed", receipt, tc.removed)
			}
			if stored := f.receipt("root"); stored.WorktreesRemoved != tc.removed {
				t.Fatalf("stored receipt = %+v, want %d worktrees removed", stored, tc.removed)
			}
			if present(rootPath) != (tc.removed == 0) {
				t.Fatalf("worktree present = %v after %s cleanup", present(rootPath), tc.name)
			}
		})
	}
}

// A cleanup whose receipt cannot be saved still answers what it removed, and
// the failed save is reported, since the stored receipt then says less.
func TestMergeReceiptReportsACleanupItCouldNotRecord(t *testing.T) {
	t.Parallel()
	f := newCleanupFixture(t)
	rootPath, rootBranch := f.checkout("root")
	snapshot, err := json.Marshal(engine.Snapshot{Workflow: def.Workflow{ID: "campaign", Cleanup: def.CleanupAuto}})
	if err != nil {
		t.Fatal(err)
	}
	f.run(store.WorkItem{ID: "root", State: string(engine.StateDone), WorktreePath: rootPath, Branch: rootBranch, Snapshot: snapshot})
	raw, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close raw database: %v", err)
		}
	})
	// The landing's own receipt saves; the one that records the cleanup does not.
	if _, err := raw.Exec(`CREATE TRIGGER refuse_cleanup_receipt BEFORE UPDATE OF disposition ON work_items
		WHEN NEW.disposition LIKE '%worktreesRemoved%' BEGIN SELECT RAISE(ABORT, 'receipt refused'); END`); err != nil {
		t.Fatal(err)
	}

	receipt, err := f.service.MergeItem(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Action != string(dispositionMerge) || receipt.CleanupFailed || receipt.WorktreesRemoved != 1 || present(rootPath) {
		t.Fatalf("receipt = %+v, worktree present = %v; want the removal answered", receipt, present(rootPath))
	}
	if stored := f.receipt("root"); stored.Action != string(dispositionMerge) || stored.WorktreesRemoved != 0 {
		t.Fatalf("stored receipt = %+v, want the landing's receipt without the count", stored)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.errors) != 1 || f.errors[0].ItemID != "root" || !strings.Contains(f.errors[0].Error, "could not record the cleanup") {
		t.Fatalf("errors = %+v, want one report that the cleanup went unrecorded", f.errors)
	}
}

// git removing a checkout whose follow-up then fails (its threads or
// terminals) leaves nothing on disk: the checkout is reported removed, its
// stored path clears, the receipt loses its mark, and the follow-up failure
// still reaches the caller.
func TestCleanupCountsARemovalWhoseFollowUpFailedAsRemoved(t *testing.T) {
	t.Parallel()
	f := newCleanupFixture(t)
	rootPath, rootBranch := f.checkout("root")
	f.followUp = errors.New("close terminals failed")
	f.run(store.WorkItem{
		ID: "root", State: string(engine.StateDone), WorktreePath: rootPath, Branch: rootBranch,
		Disposition: receiptJSON(t, DispositionReceipt{Action: string(dispositionMerge), Policy: dispositionManual, At: 1, CleanupFailed: true}),
	})

	result, err := f.service.CleanupItem("root")
	if err == nil || !strings.Contains(err.Error(), "close terminals failed") {
		t.Fatalf("CleanupItem error = %v, want the follow-up failure", err)
	}
	if !slices.Equal(result.Removed, []string{rootPath}) || len(result.Retained) != 0 {
		t.Fatalf("result = %+v, want the checkout removed and nothing kept", result)
	}
	if stored := f.get("root"); stored.WorktreePath != "" || stored.Branch != rootBranch {
		t.Fatalf("root workspace = %q %q, want path cleared and branch kept", stored.WorktreePath, stored.Branch)
	}
	if f.receipt("root").CleanupFailed {
		t.Fatal("receipt says a checkout is still on disk")
	}
}

// Cleanup keeps a cancelled run's branches; discarding the run afterwards
// still owes them. The preview names each kept branch, the discard deletes
// them, and the records stop naming them.
func TestDiscardAfterCleanupDeletesTheKeptBranches(t *testing.T) {
	t.Parallel()
	f := newCleanupFixture(t)
	rootPath, rootBranch := f.checkout("root")
	unitPath, unitBranch := f.checkout("unit")
	f.run(store.WorkItem{ID: "root", State: string(engine.StateCancelled), WorktreePath: rootPath, Branch: rootBranch})
	f.unit("root", "u1", unitPath, unitBranch)
	if _, err := f.service.CleanupItem("root"); err != nil {
		t.Fatal(err)
	}

	preview, err := f.service.DiscardPreview("root")
	if err != nil {
		t.Fatal(err)
	}
	branches := make([]string, 0, len(preview.Worktrees))
	for _, worktree := range preview.Worktrees {
		if worktree.Path != "" || worktree.Present {
			t.Errorf("preview row %+v names a checkout that is gone", worktree)
		}
		branches = append(branches, worktree.Branch)
	}
	if want := []string{rootBranch, unitBranch}; !slices.Equal(branches, want) {
		t.Fatalf("preview branches = %v, want %v", branches, want)
	}

	receipt, err := f.service.DiscardItem(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Discarded == nil || !slices.Equal(receipt.Discarded.DeletedBranches, []string{rootBranch, unitBranch}) {
		t.Fatalf("discard receipt = %+v, want both kept branches deleted", receipt.Discarded)
	}
	for _, branch := range []string{rootBranch, unitBranch} {
		if f.branchExists(branch) {
			t.Errorf("branch %s survived the discard", branch)
		}
	}
	if stored := f.get("root"); stored.Branch != "" {
		t.Fatalf("root branch = %q, want cleared", stored.Branch)
	}
	afterPreview, err := f.service.DiscardPreview("root")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterPreview.Worktrees) != 0 {
		t.Fatalf("post-discard preview worktrees = %+v, want empty", afterPreview.Worktrees)
	}
}

// A root with no checkout of its own still holds its tree's: a called run's
// counts until a cleanup removes it, and one the cleanup kept still counts.
func TestTreeHoldsCheckoutSeesDescendantCheckouts(t *testing.T) {
	t.Parallel()
	f := newCleanupFixture(t)
	childPath, childBranch := f.checkout("child")
	grandPath, grandBranch := f.checkout("grandchild")
	f.run(store.WorkItem{ID: "root", State: string(engine.StateCancelled)})
	f.run(store.WorkItem{ID: "child", ParentItemID: "root", ParentPhaseID: "call", ParentAttempt: 1, CallDepth: 1,
		State: string(engine.StateCancelled), WorktreePath: childPath, Branch: childBranch})
	f.run(store.WorkItem{ID: "grandchild", ParentItemID: "child", ParentPhaseID: "call", ParentAttempt: 1, CallDepth: 2,
		State: string(engine.StateCancelled), WorktreePath: grandPath, Branch: grandBranch})
	writeCleanupFile(t, grandPath, "draft.txt", "not committed\n")
	holds := func() bool {
		t.Helper()
		held, err := f.service.TreeHoldsCheckout("root", f.project.Path)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	if !holds() {
		t.Fatal("a root whose called runs hold checkouts reports none")
	}
	if _, err := f.service.CleanupItem("root"); err != nil {
		t.Fatal(err)
	}
	if !holds() {
		t.Fatal("the kept grandchild checkout is not reported")
	}
	if err := os.Remove(filepath.Join(grandPath, "draft.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.CleanupItem("root"); err != nil {
		t.Fatal(err)
	}
	if holds() {
		t.Fatal("a tree with every checkout removed still reports one")
	}
}
