package threadapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/chatmodel"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil/waitfor"
)

type testModels struct{}

func (m *testModels) Seed(_ context.Context, providerName, model string) store.ChatModelProfile {
	return chatmodel.FallbackProfile(providerName, model, string(provider.Claude))
}
func (m *testModels) Sanitize(profile store.ChatModelProfile) store.ChatModelProfile {
	return chatmodel.SanitizeProfile(profile)
}
func (m *testModels) SupportsReasoningEffort(providerName, model, effort string) bool {
	return provider.ReasoningEffortSupportedForModel(providerName, model, effort)
}
func (m *testModels) CoerceReasoningEffort(providerName, model, effort string) string {
	return string(provider.CoerceReasoningEffortForModel(providerName, model, provider.NormalizeReasoningEffort(effort)))
}
func (m *testModels) SupportsFastMode(providerName, model string) bool {
	candidate, found := provider.FindModel(providerName, model)
	return found && chatmodel.HasCapability(candidate, provider.ModelCapabilityFastMode)
}
func (m *testModels) SavedFastModeStands(providerName, model string) bool {
	return m.SupportsFastMode(providerName, model)
}
func (m *testModels) ContextWindowOptions(providerName, model string) []provider.ContextWindowOption {
	return chatmodel.ContextWindowOptions(providerName, model)
}
func (m *testModels) DraftDefaults(providerName, model, effort string, fastMode bool) (string, bool) {
	return m.CoerceReasoningEffort(providerName, model, effort), fastMode && m.SupportsFastMode(providerName, model)
}

func (m *testModels) DefaultModel(providerName string) string {
	return chatmodel.FallbackModelForProvider(providerName)
}

func (m *testModels) ValidateModel(providerName, model string) error {
	return provider.ValidateModelID(providerName, model, provider.ModelsForProvider(providerName))
}

type testWorkspace struct {
	currentBranch string
	findPath      string
	findBranch    string
	createPath    string
	createBranch  string
	// createErr fails the cut, and cuts records what each CreateWorktree call
	// was asked for, which is the only place a test can see that the caller's
	// base choice reached git.
	createErr error
	cuts      []WorktreeCut
	// createdTip is the commit each cut reports it made its branch at;
	// removed records the cuts RemoveCutWorktree was asked to undo.
	createdTip string
	removed    []CutWorktree
	// origin is what ObserveOrigin reports for any path. Zero by default, so
	// a test that says nothing about git provenance asserts the "workspace is
	// not a repository" shape for free.
	origin store.ThreadOrigin
}

func (w *testWorkspace) CurrentBranch(string) string { return w.currentBranch }

func (w *testWorkspace) ObserveOrigin(string) store.ThreadOrigin { return w.origin }
func (w *testWorkspace) FindWorktree(string, string) (string, string, bool, error) {
	return w.findPath, w.findBranch, w.findPath != "", nil
}
func (w *testWorkspace) CreateWorktree(_ context.Context, _ string, cut WorktreeCut) (CutWorktree, error) {
	w.cuts = append(w.cuts, cut)
	if w.createErr != nil {
		return CutWorktree{}, w.createErr
	}
	return CutWorktree{Path: w.createPath, Branch: w.createBranch, Tip: w.createdTip}, nil
}

func (w *testWorkspace) RemoveCutWorktree(_ string, cut CutWorktree) error {
	w.removed = append(w.removed, cut)
	return nil
}

type setupRecorder struct {
	started []string
	store   *store.Store
}

func (r *setupRecorder) Start(thread store.Thread) {
	r.started = append(r.started, thread.ID)
	_ = r.store.SetThreadWorktreeSetupState(thread.ID, store.WorktreeSetupStateRunning)
}

