package workflowhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflow/memory"
	workflowrunner "agent-overflow/internal/workflow/runner"
)

const (
	testDestination  = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"
	testRepositoryID = "github:github.com:4242"
)

// fakeDestination is a paired computer: a real clone of the source repository
// that only has what was pushed to it, and receipts keyed by dispatch ID.
type fakeDestination struct {
	collectResult RemoteCollectResult
	t             *testing.T
	core          *gitops.Core
	repo          string

	mu        sync.Mutex
	receipts  map[string]*RemoteReceipt
	requests  map[string]RemoteDispatchRequest
	dispatchN int
	statusN   int
	stops     []string
	collected []string
	pushes    int
	// offline answers every call as not sent.
	offline bool
	// silent answers Status as unanswered without touching anything.
	silent bool
	// unsupported answers as a computer without the RPC.
	unsupported bool
	// refuse answers a dispatch with this refusal.
	refuse *RemoteCallError
	// loseNextReply accepts the next dispatch and loses its reply.
	loseNextReply bool
	// loseReplies accepts dispatches and loses this many replies.
	loseReplies int
	// hang holds every status read open until its caller gives up.
	hang bool
	// collectOffline answers a collect as not sent.
	collectOffline bool
	// stopRefuse answers a stop with this refusal.
	stopRefuse *RemoteCallError
	// stopUsage is the spend a stop's answer reports.
	stopUsage []RemoteUsage
	// rendered reports that each accepted element's prompt reached a provider.
	rendered bool
	// offlineAfterLoss goes offline once it has lost a reply.
	offlineAfterLoss bool
	// holdDispatch, when set, holds a dispatch call open, after signalling
	// dispatching, until its caller gives up.
	holdDispatch bool
	dispatching  chan struct{}
	// holdFetches holds this many object fetches open, after signalling
	// fetching, until their caller gives up.
	holdFetches int
	fetching    chan struct{}
	// collectRefuse answers a collect with this refusal.
	collectRefuse *RemoteCallError
	// events records the calls in the order they answered.
	events    []string
	artifacts map[string][]byte
}

func newFakeDestination(t *testing.T, source string) *fakeDestination {
	t.Helper()
	repo := t.TempDir()
	testutil.RunGit(t, repo, "clone", "--no-checkout", "-q", source, ".")
	testutil.RunGit(t, repo, "config", "user.name", "Destination")
	testutil.RunGit(t, repo, "config", "user.email", "destination@example.invalid")
	return &fakeDestination{t: t, core: gitops.NewCore(), repo: repo,
		receipts: map[string]*RemoteReceipt{}, requests: map[string]RemoteDispatchRequest{}, artifacts: map[string][]byte{}}
}

func (d *fakeDestination) LocalComputerID() string { return "11111111-2222-4333-8444-555555555555" }
func (d *fakeDestination) ComputerName(id string) string {
	if id == testDestination {
		return "GPU box"
	}
	return id
}
func (d *fakeDestination) RepositoryID(context.Context, string) (string, error) {
	return testRepositoryID, nil
}

func (d *fakeDestination) unreachable() error {
	if d.unsupported {
		return &RemoteCallError{Kind: RemoteUnsupported, Message: "update this computer"}
	}
	if d.offline {
		return &RemoteCallError{Kind: RemoteNotSent, Message: "GPU box is offline"}
	}
	return nil
}

