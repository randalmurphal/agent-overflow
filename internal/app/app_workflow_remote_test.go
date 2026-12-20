package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflowhost"
)

const (
	remoteTestComputer   = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"
	remoteTestRepository = "github:github.com:777"
)

// inProcessWorkflowHold stands a destination App where a paired connection
// would be. Every call round-trips through JSON, as the wire does, and a
// refusal reaches the caller as an answered RPC error. lose names methods
// whose next answer is lost after the destination acted on the call.
type inProcessWorkflowHold struct {
	destination *App
	ctx         func() context.Context
	mu          sync.Mutex
	lose        map[string]int
	calls       map[string]int
	offline     bool
}

func (h *inProcessWorkflowHold) hold(ctx context.Context, _ string, use func(attachedbackends.PeerCall) error) error {
	return use(func(ctx context.Context, method string, result any, params ...any) error {
		h.mu.Lock()
		h.calls[method]++
		offline := h.offline
		lost := h.lose[method] > 0
		if lost {
			h.lose[method]--
		}
		h.mu.Unlock()
		if offline {
			return rpcclient.NotSentError{Err: errors.New("the computer is offline")}
		}
		encoded := make([]json.RawMessage, len(params))
		for index, param := range params {
			raw, err := json.Marshal(param)
			if err != nil {
				return err
			}
			encoded[index] = raw
		}
		answer, err := h.invoke(method, encoded)
		if lost {
			return errors.New("the connection closed before the answer arrived")
		}
		if err != nil {
			code, message, _ := errorsx.PublicDetails(err)
			if frame, ok := transport.AuthzFrame(err); ok {
				code, message = frame.Code, err.Error()
			}
			if message == "" {
				message = err.Error()
			}
			return &rpcclient.Error{Code: code, Message: message}
		}
		if result == nil {
			return nil
		}
		raw, err := json.Marshal(answer)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, result)
	})
}

func (h *inProcessWorkflowHold) invoke(method string, params []json.RawMessage) (any, error) {
	ctx := h.ctx()
	app := h.destination
	switch method {
	case "WorkflowRemoteDispatch":
		var request workflowhost.RemoteDispatchRequest
		if err := json.Unmarshal(params[0], &request); err != nil {
			return nil, err
		}
		return app.WorkflowRemoteDispatch(ctx, request)
	case "WorkflowRemoteStatus", "WorkflowRemoteStop", "WorkflowRemoteCollect":
		var dispatchID string
		if err := json.Unmarshal(params[0], &dispatchID); err != nil {
			return nil, err
		}
		switch method {
		case "WorkflowRemoteStatus":
			return app.WorkflowRemoteStatus(ctx, dispatchID)
		case "WorkflowRemoteStop":
			return app.WorkflowRemoteStop(ctx, dispatchID)
		}
		return app.WorkflowRemoteCollect(ctx, dispatchID)
	case "WorkflowRemoteObjects":
		var chunk WorkflowRemoteObjectChunk
		if err := json.Unmarshal(params[0], &chunk); err != nil {
			return nil, err
		}
		return app.WorkflowRemoteObjects(ctx, chunk)
	case "WorkflowRemoteDownload":
		var request WorkflowRemoteDownloadRequest
		if err := json.Unmarshal(params[0], &request); err != nil {
			return nil, err
		}
		return app.WorkflowRemoteDownload(ctx, request)
	}
	return nil, fmt.Errorf("method %s is not on the workflow surface", method)
}

func (h *inProcessWorkflowHold) count(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[method]
}