func newServiceFixture(t *testing.T) (*Service, *store.Store, *testModels) {
	t.Helper()
	database := storetest.Clone(t)
	if _, err := database.CreateProject(store.Project{
		ID: "project", Path: "/repo", Name: "repo", CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	models := &testModels{}
	service := New(Deps{
		Store:       database,
		Models:      models,
		Workspace:   &testWorkspace{currentBranch: "main"},
		LifeContext: t.Context,
		Now:         func() time.Time { return time.UnixMilli(1234) },
		NewID:       func() string { return "thread" },
	})
	return service, database, models
}

// newBranchCut is the cut of a new branch named name from the current branch.
func newBranchCut(name string) *WorktreeCut {
	return &WorktreeCut{Target: gitops.WorktreeTarget{Ref: gitops.BranchRef(name)}}
}

// Branch is recorded exactly as given, and a name git would refuse is an
// error rather than a row naming no branch, for an inherited worktree and
// for the plain workspace alike.
func TestCreateRecordsBranchVerbatimAndRefusesAnInvalidOne(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	service.deps.Workspace = &testWorkspace{findPath: "/repo-worktrees/feature", findBranch: "feature/one"}
	for _, opts := range []CreateOptions{
		{ProjectID: "project", Branch: "bad..name"},
		{ProjectID: "project", Branch: "--orphan"},
		{ProjectID: "project", WorktreePath: "/repo-worktrees/feature", Branch: "a..b"},
	} {
		if thread, err := service.Create(opts); err == nil {
			t.Errorf("Create(branch %q) = thread on %q, want a refusal", opts.Branch, thread.Branch)
		}
	}
	if threads, err := database.ListThreads(); err != nil || len(threads) != 0 {
		t.Fatalf("threads = %d (%v), want none", len(threads), err)
	}
	thread, err := service.Create(CreateOptions{ProjectID: "project", Branch: "  _wip/x  "})
	if err != nil || thread.Branch != "_wip/x" {
		t.Fatalf("Create(_wip/x) = branch %q, %v; want it verbatim", thread.Branch, err)
	}
}

func TestCreatePreservesProjectAndWorkspaceDistinction(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	setup := &setupRecorder{store: database}
	service.deps.Workspace = &testWorkspace{
		findPath: "/repo-worktrees/feature", findBranch: "feature/one",
	}
	service.deps.WorktreeSetup = setup

	thread, err := service.Create(CreateOptions{
		ProjectID: "project", WorktreePath: "/repo-worktrees/feature",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if thread.ProjectPath != "/repo" || thread.WorkspacePath != "/repo-worktrees/feature" || thread.WorktreePath != "/repo-worktrees/feature" {
		t.Fatalf("thread paths = project %q workspace %q worktree %q", thread.ProjectPath, thread.WorkspacePath, thread.WorktreePath)
	}
	if thread.Branch != "feature/one" {
		t.Fatalf("Branch = %q, want feature/one", thread.Branch)
	}
	if thread.WorktreeSetupState != store.WorktreeSetupStateNone {
		t.Fatalf("WorktreeSetupState = %q, want empty", thread.WorktreeSetupState)
	}
	if len(setup.started) != 0 {
		t.Fatalf("setup calls = started %v", setup.started)
	}
}

func TestCreateStartsSetupOnlyForWorktreeItCuts(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	setup := &setupRecorder{store: database}
	workspace := &testWorkspace{
		createPath: "/repo-worktrees/new", createBranch: "feature/new",
	}
	service.deps.Workspace = workspace
	service.deps.WorktreeSetup = setup
	thread, err := service.Create(CreateOptions{
		ProjectID: "project",
		Worktree:  &WorktreeCut{Target: gitops.WorktreeTarget{Ref: gitops.BranchRef("feature/new")}, Base: "release/2", BaseLocal: true},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if thread.WorkspacePath != "/repo-worktrees/new" || thread.Branch != "feature/new" {
		t.Fatalf("created worktree thread = %+v", thread)
	}
	if len(setup.started) != 1 {
		t.Fatalf("setup calls = started %v", setup.started)
	}
	want := WorktreeCut{Target: gitops.WorktreeTarget{Ref: gitops.BranchRef("feature/new")}, Base: "release/2", BaseLocal: true}
	if len(workspace.cuts) != 1 || workspace.cuts[0] != want {
		t.Fatalf("cuts = %+v, want one %+v", workspace.cuts, want)
	}
}

// A worktree that cannot be cut has no thread to belong to, so the failure
// is the whole creation's failure: no row, no setup run, and the git reason
// travels out to the caller.
func TestCreateFailsWhenTheWorktreeCannotBeCut(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	setup := &setupRecorder{store: database}
	service.deps.Workspace = &testWorkspace{createErr: errors.New("branch already checked out")}
	service.deps.WorktreeSetup = setup

	_, err := service.Create(CreateOptions{ProjectID: "project", Worktree: newBranchCut("feature/new")})
	if err == nil {
		t.Fatal("Create reported a thread for a worktree git refused to cut")
	}
	if !strings.Contains(err.Error(), "branch already checked out") {
		t.Fatalf("Create error = %v, want git's reason", err)
	}
	threads, listErr := database.ListThreads()
	if listErr != nil {
		t.Fatalf("ListThreads: %v", listErr)
	}
	if len(threads) != 0 {
		t.Fatalf("threads = %+v, want none", threads)
	}
	if len(setup.started) != 0 {
		t.Fatalf("setup ran for a worktree that was never cut: %v", setup.started)
	}
}

// A cut whose thread row cannot be written belongs to no thread, so the
// creation takes it back, branch included, and reports the insert's cause.
func TestCreateUndoesTheCutWhenTheThreadCannotBeWritten(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	setup := &setupRecorder{store: database}
	workspace := &testWorkspace{createPath: "/repo-worktrees/new", createBranch: "feature/new", createdTip: "c0ffee"}
	service.deps.Workspace = workspace
	service.deps.WorktreeSetup = setup
	// The fixture mints one id, so a second thread's insert collides.
	if _, err := service.Create(CreateOptions{ProjectID: "project"}); err != nil {
		t.Fatal(err)
	}

	_, cut, err := service.CreateWithWorktree(CreateOptions{ProjectID: "project", Worktree: newBranchCut("feature/new")})
	if err == nil {
		t.Fatal("Create reported a thread whose row was never written")
	}
	want := CutWorktree{Path: "/repo-worktrees/new", Branch: "feature/new", Tip: "c0ffee"}
	if len(workspace.removed) != 1 || workspace.removed[0] != want {
		t.Fatalf("removed = %+v, want the cut %+v", workspace.removed, want)
	}
	if cut != (CutWorktree{}) || len(setup.started) != 0 {
		t.Fatalf("cut = %+v, setup = %v; want neither", cut, setup.started)
	}
}

func TestLifecycleAndWorkspaceWideBranchUpdate(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	first, err := service.Create(CreateOptions{ProjectID: "project"})
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	service.deps.NewID = func() string { return "second" }
	second, err := service.Create(CreateOptions{ProjectID: "project"})
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	if err := database.InsertItem(store.Item{ID: "item", ThreadID: first.ID, TurnIndex: 0, Kind: "user_text", Role: "user", Summary: "hello", CreatedAt: 1}); err != nil {
		t.Fatalf("InsertItem: %v", err)
	}
	listed, err := service.List()
	if err != nil || len(listed) != 1 || listed[0].ID != first.ID {
		t.Fatalf("List = %+v, %v; want only materialized thread", listed, err)
	}
	rows, err := service.UpdateBranch("/repo", "feature/shared")
	if err != nil || len(rows) != 2 {
		t.Fatalf("UpdateBranch = %+v, %v", rows, err)
	}
	if _, _, err := service.Archive(first.ID); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	archived, err := service.ListArchived()
	if err != nil || len(archived) != 1 || archived[0].ID != first.ID {
		t.Fatalf("ListArchived = %+v, %v", archived, err)
	}
	if _, _, err := service.Unarchive(first.ID); err != nil {
		t.Fatalf("Unarchive: %v", err)
	}
	if _, _, err := service.Pin(second.ID); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	if _, _, err := service.Unpin(second.ID); err != nil {
		t.Fatalf("Unpin: %v", err)
	}
}

func TestModelSelectionClearsProviderStateAndHonorsProviderLock(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	thread, err := service.Create(CreateOptions{ProjectID: "project", Provider: "claude", Model: "claude-sonnet-4-6"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	thread.SessionRef = "claude-session"
	thread.PendingForkRef = "parent"
	thread.PendingForkResumeAt = "leaf"
	if err := database.UpdateThread(thread); err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}
	update, err := service.UpdateModelSelection(thread.ID, "codex", "gpt-5.4", nil)
	if err != nil {
		t.Fatalf("UpdateModelSelection: %v", err)
	}
	if !update.ProviderChanged() || update.Thread.SessionRef != "" || update.Thread.PendingForkRef != "" || update.Thread.PendingForkResumeAt != "" {
		t.Fatalf("provider switch result = %+v", update)
	}

	if err := database.InsertItem(store.Item{ID: "user", ThreadID: thread.ID, TurnIndex: 0, Kind: "user_text", Role: "user", Summary: "hello", CreatedAt: 1}); err != nil {
		t.Fatalf("InsertItem: %v", err)
	}
	if _, err := service.UpdateModelSelection(thread.ID, "claude", "claude-sonnet-4-6", nil); err == nil || err.Error() != "update provider: thread is locked to codex (start a new thread to use claude)" {
		t.Fatalf("UpdateModelSelection locked error = %v", err)
	}
}

// A selection that changes the thread's runtime mode asks accessChange first,
// with the modes it moves between; a refusal saves nothing. A selection that
// keeps the mode does not ask.
func TestModelSelectionAsksBeforeChangingAccess(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	thread, err := service.Create(CreateOptions{ProjectID: "project", Provider: "claude", Model: "claude-sonnet-4-6"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := database.UpdateRuntimeMode(thread.ID, string(provider.RuntimeReadOnly)); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertChatModelProfile(store.ChatModelProfile{Provider: "claude", Model: "claude-opus-4-7", RuntimeMode: string(provider.RuntimeFullAccess)}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertChatModelProfile(store.ChatModelProfile{Provider: "claude", Model: "claude-haiku-4-5", RuntimeMode: string(provider.RuntimeReadOnly)}); err != nil {
		t.Fatal(err)
	}
	refusal := errors.New("refused")
	var asked [][2]provider.RuntimeMode
	ask := func(from, to provider.RuntimeMode) error {
		asked = append(asked, [2]provider.RuntimeMode{from, to})
		return refusal
	}
	if _, err := service.UpdateModelSelection(thread.ID, "claude", "claude-opus-4-7", ask); !errors.Is(err, refusal) {
		t.Fatalf("UpdateModelSelection = %v, want the refusal", err)
	}
	if len(asked) != 1 || asked[0] != [2]provider.RuntimeMode{provider.RuntimeReadOnly, provider.RuntimeFullAccess} {
		t.Fatalf("asked %v, want read-only to full-access once", asked)
	}
	stored, err := database.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Model != "claude-sonnet-4-6" || stored.RuntimeMode != string(provider.RuntimeReadOnly) {
		t.Fatalf("a refused selection saved model %q mode %q", stored.Model, stored.RuntimeMode)
	}
	if _, err := service.UpdateModelSelection(thread.ID, "claude", "claude-haiku-4-5", ask); err != nil {
		t.Fatalf("a selection that keeps the mode: %v", err)
	}
	if len(asked) != 1 {
		t.Fatalf("a selection that keeps the mode asked: %v", asked)
	}
}

func TestModePolicyKeepsThreadTypeImmutable(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	thread, err := service.Create(CreateOptions{ProjectID: "project"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	updated, err := service.UpdateMode(thread.ID, "plan")
	if err != nil || updated.Thread.Mode != "plan" {
		t.Fatalf("UpdateMode = %+v, %v", updated, err)
	}
	thread.Mode = "workflow"
	if err := database.UpdateThread(thread); err != nil {
		t.Fatalf("UpdateThread workflow: %v", err)
	}
	if _, err := service.UpdateMode(thread.ID, "chat"); err == nil {
		t.Fatal("UpdateMode(workflow -> chat) error = nil")
	}
}

func TestModePolicyValidatesSetAndCreateModes(t *testing.T) {
	service, _, _ := newServiceFixture(t)
	thread, err := service.Create(CreateOptions{ProjectID: "project", Mode: "plan"})
	if err != nil || thread.Mode != "plan" {
		t.Fatalf("Create(plan) = %+v, %v", thread, err)
	}
	for _, mode := range []string{"", "nonsense", "PLAN", "design", "workflow"} {
		if _, err := service.UpdateMode(thread.ID, mode); err == nil {
			t.Errorf("UpdateMode(%q) error = nil", mode)
		}
	}
	for _, mode := range []string{"design", "workflow", "bogus"} {
		service.deps.NewID = func() string { return "bad-" + mode }
		if _, err := service.Create(CreateOptions{ProjectID: "project", Mode: mode}); err == nil {
			t.Errorf("Create(%q) error = nil", mode)
		}
	}
}

// Creation runs under the application lifetime, so a service wired without
// one refuses to create rather than seeding under no lifetime at all.
func TestCreateRefusesWithoutTheApplicationLifetime(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	service.deps.LifeContext = nil
	if thread, err := service.Create(CreateOptions{ProjectID: "project"}); err == nil || !strings.Contains(err.Error(), "application lifetime unavailable") {
		t.Fatalf("Create = %+v, %v; want the missing lifetime refused", thread, err)
	}
	if thread, err := service.StartTerminal(TerminalOptions{ProjectID: "project"}); err == nil || !strings.Contains(err.Error(), "application lifetime unavailable") {
		t.Fatalf("StartTerminal = %+v, %v; want the missing lifetime refused", thread, err)
	}
	if _, err := database.GetThread("thread"); err == nil {
		t.Fatal("a refused creation wrote a thread row")
	}
}

func TestThreadLocksSerializeSameKeyAndAllowDifferentKeys(t *testing.T) {
	service := New(Deps{})
	unlock := service.Lock("one")

	acquired := make(chan struct{})
	release := make(chan struct{})
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		secondUnlock := service.Lock("one")
		close(acquired)
		<-release
		secondUnlock()
	}()
	waitfor.Until(t, "the same-key waiter to queue on the lock", func() bool { return service.Refs("one") == 2 })
	select {
	case <-acquired:
		t.Fatal("same-key waiter acquired while held")
	default:
	}
	otherUnlock := service.Lock("two")
	otherUnlock()
	unlock()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("same-key waiter did not acquire after release")
	}
	close(release)
	wait.Wait()
}

func TestEnsureCanForkStorePolicy(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	thread, err := service.Create(CreateOptions{ProjectID: "project"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := service.EnsureCanFork(thread, nil); err == nil {
		t.Fatal("EnsureCanFork on an empty thread = nil, want refusal")
	}
	item := store.Item{ID: "user", ThreadID: thread.ID, TurnIndex: 1, Kind: "user_text", Role: "user", Summary: "hello", CreatedAt: 1}
	if err := database.InsertItem(item); err != nil {
		t.Fatalf("InsertItem: %v", err)
	}
	if err := service.EnsureCanFork(thread, nil); err != nil {
		t.Fatalf("EnsureCanFork(nil): %v", err)
	}
	for _, turn := range []int{0, 1} {
		if err := service.EnsureCanFork(thread, &turn); err != nil {
			t.Fatalf("EnsureCanFork(%d): %v", turn, err)
		}
	}
	for _, turn := range []int{-1, 2} {
		if err := service.EnsureCanFork(thread, &turn); err == nil {
			t.Fatalf("EnsureCanFork(%d) = nil, want refusal", turn)
		}
	}
}

func TestUpdateBranchMatchesCanonicalWorkspaceSpelling(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	realRoot := t.TempDir()
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := symlinkForTest(realRoot, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	thread, err := service.Create(CreateOptions{ProjectID: "project", WorkspaceOverride: gitops.CanonicalPath(realRoot)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	rows, err := service.UpdateBranch(link, "feature/canonical")
	if err != nil || len(rows) != 1 || rows[0].ID != thread.ID {
		t.Fatalf("UpdateBranch = %+v, %v", rows, err)
	}
	stored, err := database.GetThread(thread.ID)
	if err != nil || stored.Branch != "feature/canonical" {
		t.Fatalf("stored thread = %+v, %v", stored, err)
	}
}

// TestUpdateBranchReachesRowsStoredUnderAnotherSpelling is the other
// direction of the canonical match, and the one macOS exercises on every
// checkout: the ROW holds a spelling the caller never sees (`/var/...` from
// a temp dir, a symlinked checkout path) while the caller observes the
// resolved one. Matching the caller's spelling and its canonical form found
// nothing; the stored spellings have to be resolved too.
func TestUpdateBranchReachesRowsStoredUnderAnotherSpelling(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	realRoot := t.TempDir()
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := symlinkForTest(realRoot, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	thread, err := service.Create(CreateOptions{ProjectID: "project", WorkspaceOverride: link})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if stored, _ := database.GetThread(thread.ID); stored.WorkspacePath != link {
		t.Fatalf("fixture: WorkspacePath = %q, want the link spelling %q", stored.WorkspacePath, link)
	}
	rows, err := service.UpdateBranch(gitops.CanonicalPath(realRoot), "feature/resolved")
	if err != nil || len(rows) != 1 || rows[0].ID != thread.ID {
		t.Fatalf("UpdateBranch = %+v, %v", rows, err)
	}
	stored, err := database.GetThread(thread.ID)
	if err != nil || stored.Branch != "feature/resolved" {
		t.Fatalf("stored thread = %+v, %v", stored, err)
	}
	// A row in an unrelated directory is untouched: resolving spellings must
	// widen the match to the same directory and nowhere else.
	service.deps.NewID = func() string { return "elsewhere" }
	other, err := service.Create(CreateOptions{ProjectID: "project", WorkspaceOverride: t.TempDir()})
	if err != nil {
		t.Fatalf("Create(other): %v", err)
	}
	if rows, err := service.UpdateBranch(link, "feature/again"); err != nil || len(rows) != 1 || rows[0].ID != thread.ID {
		t.Fatalf("UpdateBranch(link) = %+v, %v; want only the linked thread", rows, err)
	}
	if got, _ := database.GetThread(other.ID); got.Branch == "feature/again" {
		t.Fatal("a thread in another directory took the branch")
	}
}

// TestDefaultsCarriesItsCallersDeadlineIntoTheStore pins the half of the
// bound that lives here: the caller's context must reach the store reads.
// An expired context is the deterministic stand-in for the pool that is
// wedged long enough for the deadline to expire; internal/store covers a
// genuinely blocked read pool.
func TestDefaultsCarriesItsCallersDeadlineIntoTheStore(t *testing.T) {
	service, _, _ := newServiceFixture(t)

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	if _, err := service.Defaults(expired, CreateOptions{ProjectID: "project"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Defaults(expired ctx) = %v, want context.DeadlineExceeded", err)
	}
	// The same call under a live context still answers, so the failure above
	// is the deadline and not a broken fixture.
	defaults, err := service.Defaults(context.Background(), CreateOptions{ProjectID: "project"})
	if err != nil {
		t.Fatalf("Defaults: %v", err)
	}
	if defaults.WorkspacePath != "/repo" {
		t.Fatalf("WorkspacePath = %q, want /repo", defaults.WorkspacePath)
	}
}

// A thread in a home has no project and the home as its workspace; it
// reads no branch or origin, joins no recent workspaces, and records the
// assistant it helps. Project, group, worktree, branch and workspace
// choices are refused beside a home, and a relative home is refused.
func TestCreateInAHome(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	service.deps.Workspace = &testWorkspace{currentBranch: "main", origin: store.ThreadOrigin{Branch: "main", HeadCommit: "0123456789abcdef0123456789abcdef01234567"}}
	ids := []string{"assistant", "helper"}
	made := 0
	service.deps.NewID = func() string {
		made++
		if made <= len(ids) {
			return ids[made-1]
		}
		return fmt.Sprintf("thread-%d", made)
	}

	thread, err := service.Create(CreateOptions{Home: " /config/agents/a1 ", Title: "Ops"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	reloaded, err := database.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ProjectID != "" || reloaded.WorkspacePath != "/config/agents/a1" || reloaded.Branch != "" || !reloaded.Origin.IsZero() || reloaded.HelperOfAgentID != "" {
		t.Fatalf("home thread = project %q workspace %q branch %q origin %+v helperOf %q",
			reloaded.ProjectID, reloaded.WorkspacePath, reloaded.Branch, reloaded.Origin, reloaded.HelperOfAgentID)
	}
	if err := database.CreateStandingAgent(store.StandingAgent{ID: "a1", ThreadID: thread.ID, Home: "/config/agents/a1"}); err != nil {
		t.Fatal(err)
	}
	helper, err := service.Create(CreateOptions{Home: "/config/agents/a1", HelperOfAgentID: "a1"})
	if err != nil {
		t.Fatalf("Create helper: %v", err)
	}
	if reloaded, err := database.GetThread(helper.ID); err != nil || reloaded.HelperOfAgentID != "a1" {
		t.Fatalf("helper = %+v, %v", reloaded, err)
	}

	for name, opts := range map[string]CreateOptions{
		"project":   {Home: "/h", ProjectID: "project"},
		"group":     {Home: "/h", GroupID: "g"},
		"worktree":  {Home: "/h", Worktree: &WorktreeCut{}},
		"inherited": {Home: "/h", WorktreePath: "/repo-worktrees/feature"},
		"workspace": {Home: "/h", WorkspaceOverride: "/elsewhere"},
		"branch":    {Home: "/h", Branch: "feature"},
		"relative":  {Home: "agents/a1"},
	} {
		if _, err := service.Create(opts); err == nil {
			t.Errorf("%s: a thread was created", name)
		}
	}
	// A helper lives in its assistant's home, never in a project.
	for name, opts := range map[string]CreateOptions{
		"helper in a project": {ProjectID: "project", HelperOfAgentID: "a1"},
		"helper with no home": {HelperOfAgentID: "a1"},
	} {
		if _, err := service.Create(opts); err == nil || !strings.Contains(err.Error(), "a helper lives in its assistant's home") {
			t.Errorf("%s = %v, want the helper refused", name, err)
		}
	}
}

// An assistant's current thread is torn down only once nothing lives under
// it: a teardown that finds a helper left refuses before touching anything,
// keeping the assistant and its commit for the next attempt, which finishes
// it once the helper is gone. From the commit no helper is recorded for it.
func TestAnAssistantsDeleteDropsItOnlyOnceNothingLivesUnderIt(t *testing.T) {
	service, database, _ := newServiceFixture(t)
	next := 0
	service.deps.NewID = func() string { next++; return fmt.Sprintf("thread-%d", next) }
	home := "/config/agents/ops"
	ops, err := service.Create(CreateOptions{Home: home, Title: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.CreateStandingAgent(store.StandingAgent{ID: "ops", ThreadID: ops.ID, Home: home}); err != nil {
		t.Fatal(err)
	}
	helper, err := service.Create(CreateOptions{Home: home, HelperOfAgentID: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.BeginThreadDelete(ops.ID); err != nil {
		t.Fatal(err)
	}

	homeChecked := false
	err = service.tearDown(ops.ID, DeletePorts{
		AssistantHome: func(string) (func() error, error) { homeChecked = true; return nil, nil },
	})
	var left *store.AssistantDependentsError
	if !errors.As(err, &left) || left.Helpers != 1 {
		t.Fatalf("a teardown with a helper left = %v, want it refused", err)
	}
	if homeChecked {
		t.Fatal("the refused teardown reached the assistant's home")
	}
	if _, found, err := database.GetStandingAgent(ops.ID); err != nil || !found {
		t.Fatalf("the assistant after the refused teardown = %v %v", found, err)
	}
	if pending, err := database.ListPendingThreadDeletes(); err != nil || !slices.Equal(pending, []string{ops.ID}) {
		t.Fatalf("pending deletes = %q %v, want the assistant committed", pending, err)
	}
	if _, err := service.Create(CreateOptions{Home: home, HelperOfAgentID: "ops"}); !errors.Is(err, store.ErrHelperOfNoAssistant) {
		t.Fatalf("a helper of a committed assistant = %v, want it refused", err)
	}

	if err := database.BeginThreadDelete(helper.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{helper.ID, ops.ID} {
		if err := service.Destroy(id, DeletePorts{}); err != nil {
			t.Fatalf("destroy %s: %v", id, err)
		}
	}
	if _, found, err := database.GetAgent("ops"); err != nil || found {
		t.Fatalf("the record after the delete = %v %v", found, err)
	}
}

// The created row is read back in its insert's transaction, the last
// step of a creation that can fail. A read that fails leaves no thread,
// takes back the worktree the creation cut and starts no setup; a
// terminal's creation leaves no row either.
func TestCreateUndoesEverythingWhenTheCreatedRowCannotBeRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	database, err := store.New(path)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.CreateProject(store.Project{ID: "project", Path: "/repo", Name: "repo", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	setup := &setupRecorder{store: database}
	workspace := &testWorkspace{createPath: "/repo-worktrees/new", createBranch: "feature/new", createdTip: "c0ffee"}
	service := New(Deps{
		Store: database, Models: &testModels{}, Workspace: workspace, WorktreeSetup: setup, LifeContext: t.Context,
		Now: func() time.Time { return time.UnixMilli(1234) }, NewID: func() string { return "thread" },
	})
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	// A column the read cannot scan makes the row unreadable.
	if _, err := raw.Exec(`CREATE TRIGGER unreadable_thread AFTER INSERT ON threads BEGIN UPDATE threads SET last_read_at = 'unreadable' WHERE id = NEW.id; END`); err != nil {
		t.Fatal(err)
	}

	thread, cut, err := service.CreateWithWorktree(CreateOptions{ProjectID: "project", Worktree: newBranchCut("feature/new")})
	if err == nil {
		t.Fatalf("CreateWithWorktree = %+v, want the read's failure", thread)
	}
	if _, getErr := database.GetThread("thread"); !errors.Is(getErr, store.ErrNotFound) {
		t.Fatalf("GetThread after the failed create = %v, want no row", getErr)
	}
	want := CutWorktree{Path: "/repo-worktrees/new", Branch: "feature/new", Tip: "c0ffee"}
	if len(workspace.removed) != 1 || workspace.removed[0] != want {
		t.Fatalf("removed = %+v, want the cut %+v", workspace.removed, want)
	}
	if cut != (CutWorktree{}) || len(setup.started) != 0 {
		t.Fatalf("cut = %+v, setup = %v; want neither", cut, setup.started)
	}

	if _, err := service.StartTerminal(TerminalOptions{ProjectID: "project"}); err == nil {
		t.Fatal("StartTerminal reported a terminal it could not read")
	}
	if _, getErr := database.GetThread("thread"); !errors.Is(getErr, store.ErrNotFound) {
		t.Fatalf("GetThread after the failed terminal = %v, want no row", getErr)
	}
}