func (d *fakeDestination) Dispatch(ctx context.Context, computerID string, request RemoteDispatchRequest) (RemoteDispatchReply, error) {
	d.mu.Lock()
	hold := d.holdDispatch
	d.mu.Unlock()
	if hold {
		d.dispatching <- struct{}{}
		<-ctx.Done()
		d.mu.Lock()
		d.events = append(d.events, "dispatch ended")
		d.mu.Unlock()
		return RemoteDispatchReply{}, &RemoteCallError{Kind: RemoteUnanswered, Message: "the call was cancelled", Err: ctx.Err()}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dispatchN++
	if err := d.unreachable(); err != nil {
		return RemoteDispatchReply{}, err
	}
	if d.refuse != nil {
		return RemoteDispatchReply{}, d.refuse
	}
	if existing, ok := d.receipts[request.DispatchID]; ok {
		previous, _ := RemoteRequestDigest(d.requests[request.DispatchID])
		current, _ := RemoteRequestDigest(request)
		if previous != current {
			return RemoteDispatchReply{}, &RemoteCallError{Kind: RemoteRefused, Message: "conflict"}
		}
		if d.loseReplies > 0 {
			d.loseReplies--
			return RemoteDispatchReply{}, &RemoteCallError{Kind: RemoteUnanswered, Message: "the connection closed"}
		}
		copy := *existing
		return RemoteDispatchReply{Receipt: &copy}, nil
	}
	if exists, err := d.core.CommitExists(ctx, d.repo, request.InputCommit); err != nil || !exists {
		haves, _ := d.core.TransferHaves(ctx, d.repo)
		return RemoteDispatchReply{NeedObjects: &RemoteNeedObjects{Haves: haves}}, nil
	}
	receipt := &RemoteReceipt{DispatchID: request.DispatchID, Known: true, State: RemoteReceiptRunning,
		ThreadID: "remote-thread-" + request.DispatchID[:8], FeedbackRendered: d.rendered}
	d.receipts[request.DispatchID] = receipt
	d.requests[request.DispatchID] = request
	if d.loseReplies > 0 {
		d.loseReplies--
		d.offline = d.offline || d.offlineAfterLoss
		return RemoteDispatchReply{}, &RemoteCallError{Kind: RemoteUnanswered, Message: "the connection closed"}
	}
	if d.loseNextReply {
		d.loseNextReply = false
		return RemoteDispatchReply{}, &RemoteCallError{Kind: RemoteUnanswered, Message: "the connection closed"}
	}
	copy := *receipt
	return RemoteDispatchReply{Receipt: &copy}, nil
}

func (d *fakeDestination) Status(ctx context.Context, _ string, dispatchID string) (RemoteReceipt, error) {
	d.mu.Lock()
	hang := d.hang
	d.mu.Unlock()
	if hang {
		<-ctx.Done()
		return RemoteReceipt{}, &RemoteCallError{Kind: RemoteUnanswered, Message: "no answer", Err: ctx.Err()}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.statusN++
	if err := d.unreachable(); err != nil {
		return RemoteReceipt{}, err
	}
	if d.silent {
		return RemoteReceipt{}, &RemoteCallError{Kind: RemoteUnanswered, Message: "no answer"}
	}
	receipt, ok := d.receipts[dispatchID]
	if !ok {
		return RemoteReceipt{DispatchID: dispatchID}, nil
	}
	return *receipt, nil
}

func (d *fakeDestination) Stop(_ context.Context, _ string, dispatchID string) (RemoteReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return RemoteReceipt{}, err
	}
	if d.stopRefuse != nil {
		return RemoteReceipt{}, d.stopRefuse
	}
	d.stops = append(d.stops, dispatchID)
	d.events = append(d.events, "stop")
	receipt, ok := d.receipts[dispatchID]
	if !ok {
		return RemoteReceipt{DispatchID: dispatchID}, nil
	}
	if !receipt.Terminal() {
		receipt.State = RemoteReceiptStopped
		receipt.Usage = d.stopUsage
	}
	return *receipt, nil
}

func (d *fakeDestination) Collect(_ context.Context, _ string, dispatchID string) (RemoteCollectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return RemoteCollectResult{}, err
	}
	if d.collectOffline {
		return RemoteCollectResult{}, &RemoteCallError{Kind: RemoteNotSent, Message: "GPU box is offline"}
	}
	if d.collectRefuse != nil {
		return RemoteCollectResult{}, d.collectRefuse
	}
	d.collected = append(d.collected, dispatchID)
	return d.collectResult, nil
}

func (d *fakeDestination) SendObjects(ctx context.Context, _ string, repositoryID string, pack io.Reader) error {
	if repositoryID != testRepositoryID {
		return &RemoteCallError{Kind: RemoteRefused, Message: "no checkout with that repository"}
	}
	d.mu.Lock()
	d.pushes++
	d.mu.Unlock()
	return d.core.ImportTransferObjects(ctx, d.repo, pack)
}

