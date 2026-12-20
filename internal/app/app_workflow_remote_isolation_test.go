package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflowhost"
	"agent-overflow/internal/worktreesetup"
)

// finishedReceipt records a finished receipt for owner whose worktree and
// branch are a real checkout of repo.
func finishedReceipt(t *testing.T, app *App, owner, dispatchID string, project store.Project, joins []store.WorkflowRemoteJoinBranch) store.WorkflowRemoteReceipt {
	t.Helper()
	head, err := app.gitCore().HeadSHA(project.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.store.AcceptWorkflowRemoteReceipt(store.WorkflowRemoteReceipt{
		CallerDeviceID: owner, DispatchID: dispatchID, RequestDigest: strings.Repeat("0", 64), ProjectID: project.ID,
		InputCommit: head,
	}); err != nil {
		t.Fatal(err)
	}
	branch := "ao/remote-" + uuid.NewString()[:8]
	worktree := filepath.Join(t.TempDir(), "receipt")
	if started, err := app.store.StartWorkflowRemoteReceipt(owner, dispatchID, worktree, branch, joins); err != nil || !started {
		t.Fatalf("start = %v err=%v", started, err)
	}
	if _, err := app.gitCore().CreateInertWorktreeAtCommit(context.Background(), project.Path, worktree, head, branch); err != nil {
		t.Fatal(err)
	}
	artifacts, err := json.Marshal([]workflowhost.RemoteArtifact{{Name: "report", Size: 1, SHA256: strings.Repeat("e", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.store.FinishWorkflowRemoteReceipt(owner, dispatchID, store.WorkflowRemoteReceiptResult{
		State: store.WorkflowReceiptFinished, Outcome: json.RawMessage(`{"kind":"done"}`), Artifacts: artifacts,
	}); err != nil {
		t.Fatal(err)
	}
	receipt, err := app.store.GetWorkflowRemoteReceipt(owner, dispatchID)
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

// Two paired computers may choose the same dispatch ID. Neither can read,
// stop, collect or download the other's work, and each one's spend is its own.
func TestRemoteWorkflowCallersCannotReachEachOthersReceipts(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	project := identifiedProject(t, app, testutil.InitGitRepo(t))
	first := callFrom(pairSessionWithScopes(t, app, "thumb-first", identity.Scopes).ID, false)
	second := callFrom(pairSessionWithScopes(t, app, "thumb-second", identity.Scopes).ID, false)
	firstOwner, err := app.remoteCommandOwner(first)
	if err != nil {
		t.Fatal(err)
	}
	secondOwner, err := app.remoteCommandOwner(second)
	if err != nil || secondOwner == firstOwner {
		t.Fatalf("owners %q and %q err=%v", firstOwner, secondOwner, err)
	}
	const dispatchID = "0b8e7d6c-5a4b-4f3e-8d2c-1b0a9f8e7d6c"
	receipt := finishedReceipt(t, app, firstOwner, dispatchID, project, nil)
	if err := app.store.AppendUsage([]store.UsageLedgerRow{{
		CreatedAt: time.Now().UnixMilli(), WorkItemID: workflowhost.HostedItemID(firstOwner, dispatchID),
		Provider: "claude", Model: "sonnet", InputTokens: 40, OutputTokens: 9, CostUSD: 0.1, CostSource: "wire",
	}}); err != nil {
		t.Fatal(err)
	}

	if status, err := app.WorkflowRemoteStatus(second, dispatchID); err != nil || status.Known {
		t.Fatalf("the second caller read the first's receipt: %+v err=%v", status, err)
	}
	// The second caller's stop of an ID it never dispatched leaves its own
	// tombstone; it never reaches the first caller's receipt.
	if stopped, err := app.WorkflowRemoteStop(second, dispatchID); err != nil || stopped.State != store.WorkflowReceiptStopped || stopped.OutputCommit != "" {
		t.Fatalf("the second caller's stop = %+v err=%v", stopped, err)
	}
	if _, err := app.WorkflowRemoteCollect(second, dispatchID); err != nil {
		t.Fatal(err)
	}
	_, err = app.WorkflowRemoteDownload(second, WorkflowRemoteDownloadRequest{DispatchID: dispatchID, Kind: workflowRemoteDownloadArtifact, Name: "report"})
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_not_finished" {
		t.Fatalf("the second caller's download err = %v", err)
	}
	if after, err := app.store.GetWorkflowRemoteReceipt(firstOwner, dispatchID); err != nil || after.Collected || after.StopRequested {
		t.Fatalf("the first caller's receipt changed: %+v err=%v", after, err)
	}
	if _, err := os.Stat(receipt.WorktreePath); err != nil {
		t.Fatalf("the first caller's worktree is gone: %v", err)
	}
	// The second caller's own receipt under that ID, its tombstone, has no
	// share of the first's spend, and a dispatch arriving for it starts nothing.
	if accepted, fresh, err := app.store.AcceptWorkflowRemoteReceipt(store.WorkflowRemoteReceipt{
		CallerDeviceID: secondOwner, DispatchID: dispatchID, RequestDigest: strings.Repeat("1", 64), ProjectID: project.ID,
		InputCommit: receipt.InputCommit,
	}); err != nil || fresh || accepted.State != store.WorkflowReceiptStopped {
		t.Fatalf("second accept = %+v fresh=%v err=%v", accepted, fresh, err)
	}
	if view, err := app.WorkflowRemoteStatus(second, dispatchID); err != nil || len(view.Usage) != 0 {
		t.Fatalf("the second caller's receipt = %+v err=%v", view, err)
	}
	if view, err := app.WorkflowRemoteStatus(first, dispatchID); err != nil || len(view.Usage) != 1 {
		t.Fatalf("the first caller's receipt = %+v err=%v", view, err)
	}
}

// Collect needs git:operate, waits for a stopping start, retires exactly what
// the receipt made, and is marked only once that is done.
func TestRemoteWorkflowCollectRetiresOnlyWhatTheReceiptMade(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	repo := testutil.InitGitRepo(t)
	project := identifiedProject(t, app, repo)
	operateOnly := callFrom(pairSessionWithScopes(t, app, "thumb-operate", []identity.Scope{
		identity.ScopeThreadsRead, identity.ScopeThreadsOperate}).ID, false)
	full := callFrom(pairSessionWithScopes(t, app, "thumb-full", identity.Scopes).ID, false)
	owner, err := app.remoteCommandOwner(full)
	if err != nil {
		t.Fatal(err)
	}
	operateOwner, err := app.remoteCommandOwner(operateOnly)
	if err != nil {
		t.Fatal(err)
	}
	head, err := app.gitCore().HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	const dispatchID = "1c9f8e7d-6b5a-4f3e-9d2c-1b0a9f8e7d6c"
	joins := []store.WorkflowRemoteJoinBranch{{Name: "ao/remote-join-made", Head: head}, {Name: "ao/remote-join-moved", Head: head}}
	receipt := finishedReceipt(t, app, owner, dispatchID, project, joins)
	testutil.RunGit(t, repo, "branch", "ao/remote-join-made", head)
	testutil.RunGit(t, repo, "branch", "ao/remote-join-moved", head)
	testutil.RunGit(t, repo, "branch", receipt.Branch+"-unrecorded", head)
	// Someone built on a branch the receipt made; it is theirs now.
	testutil.RunGit(t, repo, "checkout", "-q", "ao/remote-join-moved")
	testutil.RunGit(t, repo, "commit", "-q", "--allow-empty", "-m", "built on it")
	testutil.RunGit(t, repo, "checkout", "-q", "-")

	finishedReceipt(t, app, operateOwner, dispatchID, project, nil)
	_, err = app.WorkflowRemoteCollect(operateOnly, dispatchID)
	wantScopeRefusal(t, err, transport.ScopeGitOperate)

	receiptKey := workflowRemoteReceiptKey(owner, dispatchID)
	running := &workflowRemoteRun{cancel: func() {}}
	app.workflowRemote.mu.Lock()
	app.workflowRemote.running = map[string]*workflowRemoteRun{receiptKey: running}
	app.workflowRemote.mu.Unlock()
	_, err = app.WorkflowRemoteCollect(full, dispatchID)
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_still_running" {
		t.Fatalf("collect while starting err = %v", err)
	}
	if after, _ := app.store.GetWorkflowRemoteReceipt(owner, dispatchID); after.Collected {
		t.Fatal("a receipt still starting was marked collected")
	}
	app.releaseWorkflowRemoteRun(receiptKey, running)

	if _, err := app.WorkflowRemoteCollect(full, dispatchID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(receipt.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the receipt's worktree remains: %v", err)
	}
	branches := gitBranches(t, app, repo)
	for name, want := range map[string]bool{
		receipt.Branch: false, "ao/remote-join-made": false, "ao/remote-join-moved": true, receipt.Branch + "-unrecorded": true,
	} {
		if branches[name] != want {
			t.Errorf("branch %s present = %v, want %v", name, branches[name], want)
		}
	}
	if after, _ := app.store.GetWorkflowRemoteReceipt(owner, dispatchID); !after.Collected {
		t.Fatal("a retired receipt is not marked collected")
	}
	if _, err := app.WorkflowRemoteCollect(full, dispatchID); err != nil {
		t.Fatalf("a repeated collect err = %v", err)
	}
}

func gitBranches(t *testing.T, app *App, repo string) map[string]bool {
	t.Helper()
	stdout, _, err := app.gitCore().Execute(repo, "for-each-ref", "--format=%(refname:short)", "refs/heads/")
	if err != nil {
		t.Fatal(err)
	}
	branches := map[string]bool{}
	for _, name := range strings.Fields(stdout) {
		branches[name] = true
	}
	return branches
}

// The final chunk of an upload whose answer was lost is acknowledged as
// imported when it is sent again.
func TestRemoteWorkflowFinalUploadAckSurvivesALostAnswer(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	identifiedProject(t, app, repo)
	ctx := context.Background()
	head, err := app.gitCore().HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	var pack bytes.Buffer
	if err := app.gitCore().WriteTransferObjects(ctx, repo, head, nil, nil, &pack); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pack.Bytes())
	upload := uuid.NewString()
	if _, err := app.WorkflowRemoteObjects(ctx, WorkflowRemoteObjectChunk{RepositoryID: remoteTestRepository, Upload: upload, Data: pack.Bytes()}); err != nil {
		t.Fatal(err)
	}
	final := WorkflowRemoteObjectChunk{RepositoryID: remoteTestRepository, Upload: upload, Offset: int64(pack.Len()),
		Final: true, Size: int64(pack.Len()), SHA256: hex.EncodeToString(sum[:])}
	for try := range 2 {
		ack, err := app.WorkflowRemoteObjects(ctx, final)
		if err != nil || !ack.Imported || ack.Received != int64(pack.Len()) {
			t.Fatalf("final chunk try %d = %+v err=%v", try, ack, err)
		}
	}
}

// One caller's unfinished uploads are bounded: a chunk past the bound is
// refused before it is written.
func TestRemoteWorkflowUploadsAreBoundedPerCaller(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	identifiedProject(t, app, testutil.InitGitRepo(t))
	dir := app.workflowRemoteUploadDir("local")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A sparse stand-in for uploads already staged.
	staged, err := os.Create(filepath.Join(dir, uuid.NewString()+".pack"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(staged.Truncate(workflowRemoteCallerStagingBytes), staged.Close()); err != nil {
		t.Fatal(err)
	}
	_, err = app.WorkflowRemoteObjects(context.Background(), WorkflowRemoteObjectChunk{
		RepositoryID: remoteTestRepository, Upload: uuid.NewString(), Data: []byte("pack")})
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_upload_busy" {
		t.Fatalf("upload past the bound err = %v", err)
	}
}

// A project whose worktree setup runs commands needs terminal:operate from a
// caller, whatever the element itself needs.
func TestRemoteWorkflowSetupCommandsNeedTerminalOperate(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	project := identifiedProject(t, app, testutil.InitGitRepo(t))
	if _, _, err := app.store.UpdateProjectWorktreeSetup(project.ID, &worktreesetup.Config{Run: [][]string{{"true"}}}); err != nil {
		t.Fatal(err)
	}
	operate := pairSessionWithScopes(t, app, "thumb-operate", []identity.Scope{
		identity.ScopeThreadsRead, identity.ScopeThreadsOperate, identity.ScopeGitOperate,
	})
	reader := workflowhost.RemoteElement{Kind: workflowhost.RemoteElementPhase, Phase: def.Phase{
		ID: "build", Driver: def.DriverAgent, Provider: "claude", Model: "sonnet", Prompt: "p", Access: def.AccessReadOnly}}
	_, err := app.WorkflowRemoteDispatch(callFrom(operate.ID, false), remoteAuthorizationRequest(reader))
	wantScopeRefusal(t, err, transport.ScopeTerminalOperate)
}

// A stop that arrives while the destination is still preparing the worktree
// cancels the preparation, and the element never starts.
func TestRemoteWorkflowStopDuringSetupNeverStartsTheElement(t *testing.T) {
	t.Parallel()
	pair := newRemotePair(t)
	project, err := pair.destination.store.GetProjectByPath(pair.clone)
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Skipf("no fifo: %v", err)
	}
	if _, _, err := pair.destination.store.UpdateProjectWorktreeSetup(project.ID, &worktreesetup.Config{
		Run: [][]string{{"sh", "-c", "read line < \"$0\"", gate}},
	}); err != nil {
		t.Fatal(err)
	}
	item := pair.startRun(t)
	var receipt store.WorkflowRemoteReceipt
	waitfor.Until(t, "the destination to start the receipt", func() bool {
		active, err := pair.destination.store.ListActiveWorkflowRemoteReceipts()
		if err != nil || len(active) != 1 || active[0].State != store.WorkflowReceiptRunning {
			return false
		}
		receipt = active[0]
		return true
	})
	if err := pair.initiator.WorkflowPauseItem(context.Background(), item.ID); err != nil {
		t.Fatal(err)
	}
	// The stop answers once the start has given up.
	receiptKey := workflowRemoteReceiptKey(receipt.CallerDeviceID, receipt.DispatchID)
	var stopped store.WorkflowRemoteReceipt
	waitfor.Until(t, "the destination to record the stop and give up the start", func() bool {
		stopped, err = pair.destination.store.GetWorkflowRemoteReceipt(receipt.CallerDeviceID, receipt.DispatchID)
		return err == nil && stopped.State == store.WorkflowReceiptStopped && !pair.destination.workflowRemoteRunning(receiptKey)
	})
	if stopped.ThreadID != "" {
		t.Fatalf("the stopped element took a thread: %+v", stopped)
	}
	if _, err := os.Stat(filepath.Join(receipt.WorktreePath, "remote.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the element ran after its stop: %v", err)
	}
	// The collect follows the stop's answer, directly or through the
	// reconciler.
	runner := pair.initiator.workflowApplication().Runner()
	waitfor.Until(t, "the reconciler to collect the stopped receipt", func() bool {
		runner.ReconcileRemoteDispatches(context.Background())
		after, _ := pair.destination.store.GetWorkflowRemoteReceipt(receipt.CallerDeviceID, receipt.DispatchID)
		return after.Collected
	})
	if _, err := os.Stat(receipt.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stopped receipt's worktree remains: %v", err)
	}
}

// A stop that arrives while the receipt's worktree is still being checked
// out answers with no commit: the checkout's placeholder HEAD is not work the
// caller must fetch before it collects.
func TestRemoteWorkflowStopDuringTheCheckoutAnswersNoCommit(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	project := identifiedProject(t, app, repo)
	input, err := app.gitCore().HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	const dispatchID = "5c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"
	if _, _, err := app.store.AcceptWorkflowRemoteReceipt(store.WorkflowRemoteReceipt{
		CallerDeviceID: "local", DispatchID: dispatchID, RequestDigest: strings.Repeat("0", 64), ProjectID: project.ID, InputCommit: input,
	}); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(t.TempDir(), "receipt")
	if started, err := app.store.StartWorkflowRemoteReceipt("local", dispatchID, worktree, "ao/remote-checkout", nil); err != nil || !started {
		t.Fatalf("start = %v err=%v", started, err)
	}
	// What `git worktree add` leaves before its checkout: the worktree
	// registered with the null object id as its HEAD.
	testutil.RunGit(t, repo, "worktree", "add", "-q", "-b", "ao/remote-checkout", worktree, input)
	admin, _, err := app.gitCore().Execute(worktree, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(strings.TrimSpace(admin), "HEAD"), []byte(strings.Repeat("0", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	receiptKey := workflowRemoteReceiptKey("local", dispatchID)
	app.workflowRemote.mu.Lock()
	if app.workflowRemote.running == nil {
		app.workflowRemote.running = map[string]*workflowRemoteRun{}
	}
	run := &workflowRemoteRun{ctx: start, cancel: cancel, done: make(chan struct{})}
	app.workflowRemote.running[receiptKey] = run
	app.workflowRemote.mu.Unlock()
	// The start gives up once the stop cancels it, as runWorkflowRemoteReceipt does.
	go func() {
		<-start.Done()
		app.releaseWorkflowRemoteRun(receiptKey, run)
		close(run.done)
	}()
	stopped, err := app.WorkflowRemoteStop(context.Background(), dispatchID)
	if err != nil || stopped.State != store.WorkflowReceiptStopped || stopped.OutputCommit != "" {
		t.Fatalf("stop during the checkout = %+v err=%v, want stopped with no commit", stopped, err)
	}
	if start.Err() == nil {
		t.Fatal("the stop left the start running")
	}
}

// A phase attempt or unit try is placed by its own dispatch. One that ended
// without a dispatch ran here, whatever the definition now says; only work
// that has not ended follows the definition.
func TestWorkflowRunMapPlacesRecordedWorkByItsDispatch(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	const (
		declared = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"
		ranOn    = "7a2b3c4d-5e6f-4a1b-8c2d-3e4f5a6b7c8d"
	)
	for _, dispatch := range []store.WorkflowRemoteDispatch{
		{DispatchID: "d-phase", ItemID: "run", PhaseID: "build", Attempt: 2, ComputerID: ranOn},
		{DispatchID: "d-unit", ItemID: "run", PhaseID: "fan", Attempt: 1, UnitID: "alpha", UnitTry: 1, ComputerID: ranOn},
		{DispatchID: "d-unplaced", ItemID: "run", PhaseID: "later", Attempt: 1, ComputerID: ranOn},
	} {
		if _, err := app.store.CreateWorkflowRemoteDispatch(dispatch); err != nil {
			t.Fatal(err)
		}
	}
	tree := workflowRunTree{
		runs: []WorkflowRunMapRun{{ItemID: "run", Skeleton: []WorkflowRunMapSkeletonPhase{
			{ID: "build", Shape: string(def.ShapeSingle), Computer: declared},
			{ID: "fan", Shape: string(def.ShapeFanOut)},
			{ID: "later", Shape: string(def.ShapeSingle)},
		}}},
		phasesByItem: map[string][]WorkflowRunMapPhaseAttempt{"run": {
			{PhaseID: "build", Attempt: 1, Status: "done", EndedAt: 5},
			{PhaseID: "build", Attempt: 2, Status: "done", EndedAt: 9},
			{PhaseID: "build", Attempt: 3, Status: "running"},
			{PhaseID: "later", Attempt: 1, Status: "done", EndedAt: 9},
		}},
		unitsByItem: map[string][]WorkflowRunMapUnit{"run": {
			{PhaseID: "fan", Attempt: 1, UnitID: "alpha", UnitAttempt: 1, Status: "failed", EndedAt: 4},
			{PhaseID: "fan", Attempt: 1, UnitID: "alpha", UnitAttempt: 2, Status: "done", EndedAt: 8},
		}},
		fans: map[string]map[string]workflowFanPlacement{"run": {"fan": {units: map[string]string{"alpha": declared}}}},
	}
	if err := app.placeWorkflowRunMap(&tree); err != nil {
		t.Fatal(err)
	}
	attempts := tree.phasesByItem["run"]
	for index, want := range []string{"", ranOn, declared, ranOn} {
		if attempts[index].Computer != want {
			t.Errorf("attempt %s/%d computer = %q, want %q", attempts[index].PhaseID, attempts[index].Attempt, attempts[index].Computer, want)
		}
	}
	units := tree.unitsByItem["run"]
	for index, want := range []string{ranOn, ""} {
		if units[index].Computer != want {
			t.Errorf("unit try %d computer = %q, want %q", units[index].UnitAttempt, units[index].Computer, want)
		}
	}
}

// A destination that restarts answers a running receipt with the commit its
// worktree reached, so the caller keeps it before the checkout goes.
func TestRemoteWorkflowRestartAnswersWithTheCommitTheWorkLeft(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	project := identifiedProject(t, app, repo)
	input, err := app.gitCore().HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	const dispatchID = "2d0a9f8e-7d6c-4b5a-8f3e-1b0a9f8e7d6c"
	if _, _, err := app.store.AcceptWorkflowRemoteReceipt(store.WorkflowRemoteReceipt{
		CallerDeviceID: "local", DispatchID: dispatchID, RequestDigest: strings.Repeat("0", 64), ProjectID: project.ID, InputCommit: input,
	}); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(t.TempDir(), "receipt")
	if started, err := app.store.StartWorkflowRemoteReceipt("local", dispatchID, worktree, "ao/remote-restart", nil); err != nil || !started {
		t.Fatalf("start = %v err=%v", started, err)
	}
	if _, err := app.gitCore().CreateInertWorktreeAtCommit(context.Background(), repo, worktree, input, "ao/remote-restart"); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, worktree, "commit", "-q", "--allow-empty", "-m", "work before the restart")
	left, err := app.gitCore().HeadSHA(worktree)
	if err != nil {
		t.Fatal(err)
	}
	app.recoverWorkflowRemoteReceipts()
	receipt, err := app.store.GetWorkflowRemoteReceipt("local", dispatchID)
	if err != nil || receipt.State != store.WorkflowReceiptFinished || receipt.OutputCommit != left {
		t.Fatalf("receipt after the restart = %+v err=%v, want output %s", receipt, err, left)
	}
}

// Collect leaves the receipt's own branch when someone built on it, and a
// collected receipt has nothing left to download.
func TestRemoteWorkflowCollectKeepsABranchSomeoneBuiltOn(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	project := identifiedProject(t, app, repo)
	const dispatchID = "3e1b0a9f-8e7d-4c6b-9a5f-2c1b0a9f8e7d"
	receipt := finishedReceipt(t, app, "local", dispatchID, project, nil)
	testutil.RunGit(t, receipt.WorktreePath, "commit", "-q", "--allow-empty", "-m", "built on the receipt's branch")
	// The commit made it dirty by nothing; the worktree stays clean and goes.
	if _, err := app.WorkflowRemoteCollect(context.Background(), dispatchID); err != nil {
		t.Fatal(err)
	}
	if !gitBranches(t, app, repo)[receipt.Branch] {
		t.Fatalf("collect deleted %s, which someone built on", receipt.Branch)
	}
	_, err := app.WorkflowRemoteDownload(context.Background(), WorkflowRemoteDownloadRequest{DispatchID: dispatchID, Kind: workflowRemoteDownloadArtifact, Name: "report"})
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_not_finished" {
		t.Fatalf("download after collect err = %v", err)
	}
}

// A stopped command's last commit is final before the stopped answer reads
// it, can be downloaded, and is kept by the caller before the checkout goes.
func TestRemoteWorkflowStoppedCommandsCommitIsKept(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	pair := newRemotePairRunning(t, "#!/bin/sh\n"+
		"trap 'echo stopped > stopped.txt; git add stopped.txt; git -c user.name=Remote -c user.email=remote@example.invalid commit -q -m stopped; exit 0' TERM\n"+
		"touch '"+marker+"'\n"+
		"sleep 600 &\n"+
		"wait\n")
	item := pair.startRun(t)
	waitfor.Until(t, "the element's command to start", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
	active, err := pair.destination.store.ListActiveWorkflowRemoteReceipts()
	if err != nil || len(active) != 1 {
		t.Fatalf("active receipts = %+v err=%v", active, err)
	}
	receipt := active[0]
	if err := pair.initiator.WorkflowPauseItem(context.Background(), item.ID); err != nil {
		t.Fatal(err)
	}
	var stopped store.WorkflowRemoteReceipt
	waitfor.Until(t, "the destination to record the stop", func() bool {
		stopped, err = pair.destination.store.GetWorkflowRemoteReceipt(receipt.CallerDeviceID, receipt.DispatchID)
		return err == nil && stopped.State == store.WorkflowReceiptStopped
	})
	if stopped.OutputCommit == "" || stopped.OutputCommit == receipt.InputCommit {
		t.Fatalf("the stopped answer read the worktree before the command's last commit: %+v", stopped)
	}
	runner := pair.initiator.workflowApplication().Runner()
	waitfor.Until(t, "the reconciler to collect the stopped receipt", func() bool {
		runner.ReconcileRemoteDispatches(context.Background())
		after, _ := pair.destination.store.GetWorkflowRemoteReceipt(receipt.CallerDeviceID, receipt.DispatchID)
		return after.Collected
	})
	pinned, _, err := pair.initiator.gitCore().Execute(pair.source, "rev-parse", "--verify", "refs/ao/workflow-remote/"+receipt.DispatchID)
	if err != nil || strings.TrimSpace(pinned) != stopped.OutputCommit {
		t.Fatalf("the stopped command's commit is not kept here: %q err=%v", pinned, err)
	}
}

// An upload is admitted before any file is made: a new one must start at
// offset 0, and a caller has a bounded number of unfinished uploads.
func TestRemoteWorkflowUploadsAreAdmittedBeforeAFileIsMade(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	identifiedProject(t, app, testutil.InitGitRepo(t))
	ctx := context.Background()
	dir := app.workflowRemoteUploadDir("local")
	gap := uuid.NewString()
	_, err := app.WorkflowRemoteObjects(ctx, WorkflowRemoteObjectChunk{RepositoryID: remoteTestRepository, Upload: gap, Offset: 10, Data: []byte("x")})
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_upload_gap" {
		t.Fatalf("an upload starting past 0 err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, gap+".pack")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused upload made a file: %v", err)
	}
	var first string
	for index := range workflowRemoteCallerUploads {
		upload := uuid.NewString()
		if index == 0 {
			first = upload
		}
		if _, err := app.WorkflowRemoteObjects(ctx, WorkflowRemoteObjectChunk{RepositoryID: remoteTestRepository, Upload: upload, Data: []byte("x")}); err != nil {
			t.Fatal(err)
		}
	}
	_, err = app.WorkflowRemoteObjects(ctx, WorkflowRemoteObjectChunk{RepositoryID: remoteTestRepository, Upload: uuid.NewString(), Data: []byte("x")})
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_upload_busy" {
		t.Fatalf("an upload past the count err = %v", err)
	}
	if _, err := app.WorkflowRemoteObjects(ctx, WorkflowRemoteObjectChunk{RepositoryID: remoteTestRepository, Upload: first, Offset: 1, Data: []byte("y")}); err != nil {
		t.Fatalf("an upload already admitted was refused: %v", err)
	}
}

// A join's unit branches are made without running a hook.
func TestRemoteWorkflowJoinBranchesRunNoHook(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	head, err := app.gitCore().HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "reference-transaction")
	hooks := filepath.Dir(writeExecutable(t, "reference-transaction", "#!/bin/sh\ntouch '"+marker+"'\n"))
	testutil.RunGit(t, repo, "config", "core.hooksPath", hooks)
	element := workflowhost.RemoteElement{UnitBranches: []workflowhost.RemoteUnitBranch{{UnitID: "unit-a", Head: head}}}
	joins := []store.WorkflowRemoteJoinBranch{{Name: "ao/remote-join-unit-a", Head: head}}
	if _, err := app.workflowRemoteJoinBranches(context.Background(), repo, joins, element); err != nil {
		t.Fatal(err)
	}
	if !gitBranches(t, app, repo)["ao/remote-join-unit-a"] {
		t.Fatal("the join branch was not made")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("making a join branch ran a hook: %v", err)
	}
	testutil.RunGit(t, repo, "branch", "ao/ordinary", head)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the hook never runs, so the test proves nothing: %v", err)
	}
}

// A stop that arrives before its dispatch leaves a tombstone, and the
// dispatch arriving after it starts nothing.
func TestRemoteWorkflowStopBeforeDispatchStartsNothing(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	identifiedProject(t, app, repo)
	head, err := app.gitCore().HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	request := remoteAuthorizationRequest(workflowhost.RemoteElement{Kind: workflowhost.RemoteElementPhase, Phase: def.Phase{
		ID: "build", Driver: def.DriverTool, Check: "build", Access: def.AccessWrite}})
	request.InputCommit = head
	stopped, err := app.WorkflowRemoteStop(ctx, request.DispatchID)
	if err != nil || !stopped.Known || stopped.State != store.WorkflowReceiptStopped {
		t.Fatalf("stop before dispatch = %+v err=%v", stopped, err)
	}
	reply, err := app.WorkflowRemoteDispatch(ctx, request)
	if err != nil || reply.Receipt == nil || reply.Receipt.State != store.WorkflowReceiptStopped {
		t.Fatalf("dispatch after its stop = %+v err=%v", reply, err)
	}
	if app.workflowRemoteRunning(workflowRemoteReceiptKey("local", request.DispatchID)) {
		t.Fatal("the stopped dispatch started")
	}
	if active, err := app.store.ListActiveWorkflowRemoteReceipts(); err != nil || len(active) != 0 {
		t.Fatalf("active receipts = %+v err=%v", active, err)
	}
	if _, err := app.WorkflowRemoteCollect(ctx, request.DispatchID); err != nil {
		t.Fatalf("collecting a tombstone err = %v", err)
	}
}

// Two stops at once: the second waits for the first's wait on the command's
// exit, so neither answers before the command's last commit.
func TestRemoteWorkflowConcurrentStopsBothWaitForTheExit(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	pair := newRemotePairRunning(t, "#!/bin/sh\n"+
		"trap 'sleep 0.3; echo stopped > stopped.txt; git add stopped.txt; git -c user.name=Remote -c user.email=remote@example.invalid commit -q -m stopped; exit 0' TERM\n"+
		"touch '"+marker+"'\n"+
		"sleep 600 &\n"+
		"wait\n")
	pair.startRun(t)
	waitfor.Until(t, "the element's command to start", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
	active, err := pair.destination.store.ListActiveWorkflowRemoteReceipts()
	if err != nil || len(active) != 1 {
		t.Fatalf("active receipts = %+v err=%v", active, err)
	}
	dispatchID := active[0].DispatchID
	answers := make(chan workflowhost.RemoteReceipt, 2)
	failures := make(chan error, 2)
	for range 2 {
		go func() {
			receipt, err := pair.destination.WorkflowRemoteStop(context.Background(), dispatchID)
			answers <- receipt
			failures <- err
		}()
	}
	for range 2 {
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
		if answer := <-answers; answer.State != store.WorkflowReceiptStopped || answer.OutputCommit == "" || answer.OutputCommit == active[0].InputCommit {
			t.Fatalf("a stop answered before the command's last commit: %+v", answer)
		}
	}
}

// remoteStopAnswer is one WorkflowRemoteStop's result.
type remoteStopAnswer struct {
	receipt workflowhost.RemoteReceipt
	err     error
}

// heldRemoteStart holds a destination's start at one step until released and
// counts the stops that wait on it.
type heldRemoteStart struct {
	reached chan struct{}
	release chan struct{}
	waiting chan struct{}
	once    sync.Once
	// tombstone, when set before a stop is sent, runs where a stop that
	// found no receipt records its tombstone.
	tombstone func()
}

// holdRemoteStart holds app's next start at step. A test that fails while it
// holds releases it in cleanup, so the destination's shutdown can join it.
func holdRemoteStart(t *testing.T, app *App, step string) *heldRemoteStart {
	held := &heldRemoteStart{reached: make(chan struct{}), release: make(chan struct{}), waiting: make(chan struct{}, 4)}
	t.Cleanup(held.releaseStart)
	app.workflowRemote.hook = func(at string) {
		switch at {
		case step:
			close(held.reached)
			<-held.release
		case "stop":
			held.waiting <- struct{}{}
		case "tombstone":
			if held.tombstone != nil {
				held.tombstone()
			}
		}
	}
	return held
}

// awaitStopWaiting returns once one more stop waits on the held start.
func (held *heldRemoteStart) awaitStopWaiting(t *testing.T) {
	t.Helper()
	select {
	case <-held.waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("no stop waited on the held start")
	}
}

func awaitStopAnswer(t *testing.T, answers <-chan remoteStopAnswer) remoteStopAnswer {
	t.Helper()
	select {
	case answer := <-answers:
		return answer
	case <-time.After(20 * time.Second):
		t.Fatal("a stop never answered")
		return remoteStopAnswer{}
	}
}

func sendRemoteStop(ctx context.Context, app *App, dispatchID string) chan remoteStopAnswer {
	answer := make(chan remoteStopAnswer, 1)
	go func() {
		receipt, err := app.WorkflowRemoteStop(ctx, dispatchID)
		answer <- remoteStopAnswer{receipt: receipt, err: err}
	}()
	return answer
}

// newHeldRemoteDispatch is an app hosting remote work, a dispatch request for
// one of its projects, and a hold on the dispatch's start at setup.
func newHeldRemoteDispatch(t *testing.T) (*App, workflowhost.RemoteDispatchRequest, *heldRemoteStart) {
	t.Helper()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	identifiedProject(t, app, repo)
	head, err := app.gitCore().HeadSHA(repo)
	if err != nil {
		t.Fatal(err)
	}
	startWorkflowEngineForTest(t, app, t.TempDir())
	t.Cleanup(app.stopWorkflowRemoteHosting)
	held := holdRemoteStart(t, app, "setup")
	request := remoteAuthorizationRequest(workflowhost.RemoteElement{Kind: workflowhost.RemoteElementPhase, Phase: def.Phase{
		ID: "build", Driver: def.DriverTool, Check: "build", Access: def.AccessWrite}})
	request.InputCommit = head
	return app, request, held
}

func (held *heldRemoteStart) releaseStart() { held.once.Do(func() { close(held.release) }) }

func (held *heldRemoteStart) awaitReached(t *testing.T) {
	t.Helper()
	select {
	case <-held.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the start never reached its held step")
	}
}

// stopWhileHeld sends count stops for the held receipt and returns their
// answers once each stop is waiting on the held start; a stop that answers
// while the start is held fails the test.
func (held *heldRemoteStart) stopWhileHeld(t *testing.T, app *App, dispatchID string, count int) chan remoteStopAnswer {
	t.Helper()
	answers := make(chan remoteStopAnswer, count)
	for range count {
		go func() { answers <- awaitStopAnswer(t, sendRemoteStop(context.Background(), app, dispatchID)) }()
	}
	for range count {
		select {
		case <-held.waiting:
		case answer := <-answers:
			t.Fatalf("a stop answered while its start was still running: %+v err=%v", answer.receipt, answer.err)
		case <-time.After(10 * time.Second):
			t.Fatal("a stop neither waited nor answered")
		}
	}
	held.releaseStart()
	return answers
}

// Two stops that arrive after StartHosted spawned the command but before the
// start recorded it wait for the start to stop the command and for its exit,
// so neither answers before the command's last commit.
func TestRemoteWorkflowStopsDuringTheStartWaitForTheExit(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	pair := newRemotePairRunning(t, "#!/bin/sh\n"+
		"trap 'echo stopped > stopped.txt; git add stopped.txt; git -c user.name=Remote -c user.email=remote@example.invalid commit -q -m stopped; exit 0' TERM\n"+
		"touch '"+marker+"'\n"+
		"sleep 600 &\n"+
		"wait\n")
	held := holdRemoteStart(t, pair.destination, "started")
	pair.startRun(t)
	held.awaitReached(t)
	waitUntil(t, 10*time.Second, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
	active, err := pair.destination.store.ListActiveWorkflowRemoteReceipts()
	if err != nil || len(active) != 1 {
		t.Fatalf("active receipts = %+v err=%v", active, err)
	}
	answers := held.stopWhileHeld(t, pair.destination, active[0].DispatchID, 2)
	for range 2 {
		answer := awaitStopAnswer(t, answers)
		if answer.err != nil {
			t.Fatal(answer.err)
		}
		if answer.receipt.State != store.WorkflowReceiptStopped || answer.receipt.OutputCommit == "" || answer.receipt.OutputCommit == active[0].InputCommit {
			t.Fatalf("a stop answered before the command's last commit: %+v", answer.receipt)
		}
	}
	if _, err := pair.destination.WorkflowRemoteCollect(context.Background(), active[0].DispatchID); err != nil {
		t.Fatalf("collect right after the stop's answer err = %v", err)
	}
}

// A stop that arrives while the start sets up the worktree waits for the
// start to give up: it answers stopped, not with a failure its cancel caused,
// the receipt collects at once, and the command never runs.
func TestRemoteWorkflowStopDuringSetupWaitsForTheStart(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	pair := newRemotePairRunning(t, "#!/bin/sh\ntouch '"+marker+"'\n")
	held := holdRemoteStart(t, pair.destination, "setup")
	pair.startRun(t)
	held.awaitReached(t)
	active, err := pair.destination.store.ListActiveWorkflowRemoteReceipts()
	if err != nil || len(active) != 1 {
		t.Fatalf("active receipts = %+v err=%v", active, err)
	}
	answer := awaitStopAnswer(t, held.stopWhileHeld(t, pair.destination, active[0].DispatchID, 1))
	if answer.err != nil || answer.receipt.State != store.WorkflowReceiptStopped || answer.receipt.OutputCommit != "" {
		t.Fatalf("stop during setup = %+v err=%v", answer.receipt, answer.err)
	}
	if _, err := pair.destination.WorkflowRemoteCollect(context.Background(), active[0].DispatchID); err != nil {
		t.Fatalf("collect right after the stop's answer err = %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stopped element ran: %v", err)
	}
}

// A stop whose wait expired fails, as does the stop that waited on it, and
// the receipt stays unfinished; a later stop waits again and answers stopped.
func TestRemoteWorkflowStopRetriedAfterAnExpiredWaitWaitsAgain(t *testing.T) {
	t.Parallel()
	app, request, held := newHeldRemoteDispatch(t)
	if _, err := app.WorkflowRemoteDispatch(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	held.awaitReached(t)
	expiring, expire := context.WithCancel(context.Background())
	defer expire()
	first := sendRemoteStop(expiring, app, request.DispatchID)
	held.awaitStopWaiting(t)
	overlapping := sendRemoteStop(context.Background(), app, request.DispatchID)
	held.awaitStopWaiting(t)
	expire()
	for _, answers := range []chan remoteStopAnswer{first, overlapping} {
		if answer := awaitStopAnswer(t, answers); answer.err == nil {
			t.Fatalf("a stop answered though the wait it shared expired: %+v", answer.receipt)
		}
	}
	if receipt, err := app.store.GetWorkflowRemoteReceipt("local", request.DispatchID); err != nil || receipt.Terminal() {
		t.Fatalf("receipt after the expired stops = %+v err=%v", receipt, err)
	}
	answer := awaitStopAnswer(t, held.stopWhileHeld(t, app, request.DispatchID, 1))
	if answer.err != nil || answer.receipt.State != store.WorkflowReceiptStopped {
		t.Fatalf("retried stop = %+v err=%v", answer.receipt, answer.err)
	}
	if _, err := app.WorkflowRemoteCollect(context.Background(), request.DispatchID); err != nil {
		t.Fatalf("collect right after the stop's answer err = %v", err)
	}
}

// A dispatch accepted after its stop found no receipt, and before the stop
// recorded its tombstone, is stopped by that stop rather than answered as
// still running.
func TestRemoteWorkflowStopRacingItsDispatchStopsIt(t *testing.T) {
	t.Parallel()
	app, request, held := newHeldRemoteDispatch(t)
	dispatched := make(chan error, 1)
	held.tombstone = func() {
		_, err := app.WorkflowRemoteDispatch(context.Background(), request)
		// The stop goes on only once the start holds at setup. A stop that
		// went on earlier could mark the receipt before the start records
		// it, and that start would run nothing and leave no start to wait on.
		if err == nil {
			select {
			case <-held.reached:
			case <-time.After(10 * time.Second):
				err = errors.New("the dispatched start never reached its held setup")
			}
		}
		dispatched <- err
	}
	answer := awaitStopAnswer(t, held.stopWhileHeld(t, app, request.DispatchID, 1))
	select {
	case err := <-dispatched:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("the dispatch never ran between the stop's lookup and its tombstone")
	}
	if answer.err != nil || answer.receipt.State != store.WorkflowReceiptStopped {
		t.Fatalf("stop racing its dispatch = %+v err=%v", answer.receipt, answer.err)
	}
	if app.workflowRemoteRunning(workflowRemoteReceiptKey("local", request.DispatchID)) {
		t.Fatal("the stopped dispatch is still running")
	}
	if _, err := app.WorkflowRemoteCollect(context.Background(), request.DispatchID); err != nil {
		t.Fatalf("collect right after the stop's answer err = %v", err)
	}
}

// Collect checks and removes a hosted worktree without running the
// repository's fsmonitor.
func TestRemoteWorkflowCollectRunsNoFsmonitor(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	repo := testutil.InitGitRepo(t)
	project := identifiedProject(t, app, repo)
	const dispatchID = "4f2c1b0a-9f8e-4d7c-8b6a-3d2c1b0a9f8e"
	receipt := finishedReceipt(t, app, "local", dispatchID, project, nil)
	marker := filepath.Join(t.TempDir(), "fsmonitor")
	fsmonitor := writeExecutable(t, "fsmonitor", "#!/bin/sh\ntouch '"+marker+"'\n")
	testutil.RunGit(t, repo, "config", "core.fsmonitor", fsmonitor)
	if _, err := app.WorkflowRemoteCollect(context.Background(), dispatchID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(receipt.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the worktree remains: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("collect ran the fsmonitor: %v", err)
	}
	testutil.RunGit(t, repo, "status", "--porcelain")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the fsmonitor never runs, so the test proves nothing: %v", err)
	}
}