// writeRemoteFlowConfig writes a workflow placing one writing check on the
// destination and a project profile binding that check.
func writeRemoteFlowConfig(t *testing.T, root string, project store.Project, script string) {
	t.Helper()
	dir := filepath.Join(root, "workflows")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	definition := `id: remote-flow
name: Remote flow
phases:
  - id: build
    driver: tool
    check: build
    access: write
    computer: ` + remoteTestComputer + `
    gate:
      routes:
        - when:
            eq:
              ref: build.passed
              value: true
          to: done
        - to: failed
cleanup: manual
`
	if err := os.WriteFile(filepath.Join(dir, "remote-flow.yaml"), []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(root, "projects", project.Slug)
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "profile.yaml"), []byte("checks:\n  build: [\""+script+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

type remotePair struct {
	initiator, destination *App
	source, clone          string
	hold                   *inProcessWorkflowHold
	unpublished            string
}

// newRemotePair builds an initiating App on a repository with a commit no
// other checkout has, and a destination App on a clone made before it. Both
// projects carry the same verified repository ID.
func newRemotePair(t *testing.T) *remotePair {
	t.Helper()
	return newRemotePairRunning(t, "#!/bin/sh\nset -e\n"+
		"test -f unpublished.txt\n"+
		"echo built > remote.txt\n"+
		"git add remote.txt\n"+
		"git -c user.name=Remote -c user.email=remote@example.invalid commit -q -m 'built remotely'\n")
}

// newRemotePairRunning is newRemotePair whose destination binds the placed
// check to script.
func newRemotePairRunning(t *testing.T, script string) *remotePair {
	t.Helper()
	pair := &remotePair{}
	pair.initiator, _ = setupE2EApp(t)
	pair.destination, _ = setupE2EApp(t)
	pair.source = testutil.InitGitRepo(t)
	pair.clone = t.TempDir()
	testutil.RunGit(t, pair.clone, "clone", "-q", pair.source, ".")
	testutil.RunGit(t, pair.clone, "config", "user.name", "Destination")
	testutil.RunGit(t, pair.clone, "config", "user.email", "destination@example.invalid")
	if err := os.WriteFile(filepath.Join(pair.source, "unpublished.txt"), []byte("only on the initiator\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, pair.source, "add", "unpublished.txt")
	testutil.RunGit(t, pair.source, "commit", "-q", "-m", "unpublished")
	head, err := pair.initiator.gitCore().HeadSHA(pair.source)
	if err != nil {
		t.Fatal(err)
	}
	pair.unpublished = head

	initiatorProject := identifiedProject(t, pair.initiator, pair.source)
	destinationProject := identifiedProject(t, pair.destination, pair.clone)
	initiatorRoot, destinationRoot := t.TempDir(), t.TempDir()
	// Run here, the check would fail: the run passes only if it ran there.
	writeRemoteFlowConfig(t, initiatorRoot, initiatorProject, writeExecutable(t, "local.sh", "#!/bin/sh\nexit 3\n"))
	remoteScript := writeExecutable(t, "remote.sh", script)
	writeRemoteFlowConfig(t, destinationRoot, destinationProject, remoteScript)
	startWorkflowEngineForTest(t, pair.destination, destinationRoot)
	startWorkflowEngineForTest(t, pair.initiator, initiatorRoot)

	pair.hold = &inProcessWorkflowHold{destination: pair.destination, ctx: context.Background,
		lose: map[string]int{}, calls: map[string]int{}}
	runner := pair.initiator.workflowApplication().Runner()
	runner.SetRemotePeer(workflowRemotePeer{app: pair.initiator, hold: pair.hold.hold}, workflowhost.RemoteTiming{
		Poll: 10 * time.Millisecond, PollMax: 50 * time.Millisecond, Silence: 2 * time.Second,
		RetryDelay: time.Millisecond, ReconcileGap: 20 * time.Millisecond,
	})
	t.Cleanup(func() {
		runner.StopRemotes()
		pair.destination.stopWorkflowRemoteHosting()
	})
	return pair
}

func identifiedProject(t *testing.T, app *App, path string) store.Project {
	t.Helper()
	project := testutil.EnsureProject(t, app.store, path)
	updated, _, err := app.store.UpdateProjectIdentity(project.ID, store.ProjectIdentity{RepositoryID: remoteTestRepository, IdentitySource: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func (p *remotePair) startRun(t *testing.T) store.WorkItem {
	t.Helper()
	project, err := p.initiator.store.GetProjectByPath(p.source)
	if err != nil {
		t.Fatal(err)
	}
	item, err := p.initiator.WorkflowStartRun(project.ID, "remote-flow", "shared", "build remotely", json.RawMessage(`{}`), nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// TestRemoteWorkflowElementRunsAtTheUnpublishedCommitAndReturnsItsCommit is
// the vertical slice through two Apps: the initiator's engine places a
// writing check on the destination, the commit only the initiator has
// crosses as objects, the destination runs its own binding of the check in
// its own worktree at that commit, and the commit it makes comes back and
// is adopted into the run's worktree here. The first dispatch answer is
// lost, and the destination still runs the element once.
func TestRemoteWorkflowElementRunsAtTheUnpublishedCommitAndReturnsItsCommit(t *testing.T) {
	t.Parallel()
	pair := newRemotePair(t)
	pair.hold.lose["WorkflowRemoteDispatch"] = 1
	item := pair.startRun(t)
	done := waitForWorkflowItem(t, pair.initiator, item.ID, engine.StateDone, "")

	worktree := done.WorktreePath
	if worktree == "" {
		t.Fatal("the writing run has no worktree")
	}
	head, err := pair.initiator.gitCore().HeadSHA(worktree)
	if err != nil {
		t.Fatal(err)
	}
	parent, _, err := pair.initiator.gitCore().Execute(worktree, "rev-parse", "HEAD^")
	if err != nil || strings.TrimSpace(parent) != pair.unpublished {
		t.Fatalf("the adopted commit's parent = %q (err %v), want the unpublished input %s", parent, err, pair.unpublished)
	}
	if body, err := os.ReadFile(filepath.Join(worktree, "remote.txt")); err != nil || string(body) != "built\n" {
		t.Fatalf("remote.txt in the run worktree = %q, %v", body, err)
	}
	dispatches, err := pair.initiator.store.ListWorkflowRemoteDispatches(item.ID)
	if err != nil || len(dispatches) != 1 {
		t.Fatalf("dispatches = %+v err=%v", dispatches, err)
	}
	if dispatches[0].State != store.WorkflowDispatchSettled || dispatches[0].OutputCommit != head || dispatches[0].InputCommit != pair.unpublished {
		t.Fatalf("dispatch = %+v", dispatches[0])
	}
	receipts, err := pair.destination.store.ListActiveWorkflowRemoteReceipts()
	if err != nil || len(receipts) != 0 {
		t.Fatalf("active receipts left on the destination: %+v err=%v", receipts, err)
	}
	receipt, err := pair.destination.store.GetWorkflowRemoteReceipt("local", dispatches[0].DispatchID)
	if err != nil || receipt.State != store.WorkflowReceiptFinished {
		t.Fatalf("destination receipt = %+v err=%v", receipt, err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		receipt, _ := pair.destination.store.GetWorkflowRemoteReceipt("local", dispatches[0].DispatchID)
		return receipt.Collected
	})
	waitUntil(t, 5*time.Second, func() bool {
		_, err := os.Stat(receipt.WorktreePath)
		return errors.Is(err, os.ErrNotExist)
	})
	// The run map names where the phase is placed and where it ran.
	view, err := pair.initiator.WorkflowGetRunMap(context.Background(), item.ID)
	if err != nil || len(view.Runs) != 1 {
		t.Fatalf("run map = %+v err=%v", view, err)
	}
	if skeleton := view.Runs[0].Skeleton; len(skeleton) != 1 || skeleton[0].Computer != remoteTestComputer {
		t.Fatalf("run map skeleton = %+v", skeleton)
	}
	if attempts := view.Runs[0].Phases; len(attempts) != 1 || attempts[0].Computer != remoteTestComputer {
		t.Fatalf("run map attempts = %+v", attempts)
	}
	// The destination imported objects only: its own branch never moved.
	if destinationHead, _ := pair.destination.gitCore().HeadSHA(pair.clone); destinationHead == pair.unpublished {
		t.Fatal("the destination's checkout moved to the sender's commit")
	}
}

// An unreachable computer parks the run typed, naming it, with nothing sent;
// once it is back, a bare resume runs the element there.
func TestRemoteWorkflowOfflineComputerParksTypedAndResumes(t *testing.T) {
	t.Parallel()
	pair := newRemotePair(t)
	pair.hold.offline = true
	item := pair.startRun(t)
	parked := waitForWorkflowItem(t, pair.initiator, item.ID, engine.StateNeedsHuman, engine.ReasonComputerUnavailable)
	if pair.hold.count("WorkflowRemoteObjects") != 0 {
		t.Fatal("objects were sent to an offline computer")
	}
	phases, err := pair.initiator.store.ListWorkItemPhases(parked.ID)
	if err != nil || len(phases) == 0 || !strings.Contains(phases[len(phases)-1].ParkCause, "is offline") {
		t.Fatalf("park cause = %+v err=%v", phases, err)
	}
	pair.hold.mu.Lock()
	pair.hold.offline = false
	pair.hold.mu.Unlock()
	if err := pair.initiator.WorkflowResumeItem(context.Background(), item.ID, "", false); err != nil {
		t.Fatal(err)
	}
	waitForWorkflowItem(t, pair.initiator, item.ID, engine.StateDone, "")
}

func remoteAuthorizationRequest(element workflowhost.RemoteElement) workflowhost.RemoteDispatchRequest {
	return workflowhost.RemoteDispatchRequest{
		DispatchID: "0b8e7d6c-5a4b-4f3e-8d2c-1b0a9f8e7d6c", RepositoryID: remoteTestRepository,
		InputCommit: strings.Repeat("a", 40), Element: element,
	}
}

// A pairing's scopes decide what a paired computer may run here: a read-only
// pairing runs nothing, a command needs terminal:operate, and a writing agent
// needs threads:autonomy, whatever the workflow definition says.
func TestRemoteWorkflowDispatchIsAuthorizedByTheCallersScopes(t *testing.T) {
	t.Parallel()
	app := identityApp(t)
	readOnly := pairSessionWithScopes(t, app, "thumb-read", []identity.Scope{identity.ScopeThreadsRead})
	operate := pairSessionWithScopes(t, app, "thumb-operate", []identity.Scope{
		identity.ScopeThreadsRead, identity.ScopeThreadsOperate, identity.ScopeGitOperate,
	})
	full := pairSessionWithScopes(t, app, "thumb-full", identity.Scopes)

	tool := workflowhost.RemoteElement{Kind: workflowhost.RemoteElementPhase, Phase: def.Phase{
		ID: "build", Driver: def.DriverTool, Check: "build", Access: def.AccessWrite}}
	writer := workflowhost.RemoteElement{Kind: workflowhost.RemoteElementPhase, Phase: def.Phase{
		ID: "build", Driver: def.DriverAgent, Provider: "claude", Model: "sonnet", Prompt: "p", Access: def.AccessWrite}}
	reader := writer
	reader.Phase.Access = def.AccessReadOnly

	_, err := app.WorkflowRemoteDispatch(callFrom(readOnly.ID, false), remoteAuthorizationRequest(reader))
	wantScopeRefusal(t, err, transport.ScopeGitOperate)
	_, err = app.WorkflowRemoteDispatch(callFrom(operate.ID, false), remoteAuthorizationRequest(tool))
	wantScopeRefusal(t, err, transport.ScopeTerminalOperate)
	_, err = app.WorkflowRemoteDispatch(callFrom(operate.ID, false), remoteAuthorizationRequest(writer))
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	// A read-only agent passes authorization and is then refused for the
	// missing checkout, before anything is accepted.
	_, err = app.WorkflowRemoteDispatch(callFrom(operate.ID, false), remoteAuthorizationRequest(reader))
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_no_checkout" {
		t.Fatalf("read-only agent dispatch err = %v", err)
	}
	_, err = app.WorkflowRemoteDispatch(callFrom(full.ID, false), remoteAuthorizationRequest(tool))
	if code, _, _ := errorsx.PublicDetails(err); code != "workflow_remote_no_checkout" {
		t.Fatalf("fully scoped tool dispatch err = %v", err)
	}
	if receipts, err := app.store.ListActiveWorkflowRemoteReceipts(); err != nil || len(receipts) != 0 {
		t.Fatalf("a refused dispatch left a receipt: %+v err=%v", receipts, err)
	}
}

func TestRemoteWorkflowDispatchRefusesMalformedAndGrantedElements(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	identifiedProject(t, app, testutil.InitGitRepo(t))
	cases := []struct {
		name string
		edit func(*workflowhost.RemoteDispatchRequest)
		code string
	}{
		{"bad dispatch id", func(r *workflowhost.RemoteDispatchRequest) { r.DispatchID = "x" }, "workflow_remote_invalid"},
		{"bad commit", func(r *workflowhost.RemoteDispatchRequest) { r.InputCommit = "HEAD" }, "workflow_remote_invalid"},
		{"unit without definition", func(r *workflowhost.RemoteDispatchRequest) { r.Element.Kind = workflowhost.RemoteElementUnit }, "workflow_remote_invalid"},
		{"grants", func(r *workflowhost.RemoteDispatchRequest) { r.Element.Phase.Grants = []string{"introspect"} }, "workflow_remote_grants"},
	}
	for _, test := range cases {
		request := remoteAuthorizationRequest(workflowhost.RemoteElement{Kind: workflowhost.RemoteElementPhase, Phase: def.Phase{
			ID: "build", Driver: def.DriverTool, Check: "build"}})
		test.edit(&request)
		_, err := app.WorkflowRemoteDispatch(context.Background(), request)
		if code, _, _ := errorsx.PublicDetails(err); code != test.code {
			t.Errorf("%s: err = %v, want %s", test.name, err, test.code)
		}
	}
}

// A finished receipt reports what the element's turns spent here, so the
// sending run's budget can count it.
func TestRemoteWorkflowFinishedReceiptReportsItsUsage(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	if _, _, err := app.store.AcceptWorkflowRemoteReceipt(store.WorkflowRemoteReceipt{
		CallerDeviceID: "local", DispatchID: "d-usage", RequestDigest: strings.Repeat("0", 64), ProjectID: "p",
		InputCommit: strings.Repeat("a", 40),
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.store.AppendUsage([]store.UsageLedgerRow{{
		CreatedAt: time.Now().UnixMilli(), WorkItemID: workflowhost.HostedItemID("local", "d-usage"),
		Provider: "claude", Model: "sonnet", InputTokens: 40, OutputTokens: 9, CostUSD: 0.1, CostSource: "wire",
	}}); err != nil {
		t.Fatal(err)
	}
	running, err := app.WorkflowRemoteStatus(context.Background(), "d-usage")
	if err != nil || len(running.Usage) != 0 {
		t.Fatalf("a running receipt reported usage: %+v err=%v", running, err)
	}
	app.finishWorkflowRemoteReceipt("local", "d-usage", store.WorkflowReceiptFinished,
		workflowhost.RemoteOutcome{Kind: engine.OutcomeDone}, "", "", nil)
	finished, err := app.WorkflowRemoteStatus(context.Background(), "d-usage")
	if err != nil || len(finished.Usage) != 1 || finished.Usage[0].InputTokens != 40 || finished.Usage[0].Model != "sonnet" {
		t.Fatalf("finished receipt usage = %+v err=%v", finished.Usage, err)
	}
}

// A restart of the destination answers every receipt it was running, so the
// sending run learns the element died with the process instead of waiting.
func TestRemoteWorkflowReceiptsInterruptedByARestartAreAnswered(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	if _, _, err := app.store.AcceptWorkflowRemoteReceipt(store.WorkflowRemoteReceipt{
		CallerDeviceID: "device", DispatchID: "d", RequestDigest: strings.Repeat("0", 64), ProjectID: "p",
		InputCommit: strings.Repeat("a", 40),
	}); err != nil {
		t.Fatal(err)
	}
	app.recoverWorkflowRemoteReceipts()
	receipt, err := app.WorkflowRemoteStatus(context.Background(), "d")
	if err != nil {
		t.Fatal(err)
	}
	// In-process calls are owner "local"; the device's receipt is its own.
	if receipt.Known {
		t.Fatal("an in-process caller read another device's receipt")
	}
	stored, err := app.store.GetWorkflowRemoteReceipt("device", "d")
	if err != nil || stored.State != store.WorkflowReceiptFinished || !strings.Contains(string(stored.Outcome), "restarted") {
		t.Fatalf("receipt after restart = %+v err=%v", stored, err)
	}
}

func TestClassifyWorkflowPeerErrorProtocolMismatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		compat   transport.ProtocolCompatibility
		wantKind workflowhost.RemoteFailure
		wantCode string
	}{
		{
			name:     "peer outdated maps to RemoteUnsupported",
			compat:   transport.ProtocolPeerOutdated,
			wantKind: workflowhost.RemoteUnsupported,
			wantCode: "",
		},
		{
			name:     "self outdated maps to RemoteRefused with protocol_mismatch",
			compat:   transport.ProtocolSelfOutdated,
			wantKind: workflowhost.RemoteRefused,
			wantCode: "protocol_mismatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mismatch := &transport.ProtocolMismatchError{
				Compatibility: tc.compat, LocalVersion: 2, PeerVersion: 1, PeerRelease: "0.0.22",
			}
			wrapped := rpcclient.NotSentError{Err: errorsx.Public("protocol_mismatch", mismatch.Error(), mismatch)}
			got := classifyWorkflowPeerError(wrapped)
			var remoteErr *workflowhost.RemoteCallError
			if !errors.As(got, &remoteErr) {
				t.Fatalf("classifyWorkflowPeerError = %T (%v), want *workflowhost.RemoteCallError", got, got)
			}
			if remoteErr.Kind != tc.wantKind || remoteErr.Code != tc.wantCode || !strings.Contains(remoteErr.Message, "incompatible version") {
				t.Fatalf("remoteErr = %+v, want kind=%v code=%q", remoteErr, tc.wantKind, tc.wantCode)
			}
		})
	}
}

func TestRemoteWorkflowReportsTheCheckoutKeptAtCollection(t *testing.T) {
	t.Parallel()
	pair := newRemotePairRunning(t, "#!/bin/sh\necho built > remote.txt\n")
	item := pair.startRun(t)
	waitForWorkflowItem(t, pair.initiator, item.ID, engine.StateDone, "")
	pair.initiator.workflowApplication().Runner().StopRemotes()
	rows, err := pair.initiator.store.ListWorkflowRemoteDispatches(item.ID)
	if err != nil || len(rows) != 1 || rows[0].CollectOwed {
		t.Fatalf("dispatches = %+v, err=%v", rows, err)
	}
	id := rows[0].DispatchID
	r, err := pair.destination.store.GetWorkflowRemoteReceipt("local", id)
	if err != nil || !r.Collected || r.Branch == "" {
		t.Fatalf("receipt = %+v, err=%v", r, err)
	}
	if b, err := os.ReadFile(filepath.Join(r.WorktreePath, "remote.txt")); err != nil || string(b) != "built\n" {
		t.Fatalf("retained output = %q, err=%v", b, err)
	}
	view, err := pair.initiator.WorkflowGetRunMap(t.Context(), item.ID)
	if err != nil || len(view.Runs) != 1 || len(view.Runs[0].Phases) != 1 {
		t.Fatalf("map = %+v, err=%v", view, err)
	}
	if phase := view.Runs[0].Phases[0]; phase.RetainedBranch != r.Branch || phase.RetainedChanges != 1 || phase.Computer != remoteTestComputer {
		t.Fatalf("phase = %+v", phase)
	}
	// The first answer may be lost. A retry must repeat it even after a later edit.
	if err := os.WriteFile(filepath.Join(r.WorktreePath, "later"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := pair.destination.WorkflowRemoteCollect(t.Context(), id)
	if err != nil || result.Branch != r.Branch || result.Changes != 1 {
		t.Fatalf("repeated collect = %+v, err=%v", result, err)
	}
}