func (d *fakeDestination) FetchObjects(ctx context.Context, _ string, dispatchID string, haves []string, into io.Writer) error {
	d.mu.Lock()
	hold := d.holdFetches > 0
	if hold {
		d.holdFetches--
	}
	d.mu.Unlock()
	if hold {
		d.fetching <- struct{}{}
		<-ctx.Done()
		return &RemoteCallError{Kind: RemoteUnanswered, Message: "the fetch was cancelled", Err: ctx.Err()}
	}
	d.mu.Lock()
	receipt := d.receipts[dispatchID]
	d.mu.Unlock()
	if receipt == nil || receipt.OutputCommit == "" {
		return &RemoteCallError{Kind: RemoteRefused, Message: "no output"}
	}
	return d.core.WriteTransferObjects(ctx, d.repo, receipt.OutputCommit, nil, haves, into)
}

func (d *fakeDestination) FetchArtifact(_ context.Context, _ string, dispatchID, name string, into io.Writer) (RemoteArtifact, error) {
	d.mu.Lock()
	body := d.artifacts[name]
	d.mu.Unlock()
	_, err := into.Write(body)
	sum := sha256.Sum256(body)
	return RemoteArtifact{Name: name, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}, err
}

// finish runs the dispatched element on the destination: it commits on top of
// the exact input commit and records a done envelope.
func (d *fakeDestination) finish(dispatchID string, envelope string, commit bool) string {
	d.t.Helper()
	return d.finishAs(dispatchID, engine.OutcomeDone, envelope, commit)
}

// finishAs is finish with the outcome kind the element ended with.
func (d *fakeDestination) finishAs(dispatchID string, kind engine.OutcomeKind, envelope string, commit bool) string {
	d.t.Helper()
	d.mu.Lock()
	request := d.requests[dispatchID]
	d.mu.Unlock()
	output := ""
	if commit {
		work := filepath.Join(d.t.TempDir(), "work")
		testutil.RunGit(d.t, d.repo, "worktree", "add", "-q", "--detach", work, request.InputCommit)
		if err := os.WriteFile(filepath.Join(work, "remote.txt"), []byte("made on GPU box\n"), 0o600); err != nil {
			d.t.Fatal(err)
		}
		testutil.RunGit(d.t, work, "add", "remote.txt")
		testutil.RunGit(d.t, work, "commit", "-q", "-m", "remote work")
		var err error
		if output, err = d.core.HeadSHA(work); err != nil {
			d.t.Fatal(err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	receipt := d.receipts[dispatchID]
	receipt.State = RemoteReceiptFinished
	receipt.Outcome = &RemoteOutcome{Kind: kind, Envelope: json.RawMessage(envelope)}
	receipt.Narrative = "Narrative written on GPU box."
	receipt.OutputCommit = output
	receipt.Usage = []RemoteUsage{{Day: 1_800_000_000_000, Model: "sonnet", CostSource: "wire", InputTokens: 120, OutputTokens: 30, CostUSD: 0.25}}
	for name, body := range d.artifacts {
		sum := sha256.Sum256(body)
		receipt.Artifacts = append(receipt.Artifacts, RemoteArtifact{Name: name, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])})
	}
	return output
}

func (d *fakeDestination) onlyDispatchID(t *testing.T) string {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.receipts) != 1 {
		t.Fatalf("destination holds %d receipts, want 1", len(d.receipts))
	}
	for id := range d.receipts {
		return id
	}
	return ""
}

type remoteFixture struct {
	runner      *Runner
	store       *store.Store
	host        *fakeHost
	destination *fakeDestination
	repo        string
	workspace   string
	item        store.WorkItem
	project     store.Project
	outcomes    chan engine.Outcome
	memory      [][]memory.Draft
}

