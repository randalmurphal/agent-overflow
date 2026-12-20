package workflowhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/eventchan"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
)

const remoteDoneEnvelope = `{"status":"done","outputs":{"report":"r"},"question":null,"reason":null}`

func (f *remoteFixture) dispatch(t *testing.T, dispatchID string) store.WorkflowRemoteDispatch {
	t.Helper()
	row, err := f.store.GetWorkflowRemoteDispatch(dispatchID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func (d *fakeDestination) set(change func(*fakeDestination)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change(d)
}

func (d *fakeDestination) read(read func(*fakeDestination)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	read(d)
}

// A dispatch whose reply was lost may be running there. A resume that cannot
// reach the computer leaves it prepared under its own ID, and the resume after
// that asks about the same ID instead of sending the work again.
func TestRemoteUnconfirmedDispatchIsNeverAbandonedUnanswered(t *testing.T) {
	f := newRemoteFixture(t)
	f.destination.set(func(d *fakeDestination) { d.loseReplies = remoteDispatchRetries + 1 })
	err := f.start(t, f.request(1, false))
	if !errors.Is(err, engine.ErrComputerUnavailable) || !strings.Contains(err.Error(), "may already be running") {
		t.Fatalf("start err = %v", err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	if row := f.dispatch(t, dispatchID); row.State != store.WorkflowDispatchPrepared {
		t.Fatalf("unconfirmed dispatch = %+v", row)
	}

	f.destination.set(func(d *fakeDestination) { d.offline = true })
	err = f.start(t, f.request(2, true))
	if !errors.Is(err, engine.ErrComputerUnavailable) || !strings.Contains(err.Error(), "is offline, and it may already be running") {
		t.Fatalf("offline resume err = %v", err)
	}
	if row := f.dispatch(t, dispatchID); row.State != store.WorkflowDispatchPrepared {
		t.Fatalf("an offline resume closed the unconfirmed dispatch: %+v", row)
	}

	f.destination.set(func(d *fakeDestination) { d.offline = false })
	if err := f.start(t, f.request(3, true)); err != nil {
		t.Fatal(err)
	}
	if id := f.destination.onlyDispatchID(t); id != dispatchID {
		t.Fatalf("the work was sent again as %s", id)
	}
	f.destination.finish(dispatchID, remoteDoneEnvelope, false)
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v", outcome)
	}
}

// A writing phase that ends with a question keeps the commit it made: it is
// fetched and pinned here before the other computer retires its checkout.
func TestRemoteQuestionKeepsItsCommitBeforeTheCheckoutIsCollected(t *testing.T) {
	f := newRemoteFixture(t)
	input, err := f.host.GitCore().HeadSHA(f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	output := f.destination.finishAs(dispatchID, engine.OutcomeQuestion,
		`{"status":"question","outputs":null,"question":"which branch?","reason":null}`, true)
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeQuestion {
		t.Fatalf("outcome = %+v", outcome)
	}
	pinned, _, err := f.host.GitCore().Execute(f.repo, "rev-parse", "--verify", gitops.HandoffRef(dispatchID))
	if err != nil || strings.TrimSpace(pinned) != output {
		t.Fatalf("the question's commit is not kept: %q err=%v", pinned, err)
	}
	if head, _ := f.host.GitCore().HeadSHA(f.workspace); head != input {
		t.Fatalf("a question's commit moved the run branch to %s", head)
	}
	waitfor.Until(t, "the checkout is collected", func() bool {
		var collected int
		f.destination.read(func(d *fakeDestination) { collected = len(d.collected) })
		return collected == 1
	})
}

// A collect the computer did not receive stays owed, and the reconciler
// delivers it once the computer answers.
func TestRemoteCollectIsOwedUntilDelivered(t *testing.T) {
	f := newRemoteFixture(t)
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	f.destination.set(func(d *fakeDestination) { d.collectOffline = true })
	f.destination.finish(dispatchID, remoteDoneEnvelope, false)
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v", outcome)
	}
	waitfor.Until(t, "the dispatch settled with its collect owed", func() bool {
		row := f.dispatch(t, dispatchID)
		return row.State == store.WorkflowDispatchSettled && row.CollectOwed
	})
	// The collect the settlement started has given up before this reads it.
	f.runner.StopRemotes()
	if row := f.dispatch(t, dispatchID); !row.CollectOwed {
		t.Fatalf("an undelivered collect is not owed: %+v", row)
	}
	f.destination.set(func(d *fakeDestination) { d.collectOffline = false })
	f.runner.ReconcileRemoteDispatches(context.Background())
	if row := f.dispatch(t, dispatchID); row.CollectOwed {
		t.Fatalf("a delivered collect is still owed: %+v", row)
	}
	f.destination.read(func(d *fakeDestination) {
		if len(d.collected) != 1 || d.collected[0] != dispatchID {
			t.Fatalf("collected = %v", d.collected)
		}
	})
}

// A stop is settled only by the computer's own answer: a refusal leaves it
// owed. The stopped work's spend is counted once and its checkout collected.
func TestRemoteStopIsSettledOnlyByAnAnswer(t *testing.T) {
	f := newRemoteFixture(t)
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	f.destination.set(func(d *fakeDestination) {
		d.stopRefuse = &RemoteCallError{Kind: RemoteRefused, Code: "forbidden", Message: "this pairing may only read"}
		d.stopUsage = []RemoteUsage{{Day: 1_800_000_000_000, Model: "sonnet", CostSource: "wire", InputTokens: 40, OutputTokens: 10, CostUSD: 0.1}}
	})
	if _, err := f.runner.Stop(context.Background(), f.request(1, false).Key); err != nil {
		t.Fatal(err)
	}
	f.runner.StopRemotes()
	if row := f.dispatch(t, dispatchID); row.State != store.WorkflowDispatchStopped || !row.StopOwed || !row.CollectOwed {
		t.Fatalf("a refused stop was settled: %+v", row)
	}
	f.runner.ReconcileRemoteDispatches(context.Background())
	if row := f.dispatch(t, dispatchID); !row.StopOwed {
		t.Fatalf("a refused stop was settled by the reconciler: %+v", row)
	}

	f.destination.set(func(d *fakeDestination) { d.stopRefuse = nil })
	f.runner.ReconcileRemoteDispatches(context.Background())
	row := f.dispatch(t, dispatchID)
	if row.StopOwed || row.CollectOwed || !row.UsageRecorded {
		t.Fatalf("an answered stop = %+v", row)
	}
	f.runner.ReconcileRemoteDispatches(context.Background())
	usage, err := f.store.QueryWorkItemUsageDetail(f.item.ID)
	if err != nil || len(usage) != 1 || usage[0].InputTokens != 40 {
		t.Fatalf("stopped work's usage = %+v err=%v", usage, err)
	}
}

// A settlement for an attempt that a stop or a newer try replaced changes
// nothing: no narrative, memory, adopted commit or outcome.
func TestRemoteSettlementOfAReplacedAttemptChangesNothing(t *testing.T) {
	f := newRemoteFixture(t)
	input, err := f.host.GitCore().HeadSHA(f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	request := f.request(1, false)
	if err := f.start(t, request); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	attempt, ok := f.runner.remoteFor(workflowRunKey(request.Key))
	if !ok {
		t.Fatal("no remote attempt is bound")
	}
	if _, err := f.runner.Stop(context.Background(), request.Key); err != nil {
		t.Fatal(err)
	}
	f.destination.finish(dispatchID,
		`{"status":"done","outputs":{"report":"r"},"question":null,"reason":null,"memory":[{"kind":"learning","text":"note","files":[]}]}`, true)
	receipt, err := f.destination.Status(context.Background(), testDestination, dispatchID)
	if err != nil {
		t.Fatal(err)
	}
	f.runner.settleRemote(attempt, receipt)
	if _, err := os.Stat(attempt.narrativePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a replaced attempt wrote its narrative: %v", err)
	}
	if len(f.memory) != 0 {
		t.Fatalf("a replaced attempt recorded memory: %v", f.memory)
	}
	if head, _ := f.host.GitCore().HeadSHA(f.workspace); head != input {
		t.Fatalf("a replaced attempt adopted %s", head)
	}
	select {
	case outcome := <-f.outcomes:
		t.Fatalf("a replaced attempt reported %+v", outcome)
	default:
	}
}

// A status read over a connection that stays open and never answers is
// bounded, so the computer's silence parks the attempt.
func TestRemoteHangingStatusReadIsSilence(t *testing.T) {
	f := newRemoteFixture(t)
	f.destination.set(func(d *fakeDestination) { d.hang = true })
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeComputerUnavailable || !strings.Contains(outcome.Detail, "has not answered") {
		t.Fatalf("outcome = %+v", outcome)
	}
}

// A restart after the output was adopted and before the dispatch settled: the
// resume recognizes the adopted commit and settles the same dispatch instead
// of sending the work again.
func TestRemoteAdoptionARestartCutShortIsRecognized(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	core := f.host.GitCore()
	input, err := core.HeadSHA(f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	f.destination.set(func(d *fakeDestination) { d.silent = true })
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeComputerUnavailable {
		t.Fatalf("outcome = %+v", outcome)
	}
	output := f.destination.finish(dispatchID, remoteDoneEnvelope, true)
	// What the settlement did before the restart.
	if err := f.runner.keepRemoteOutput(ctx, f.repo, testDestination, "GPU box", dispatchID, input, output); err != nil {
		t.Fatal(err)
	}
	if err := core.FastForwardHandoff(ctx, f.repo, f.workspace, f.item.Branch, input, output); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.AdvanceWorkflowRemoteDispatch(dispatchID, store.WorkflowRemoteDispatchAdvance{
		From: []string{store.WorkflowDispatchAccepted}, State: store.WorkflowDispatchFinished, OutputCommit: output,
	}); err != nil {
		t.Fatal(err)
	}
	var sent int
	f.destination.set(func(d *fakeDestination) { d.silent, sent = false, d.dispatchN })
	if err := f.start(t, f.request(2, true)); err != nil {
		t.Fatal(err)
	}
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v", outcome)
	}
	f.destination.read(func(d *fakeDestination) {
		if d.dispatchN != sent || len(d.receipts) != 1 {
			t.Fatalf("the adopted work was sent again: dispatches %d -> %d, receipts %d", sent, d.dispatchN, len(d.receipts))
		}
	})
	if head, _ := core.HeadSHA(f.workspace); head != output {
		t.Fatalf("workspace HEAD = %s, want %s", head, output)
	}
	waitfor.Until(t, "the dispatch settles", func() bool { return f.dispatch(t, dispatchID).State == store.WorkflowDispatchSettled })
}

// The destination's report that the prompt reached a provider settles the
// dispatch's feedback once, however often a status read repeats it.
func TestRemoteRenderedFeedbackIsAcknowledgedOnce(t *testing.T) {
	f := newRemoteFixture(t)
	var acks int
	f.host.requireEngine = func() (*engine.Engine, error) {
		acks++
		return nil, errNoEngineInTest
	}
	f.destination.set(func(d *fakeDestination) { d.rendered = true })
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	waitfor.Until(t, "several status reads", func() bool {
		var reads int
		f.destination.read(func(d *fakeDestination) { reads = d.statusN })
		return reads >= 3
	})
	f.destination.finish(dispatchID, remoteDoneEnvelope, false)
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v", outcome)
	}
	if acks != 1 {
		t.Fatalf("feedback acknowledgements = %d, want 1", acks)
	}
}

// A join's units cross without this computer's paths, and a unit worktree
// holding uncommitted work refuses the join.
func TestRemoteJoinCarriesNoLocalPathsAndRefusesUncommittedUnits(t *testing.T) {
	f := newRemoteFixture(t)
	core := f.host.GitCore()
	unitWorktree := filepath.Join(t.TempDir(), "unit-a")
	if err := core.CreateWorktreeFromBranch(f.repo, unitWorktree, "main", "ao/unit-a"); err != nil {
		t.Fatal(err)
	}
	head, err := core.HeadSHA(unitWorktree)
	if err != nil {
		t.Fatal(err)
	}
	units := func() RemoteElement {
		return RemoteElement{Vars: map[string]any{def.UnitsVariable: []any{
			map[string]any{"id": "unit-a", "branch": "ao/unit-a", "worktree": unitWorktree, "dirty": false, "status": "done"},
		}}}
	}
	workspace := PreparedWorkspace{Path: f.workspace, Project: f.project}
	element := units()
	if err := f.runner.remoteJoinUnits(context.Background(), &element, workspace); err != nil {
		t.Fatal(err)
	}
	entry := element.Vars[def.UnitsVariable].([]any)[0].(map[string]any)
	if _, leaked := entry["worktree"]; leaked || entry["status"] != "done" {
		t.Fatalf("projected unit = %+v", entry)
	}
	if len(element.UnitBranches) != 1 || element.UnitBranches[0] != (RemoteUnitBranch{UnitID: "unit-a", Head: head}) {
		t.Fatalf("unit branches = %+v", element.UnitBranches)
	}

	if err := os.WriteFile(filepath.Join(unitWorktree, "uncommitted.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirty := units()
	if err := f.runner.remoteJoinUnits(context.Background(), &dirty, workspace); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("a dirty unit worktree err = %v", err)
	}
	testutil.RunGit(t, unitWorktree, "status", "--short")
}

// A stop that arrives while a final receipt's commit is being fetched cancels
// the fetch: nothing is adopted, no outcome is reported, and the stop is owed
// to the computer.
func TestRemoteStopDuringSettlementCancelsIt(t *testing.T) {
	f := newRemoteFixture(t)
	input, err := f.host.GitCore().HeadSHA(f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	fetching := make(chan struct{}, 1)
	f.destination.set(func(d *fakeDestination) { d.holdFetches, d.fetching = 1, fetching })
	request := f.request(1, false)
	if err := f.start(t, request); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	output := f.destination.finish(dispatchID, remoteDoneEnvelope, true)
	<-fetching
	if _, err := f.runner.Stop(context.Background(), request.Key); err != nil {
		t.Fatal(err)
	}
	f.runner.StopRemotes()
	select {
	case outcome := <-f.outcomes:
		t.Fatalf("a stopped settlement reported %+v", outcome)
	default:
	}
	if head, _ := f.host.GitCore().HeadSHA(f.workspace); head != input {
		t.Fatalf("a stopped settlement adopted %s", head)
	}
	if row := f.dispatch(t, dispatchID); row.State != store.WorkflowDispatchStopped || row.StopOwed || row.CollectOwed {
		t.Fatalf("dispatch after the stop = %+v", row)
	}
	// The stopped work's commit was kept here before its checkout went.
	if pinned, _, err := f.host.GitCore().Execute(f.repo, "rev-parse", "--verify", gitops.HandoffRef(dispatchID)); err != nil || strings.TrimSpace(pinned) != output {
		t.Fatalf("the stopped work's commit is not kept: %q err=%v", pinned, err)
	}
}

// A settlement reports its outcome only when it is the one that settles the
// dispatch: one another path already retired reports nothing.
func TestRemoteSettlementReportsOnlyWhenItLands(t *testing.T) {
	f := newRemoteFixture(t)
	if err := f.start(t, f.request(1, false)); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	owed := true
	if _, moved, err := f.store.AdvanceWorkflowRemoteDispatch(dispatchID, store.WorkflowRemoteDispatchAdvance{
		From: []string{store.WorkflowDispatchAccepted}, State: store.WorkflowDispatchStopped, StopOwed: &owed,
	}); err != nil || !moved {
		t.Fatalf("retire moved=%v err=%v", moved, err)
	}
	f.destination.finish(dispatchID, remoteDoneEnvelope, false)
	waitfor.Until(t, "the watcher reads the final receipt", func() bool {
		_, bound := f.runner.remoteFor(workflowRunKey(f.request(1, false).Key))
		return !bound
	})
	f.runner.StopRemotes()
	select {
	case outcome := <-f.outcomes:
		t.Fatalf("a settlement that did not land reported %+v", outcome)
	default:
	}
}

// A computer whose pairing is gone can never be told: owed stops and collects
// for it are dropped instead of retried forever.
func TestRemoteDebtsToAComputerNoLongerPairedAreDropped(t *testing.T) {
	notPaired := &RemoteCallError{Kind: RemoteNotPaired, Code: "remote_not_paired", Message: "This computer is no longer paired."}
	t.Run("stop", func(t *testing.T) {
		f := newRemoteFixture(t)
		request := f.request(1, false)
		if err := f.start(t, request); err != nil {
			t.Fatal(err)
		}
		dispatchID := f.destination.onlyDispatchID(t)
		f.destination.set(func(d *fakeDestination) { d.stopRefuse = notPaired })
		if _, err := f.runner.Stop(context.Background(), request.Key); err != nil {
			t.Fatal(err)
		}
		f.runner.StopRemotes()
		if row := f.dispatch(t, dispatchID); row.StopOwed || row.CollectOwed {
			t.Fatalf("debts to an unpaired computer = %+v", row)
		}
	})
	t.Run("collect", func(t *testing.T) {
		f := newRemoteFixture(t)
		if err := f.start(t, f.request(1, false)); err != nil {
			t.Fatal(err)
		}
		dispatchID := f.destination.onlyDispatchID(t)
		f.destination.set(func(d *fakeDestination) { d.collectRefuse = notPaired })
		f.destination.finish(dispatchID, remoteDoneEnvelope, false)
		if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
			t.Fatalf("outcome = %+v", outcome)
		}
		f.runner.StopRemotes()
		if row := f.dispatch(t, dispatchID); row.CollectOwed {
			t.Fatalf("a collect owed to an unpaired computer = %+v", row)
		}
	})
}

// A dispatch whose first reply was lost may be running there; the computer
// going offline on the retry does not make it abandoned.
func TestRemoteLostReplyThenOfflineKeepsTheDispatch(t *testing.T) {
	f := newRemoteFixture(t)
	f.destination.set(func(d *fakeDestination) { d.loseReplies, d.offlineAfterLoss = 1, true })
	err := f.start(t, f.request(1, false))
	if !errors.Is(err, engine.ErrComputerUnavailable) || !strings.Contains(err.Error(), "may already be running") {
		t.Fatalf("start err = %v", err)
	}
	if row := f.dispatch(t, f.destination.onlyDispatchID(t)); row.State != store.WorkflowDispatchPrepared {
		t.Fatalf("a dispatch that may have arrived was closed: %+v", row)
	}
}

// A stop during the dispatch call cancels the call, and the stop it owes
// reaches the computer only after the call ended, so it cannot overtake the
// work it stops.
func TestRemoteStopDuringDispatchIsSentAfterTheCall(t *testing.T) {
	f := newRemoteFixture(t)
	dispatching := make(chan struct{}, 1)
	f.destination.set(func(d *fakeDestination) { d.holdDispatch, d.dispatching = true, dispatching })
	request := f.request(1, false)
	started := make(chan error, 1)
	go func() { started <- f.start(t, request) }()
	<-dispatching
	if _, err := f.runner.Stop(context.Background(), request.Key); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err == nil || !strings.Contains(err.Error(), "stopped while it was being sent") {
		t.Fatalf("start err = %v", err)
	}
	waitfor.Until(t, "the owed stop is delivered", func() bool {
		var stops int
		f.destination.read(func(d *fakeDestination) { stops = len(d.stops) })
		return stops == 1
	})
	f.destination.read(func(d *fakeDestination) {
		if strings.Join(d.events, ",") != "dispatch ended,stop" {
			t.Fatalf("calls answered in the order %v", d.events)
		}
	})
}

// Continuing a dispatch with feedback or guidance it did not carry does not
// acknowledge them: they never reached a provider through it.
func TestRemoteContinuedDispatchAcknowledgesOnlyWhatItCarried(t *testing.T) {
	f := newRemoteFixture(t)
	var acks int
	f.host.requireEngine = func() (*engine.Engine, error) {
		acks++
		return nil, errNoEngineInTest
	}
	f.destination.set(func(d *fakeDestination) { d.loseReplies, d.rendered = remoteDispatchRetries+1, true })
	if err := f.start(t, f.request(1, false)); !errors.Is(err, engine.ErrComputerUnavailable) {
		t.Fatalf("start err = %v", err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	resumed := f.request(2, true)
	resumed.Guidance = []engine.GuidanceEntry{{Text: "queued while it was parked", At: 5}}
	if err := f.start(t, resumed); err != nil {
		t.Fatal(err)
	}
	if id := f.destination.onlyDispatchID(t); id != dispatchID {
		t.Fatalf("the work was sent again as %s", id)
	}
	f.destination.finish(dispatchID, remoteDoneEnvelope, false)
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v", outcome)
	}
	if acks != 0 {
		t.Fatalf("guidance the dispatch never carried was acknowledged %d times", acks)
	}
}

// An owed stop for a dispatch whose call is still in flight waits for the
// call to end, and the end of the call sends it.
func TestRemoteOwedStopWaitsForTheDispatchCall(t *testing.T) {
	f := newRemoteFixture(t)
	request := f.request(1, false)
	if err := f.start(t, request); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	owed := true
	if _, _, err := f.store.AdvanceWorkflowRemoteDispatch(dispatchID, store.WorkflowRemoteDispatchAdvance{
		From: []string{store.WorkflowDispatchAccepted}, State: store.WorkflowDispatchStopped, StopOwed: &owed,
	}); err != nil {
		t.Fatal(err)
	}
	f.runner.mu.Lock()
	f.runner.sending[dispatchID] = true
	f.runner.mu.Unlock()
	f.runner.sendRemoteStop(testDestination, dispatchID)
	f.destination.read(func(d *fakeDestination) {
		if len(d.stops) != 0 {
			t.Fatalf("a stop overtook the dispatch call: %v", d.stops)
		}
	})
	if row := f.dispatch(t, dispatchID); !row.StopOwed {
		t.Fatalf("the stop is no longer owed: %+v", row)
	}
	f.runner.endSending(testDestination, dispatchID)
	waitfor.Until(t, "the stop is sent once the call ends", func() bool { return !f.dispatch(t, dispatchID).StopOwed })
}

// A settlement for an attempt a resume replaced never settles the dispatch the
// resume rebound: the resumed attempt settles it and finishes.
func TestRemoteLateSettlementNeverStrandsTheResume(t *testing.T) {
	f := newRemoteFixture(t)
	first := f.request(1, false)
	if err := f.start(t, first); err != nil {
		t.Fatal(err)
	}
	dispatchID := f.destination.onlyDispatchID(t)
	stale, bound := f.runner.remoteFor(workflowRunKey(first.Key))
	if !bound {
		t.Fatal("no remote attempt is bound")
	}
	f.destination.set(func(d *fakeDestination) { d.silent = true })
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeComputerUnavailable {
		t.Fatalf("outcome = %+v", outcome)
	}
	f.destination.set(func(d *fakeDestination) { d.silent = false })
	if err := f.start(t, f.request(2, true)); err != nil {
		t.Fatal(err)
	}
	// The replaced attempt's watcher was mid-settlement when the resume
	// rebound its dispatch; it settles now.
	var staleOutcomes []engine.Outcome
	stale.complete = func(outcome engine.Outcome) { staleOutcomes = append(staleOutcomes, outcome) }
	f.runner.bindRemote(stale)
	f.runner.settleRemote(stale, RemoteReceipt{DispatchID: dispatchID, Known: true, State: RemoteReceiptFinished,
		Outcome: &RemoteOutcome{Kind: engine.OutcomeDone, Envelope: json.RawMessage(remoteDoneEnvelope)}})
	if len(staleOutcomes) != 0 {
		t.Fatalf("the replaced attempt reported %+v", staleOutcomes)
	}
	f.destination.finish(dispatchID, remoteDoneEnvelope, false)
	if outcome := f.outcome(t); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("the resumed attempt's outcome = %+v", outcome)
	}
	if row := f.dispatch(t, dispatchID); row.State != store.WorkflowDispatchSettled || row.Attempt != 2 {
		t.Fatalf("dispatch = %+v", row)
	}
}

func TestRemoteStopAfterProjectDeletion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		commit      bool
		wantCollect int
	}{
		{"no output", false, 1},
		{"only copy of a commit", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoteFixture(t)
			if err := f.start(t, f.request(1, false)); err != nil {
				t.Fatal(err)
			}
			id := f.destination.onlyDispatchID(t)
			f.destination.set(func(d *fakeDestination) { d.offline = true })
			if got := f.outcome(t); got.Kind != engine.OutcomeComputerUnavailable {
				t.Fatalf("outcome = %+v", got)
			}
			if err := f.store.DeleteProjectWorkflowRecords(f.project.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.store.DeleteProject(f.project.ID); err != nil {
				t.Fatal(err)
			}

			f.runner.ReconcileRemoteDispatches(t.Context())
			f.runner.remoteWork.Wait()
			if row := f.dispatch(t, id); !row.StopOwed {
				t.Fatalf("offline stop = %+v", row)
			}
			var output string
			if tc.commit {
				output = f.destination.finish(id, remoteDoneEnvelope, true)
			}
			f.destination.set(func(d *fakeDestination) {
				d.offline = false
				d.stopUsage = []RemoteUsage{{Day: 1_800_000_000_000, Model: "sonnet", CostSource: "wire", InputTokens: 40}}
			})
			f.runner.ReconcileRemoteDispatches(t.Context())
			f.runner.ReconcileRemoteDispatches(t.Context())
			row := f.dispatch(t, id)
			if row.StopOwed || row.CollectOwed || row.OutputCommit != output || (!tc.commit && !row.UsageRecorded) {
				t.Fatalf("after reconnect = %+v", row)
			}
			f.destination.read(func(d *fakeDestination) {
				if len(d.stops) != 1 || len(d.collected) != tc.wantCollect {
					t.Fatalf("stops = %v, collects = %v", d.stops, d.collected)
				}
			})
		})
	}
}

func TestRemoteCollectionRefreshesTheMapOnlyForRetainedWork(t *testing.T) {
	for _, result := range []RemoteCollectResult{{}, {Branch: "ao/remote", Changes: 2}} {
		f := newRemoteFixture(t)
		f.destination.collectResult = result
		signals := 0
		f.host.emit = func(channel eventchan.Channel, _ any) {
			if channel == eventchan.WorkflowWorktreeRetained {
				signals++
			}
		}
		if err := f.start(t, f.request(1, false)); err != nil {
			t.Fatal(err)
		}
		id := f.destination.onlyDispatchID(t)
		f.destination.finish(id, remoteDoneEnvelope, false)
		if got := f.outcome(t); got.Kind != engine.OutcomeDone {
			t.Fatalf("outcome = %+v", got)
		}
		f.runner.StopRemotes()
		row := f.dispatch(t, id)
		want := 0
		if result.Changes > 0 {
			want = 1
		}
		if row.RetainedChanges != result.Changes || row.RetainedBranch != result.Branch || signals != want {
			t.Fatalf("collect = %+v, signals=%d, dispatch = %+v", result, signals, row)
		}
	}
}