func newRemoteFixture(t *testing.T) *remoteFixture {
	t.Helper()
	dataStore := newTestStore(t)
	repo := testutil.InitGitRepo(t)
	project := testutil.EnsureProject(t, dataStore, repo)
	fixture := &remoteFixture{store: dataStore, repo: repo, project: project, outcomes: make(chan engine.Outcome, 4)}
	fixture.host = &fakeHost{configDir: t.TempDir(), recordMemory: func(_ engine.RunKey, drafts []memory.Draft) {
		fixture.memory = append(fixture.memory, drafts)
	}, promptAncestry: func(string, def.Workflow) workflowrunner.PromptContext {
		return workflowrunner.PromptContext{Memory: "<campaign-memory>notes</campaign-memory>"}
	}}
	core := fixture.host.GitCore()
	branch := "ao/wf-remote-item"
	fixture.workspace = filepath.Join(t.TempDir(), "item")
	if err := core.CreateWorktreeFromBranch(repo, fixture.workspace, "main", branch); err != nil {
		t.Fatal(err)
	}
	fixture.item = store.WorkItem{
		ID: "remote-item", ProjectID: project.ID, Goal: "remote", WorkflowID: "wf", WorkflowScope: "shared",
		State: string(engine.StateRunning), Source: "manual", CreatedAt: 1,
		WorktreePath: fixture.workspace, Branch: branch, BaseBranch: "main",
	}
	if err := dataStore.CreateWorkItem(fixture.item); err != nil {
		t.Fatal(err)
	}
	fixture.destination = newFakeDestination(t, repo)
	fixture.runner = newTestRunner(t, fixture.host, dataStore, nil)
	fixture.runner.SetRemotePeer(fixture.destination, RemoteTiming{
		Poll: 5 * time.Millisecond, PollMax: 20 * time.Millisecond, Silence: 150 * time.Millisecond,
		RetryDelay: time.Millisecond, ReconcileGap: 10 * time.Millisecond,
	})
	return fixture
}

// commitLocally makes an unpublished commit in the run's workspace.
func (f *remoteFixture) commitLocally(t *testing.T) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.workspace, "local.txt"), []byte("only here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, f.workspace, "add", "local.txt")
	testutil.RunGit(t, f.workspace, "commit", "-q", "-m", "unpublished")
	head, err := f.host.GitCore().HeadSHA(f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func remotePhase() def.Phase {
	return def.Phase{
		ID: "build", Driver: def.DriverAgent, Provider: "claude", Model: "sonnet", Prompt: "build it",
		Access: def.AccessWrite, Computer: testDestination,
		Outputs: map[string]def.Variable{"report": {Schema: def.JSONSchema{Type: "string"}}},
		Gate:    def.Gate{Routes: []def.Route{{To: "done"}}},
	}
}

func (f *remoteFixture) request(attempt int, recovery bool) engine.RunRequest {
	phase := remotePhase()
	return engine.RunRequest{
		Key:  engine.RunKey{ItemID: f.item.ID, PhaseID: phase.ID, Attempt: attempt},
		Item: f.item, WorkspaceNeed: def.WorkspaceWorktree, Phase: phase,
		Workflow: def.Workflow{ID: "wf", Phases: []def.Phase{phase},
			Outputs: map[string]def.WorkflowOutput{"report-file": {From: "build.report", Artifact: true}}},
		Vars: map[string]any{"goal": "remote"}, Launch: engine.FreshTurn(),
		Computer: testDestination, Recovery: recovery,
	}
}

func (f *remoteFixture) start(t *testing.T, request engine.RunRequest) error {
	t.Helper()
	return f.runner.Start(context.Background(), request, func() {}, func(outcome engine.Outcome) { f.outcomes <- outcome })
}

func (f *remoteFixture) outcome(t *testing.T) engine.Outcome {
	t.Helper()
	select {
	case outcome := <-f.outcomes:
		return outcome
	case <-time.After(10 * time.Second):
		t.Fatal("no outcome")
		return engine.Outcome{}
	}
}

func (f *remoteFixture) noOutcome(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case outcome := <-f.outcomes:
		t.Fatalf("unexpected outcome %+v", outcome)
	case <-time.After(wait):
	}
}

const doneWithMemory = `{"status":"done","outputs":{"report":"report.md"},"question":null,"reason":null,"narrative":"authored on GPU box","memory":[{"kind":"learning","text":"the GPU box needs warm caches","files":[]}]}`

// TestRemotePhaseRunsAtTheUnpublishedCommitAndItsOutputIsAdopted is the core
// vertical slice: a commit that exists only here crosses to the destination,
// the element runs there at exactly that commit, and the destination's commit
// comes back and is adopted into the run's workspace.
func TestRemotePhaseRunsAtTheUnpublishedCommitAndItsOutputIsAdopted(t *testing.T) {
	f := newRemoteFixture(t)
	input := f.commitLocally(t)
	f.destination.artifacts["report-file"] = []byte("# report\n")
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	if f.destination.pushes != 1 {
		t.Fatalf("pushes = %d, want the one the missing input needed", f.destination.pushes)
	}
	sent := f.destination.requests[dispatchID]
	if sent.InputCommit != input || sent.RepositoryID != testRepositoryID {
		t.Fatalf("dispatched input %s of %s, want %s", sent.InputCommit, sent.RepositoryID, input)
	}
	if sent.Element.Memory == "" || sent.Element.Phase.Prompt != "build it" || sent.Element.Vars["goal"] != "remote" {
		t.Fatalf("dispatched element = %+v", sent.Element)
	}
	if encoded, _ := json.Marshal(sent); bytes.Contains(encoded, []byte(f.workspace)) || bytes.Contains(encoded, []byte(f.repo)) {
		t.Fatalf("a local path crossed the wire: %s", encoded)
	}
	row, err := f.store.GetWorkflowRemoteDispatch(dispatchID)
	if err != nil || row.State != store.WorkflowDispatchAccepted || row.RemoteThreadID == "" {
		t.Fatalf("dispatch row = %+v err=%v", row, err)
	}

	output := f.destination.finish(dispatchID, doneWithMemory, true)
	outcome := f.outcome(t)
	if outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v", outcome)
	}
	if bytes.Contains(outcome.Envelope, []byte("narrative")) || bytes.Contains(outcome.Envelope, []byte("memory")) {
		t.Fatalf("prose reached the engine: %s", outcome.Envelope)
	}
	if head, _ := f.host.GitCore().HeadSHA(f.workspace); head != output {
		t.Fatalf("workspace HEAD = %s, want the adopted %s", head, output)
	}
	if _, err := os.Stat(filepath.Join(f.workspace, "remote.txt")); err != nil {
		t.Fatal("the remote commit's file is not in the workspace")
	}
	if len(f.memory) != 1 || len(f.memory[0]) != 1 {
		t.Fatalf("memory recorded = %+v", f.memory)
	}
	narrative, err := workflowrunner.NarrativePath(f.runner.dataRoot, f.item.ID, "build", 1)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(narrative); !strings.Contains(string(body), "Narrative written on GPU box") {
		t.Fatalf("narrative = %q", body)
	}
	if artifacts, err := ListArtifacts(f.runner.dataRoot, f.item.ID); err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts = %+v err=%v", artifacts, err)
	}
	waitfor.Until(t, "the dispatch settled and its receipt collected", func() bool {
		row, _ := f.store.GetWorkflowRemoteDispatch(dispatchID)
		f.destination.mu.Lock()
		defer f.destination.mu.Unlock()
		return row.State == store.WorkflowDispatchSettled && len(f.destination.collected) == 1
	})
	// An adopted commit is on the run branch; the collect pins nothing more.
	if refs, _, err := f.host.GitCore().Execute(f.repo, "for-each-ref", "refs/ao/workflow-remote/"); err != nil || strings.TrimSpace(refs) != "" {
		t.Fatalf("handoff refs left after an adopted run: %q err=%v", refs, err)
	}
	// What the element spent there counts against the run here, once.
	usage, err := f.store.QueryWorkItemUsage(f.item.ID)
	if err != nil || usage.InputTokens != 120 || usage.OutputTokens != 30 {
		t.Fatalf("run usage = %+v err=%v", usage, err)
	}
}

func TestRemoteDispatchLostReplyIsReconciledNotRepeated(t *testing.T) {
	f := newRemoteFixture(t)
	f.destination.loseNextReply = true
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	f.destination.finish(dispatchID, `{"status":"done","outputs":{"report":"r"},"question":null,"reason":null}`, false)
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestRemoteUnreachableBeforeContactParksTypedAndSendsNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeDestination)
		want  string
	}{
		{"offline", func(d *fakeDestination) { d.offline = true }, "is offline"},
		{"not paired", func(d *fakeDestination) {
			d.refuse = &RemoteCallError{Kind: RemoteNotPaired, Code: "remote_not_paired", Message: "This computer is no longer paired."}
		}, "is not paired with this computer"},
		{"older computer", func(d *fakeDestination) { d.unsupported = true }, "update Agent Overflow on GPU box"},
		{"read-only pairing", func(d *fakeDestination) {
			d.refuse = &RemoteCallError{Kind: RemoteRefused, Code: "workflow_remote_forbidden",
				Message: "this pairing may only read; allow workflows from it on GPU box"}
		}, "may only read"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newRemoteFixture(t)
			test.setup(f.destination)
			err := f.start(t, f.request(1, false))
			if !errors.Is(err, engine.ErrComputerUnavailable) || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "GPU box") {
				t.Fatalf("start err = %v", err)
			}
			dispatches, err := f.store.ListWorkflowRemoteDispatches(f.item.ID)
			if err != nil || len(dispatches) != 1 || dispatches[0].State != store.WorkflowDispatchAbandoned {
				t.Fatalf("dispatches = %+v err=%v", dispatches, err)
			}
			if len(f.destination.receipts) != 0 {
				t.Fatal("the destination accepted work it refused")
			}
		})
	}
}

// After acceptance a silent computer's outcome is unknown. The dispatch stays
// accepted, and the resume that continues the attempt reconciles with that
// same dispatch instead of sending the work a second time.
func TestRemoteSilenceAfterAcceptanceIsReconciledOnResume(t *testing.T) {
	f := newRemoteFixture(t)
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	f.destination.mu.Lock()
	f.destination.silent = true
	f.destination.mu.Unlock()
	outcome := f.outcome(t)
	if outcome.Kind != engine.OutcomeComputerUnavailable || !strings.Contains(outcome.Detail, "whether it finished is unknown") {
		t.Fatalf("outcome = %+v", outcome)
	}
	if row, _ := f.store.GetWorkflowRemoteDispatch(dispatchID); row.State != store.WorkflowDispatchAccepted {
		t.Fatalf("the unknown dispatch was closed: %+v", row)
	}
	// The work finished while this computer could not hear about it.
	f.destination.mu.Lock()
	f.destination.silent = false
	f.destination.mu.Unlock()
	output := f.destination.finish(dispatchID, `{"status":"done","outputs":{"report":"r"},"question":null,"reason":null}`, true)
	before := f.destination.dispatchN
	if err := f.start(t, f.request(2, true)); err != nil {
		t.Fatal(err)
	}
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("resumed outcome = %+v", outcome)
	}
	if f.destination.dispatchN != before {
		t.Fatal("the resume sent the work again instead of reconciling")
	}
	row, _ := f.store.GetWorkflowRemoteDispatch(dispatchID)
	if row.Attempt != 2 {
		t.Fatalf("dispatch serves attempt %d, want the resumed 2", row.Attempt)
	}
	if head, _ := f.host.GitCore().HeadSHA(f.workspace); head != output {
		t.Fatalf("workspace HEAD = %s, want %s", head, output)
	}
}

// A fresh entry (not a recovery) does not adopt a live dispatch: it stops it
// and sends its own.
func TestRemoteFreshEntryStopsTheLiveDispatchItSupersedes(t *testing.T) {
	f := newRemoteFixture(t)
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	first := f.destination.onlyDispatchID(t)
	if _, err := f.runner.Stop(context.Background(), f.request(1, false).Key); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the destination received the stop", func() bool {
		f.destination.mu.Lock()
		defer f.destination.mu.Unlock()
		return len(f.destination.stops) == 1
	})
	if err := f.start(t, f.request(2, false)); err != nil {
		t.Fatal(err)
	}
	f.destination.mu.Lock()
	count := len(f.destination.receipts)
	f.destination.mu.Unlock()
	if count != 2 {
		t.Fatalf("receipts = %d, want a second dispatch", count)
	}
	// The stopped dispatch's late finish settles nothing.
	f.destination.finish(first, `{"status":"done","outputs":{"report":"stale"},"question":null,"reason":null}`, false)
	f.noOutcome(t, 100*time.Millisecond)
}

// A stop made while the computer is unreachable is owed, and the reconciler
// delivers it once the computer answers again.
func TestRemoteStopWhileDisconnectedIsOwedUntilDelivered(t *testing.T) {
	f := newRemoteFixture(t)
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	f.destination.mu.Lock()
	f.destination.offline = true
	f.destination.mu.Unlock()
	if _, err := f.runner.Stop(context.Background(), f.request(1, false).Key); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the dispatch stopped with its stop owed", func() bool {
		row, _ := f.store.GetWorkflowRemoteDispatch(dispatchID)
		return row.State == store.WorkflowDispatchStopped && row.StopOwed
	})
	f.destination.mu.Lock()
	f.destination.offline = false
	f.destination.mu.Unlock()
	f.runner.ReconcileRemoteDispatches(context.Background())
	row, _ := f.store.GetWorkflowRemoteDispatch(dispatchID)
	if row.StopOwed || len(f.destination.stops) == 0 {
		t.Fatalf("stop not delivered: row %+v stops %v", row, f.destination.stops)
	}
	f.noOutcome(t, 50*time.Millisecond)
}

func TestRemoteRefusesDirtyInputGrantsAndTakeover(t *testing.T) {
	f := newRemoteFixture(t)
	if err := os.WriteFile(filepath.Join(f.workspace, "README.txt"), []byte("uncommitted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := f.start(t, f.request(1, false))
	if !errors.Is(err, engine.ErrSetupFailed) || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("dirty start err = %v", err)
	}
	testutil.RunGit(t, f.workspace, "checkout", "--", "README.txt")

	granted := f.request(1, false)
	granted.Phase.Grants = []string{string(def.GrantIntrospect)}
	if err := f.start(t, granted); !errors.Is(err, engine.ErrWiringFailed) {
		t.Fatalf("granted start err = %v", err)
	}
	if err := f.start(t, f.request(2, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.StopForTakeover(context.Background(), f.request(2, false).Key); err == nil || !strings.Contains(err.Error(), "GPU box") {
		t.Fatalf("takeover err = %v", err)
	}
}

// An output that does not descend from the input is never adopted, and stays
// recoverable under its handoff ref.
func TestRemoteForeignOutputIsKeptNotAdopted(t *testing.T) {
	f := newRemoteFixture(t)
	input := f.commitLocally(t)
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	f.destination.finish(dispatchID, `{"status":"done","outputs":{"report":"r"},"question":null,"reason":null}`, true)
	// The run's workspace moved on locally while the element ran.
	if err := os.WriteFile(filepath.Join(f.workspace, "later.txt"), []byte("later\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, f.workspace, "add", "later.txt")
	testutil.RunGit(t, f.workspace, "commit", "-q", "-m", "moved on")
	outcome := f.outcome(t)
	if outcome.Kind != engine.OutcomeExecutionFailure || !strings.Contains(outcome.Detail, gitops.HandoffRef(dispatchID)) {
		t.Fatalf("outcome = %+v", outcome)
	}
	if head, _ := f.host.GitCore().HeadSHA(f.workspace); head == input {
		t.Fatal("the local commit was reset")
	}
	if _, _, err := f.host.GitCore().Execute(f.repo, "rev-parse", "--verify", gitops.HandoffRef(dispatchID)); err != nil {
		t.Fatalf("the unadopted result is not recoverable: %v", err)
	}
}
