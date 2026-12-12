package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/workflow/def"
)

const (
	placedComputer = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"
	otherComputer  = "0b8e7d6c-5a4b-4f3e-8d2c-1b0a9f8e7d6c"
)

func TestRunRequestCarriesTheEffectiveComputer(t *testing.T) {
	phase := agentPhase("work", nil, []def.Route{{To: "fan"}})
	phase.Computer = placedComputer
	fan := staticFanOutPhase("fan", 2, nil, []def.Route{{To: "done"}})
	fan.Computer = otherComputer
	fan.FanOut[1].Computer = placedComputer
	workflow := def.Workflow{ID: "placed", Phases: []def.Phase{phase, fan}}
	h := newHarness(t, Config{}, map[string]def.Workflow{"placed": workflow}, []string{"project"}, nil)
	item := testItem("item", "project", "placed", 0)
	if err := h.engine.StartItem(item); err != nil {
		t.Fatal(err)
	}
	if got := h.runner.lastStartFor(t, item.ID); got.Computer != placedComputer || got.Recovery {
		t.Fatalf("phase request computer=%q recovery=%v, want %q fresh", got.Computer, got.Recovery, placedComputer)
	}
	h.runner.complete(t, item.ID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	unit0 := h.runner.startFor(t, unitKey(item.ID, "fan", 1, "fan-unit-0"))
	unit1 := h.runner.startFor(t, unitKey(item.ID, "fan", 1, "fan-unit-1"))
	if unit0.Computer != otherComputer || unit1.Computer != placedComputer {
		t.Fatalf("unit computers = %q, %q; want the fan-out default and the unit's own", unit0.Computer, unit1.Computer)
	}
	for _, unitID := range []string{"fan-unit-0", "fan-unit-1"} {
		h.runner.completeRun(t, unitKey(item.ID, "fan", 1, unitID), Outcome{Kind: OutcomeDone, Envelope: unitDoneEnvelope(unitID)})
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	if join := h.runner.startFor(t, unitKey(item.ID, "fan", 1, "fan-join")); join.Computer != otherComputer {
		t.Fatalf("join computer = %q, want the fan-out default", join.Computer)
	}
}

func TestCallEdgeFreezesItsPlacementOnTheChild(t *testing.T) {
	caller := callerWorkflow("child")
	caller.Phases[1].Computer = placedComputer
	pinned := agentPhase("pinned", nil, []def.Route{{To: "done"}})
	pinned.Computer = otherComputer
	child := childWorkflow("child", agentPhase("work", nil, []def.Route{{To: "pinned"}}), pinned)
	h := newCallHarness(t, map[string]def.Workflow{"caller": caller, "child": child}, nil)
	parent := startCaller(t, h)

	run := h.callChild(t, parent, "audit", 1)
	if run.Computer != placedComputer {
		t.Fatalf("child run computer = %q, want the call edge's", run.Computer)
	}
	// The definition source is asked about the child under that placement,
	// so it can refuse a child the placement would put granted work into.
	if got := h.definitions.callComputersFor("child"); len(got) != 1 || got[0] != placedComputer {
		t.Fatalf("call-time resolution placements = %v, want [%s]", got, placedComputer)
	}
	if start := h.runner.lastStartFor(t, run.ID); start.Computer != placedComputer {
		t.Fatalf("child phase computer = %q, want the inherited default", start.Computer)
	}
	h.runner.complete(t, run.ID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	if start := h.runner.lastStartFor(t, run.ID); start.Key.PhaseID != "pinned" || start.Computer != otherComputer {
		t.Fatalf("child's own placement = %s on %q, want pinned on %q", start.Key.PhaseID, start.Computer, otherComputer)
	}
}

func TestCallUnitPassesItsPlacementToItsChild(t *testing.T) {
	fan := staticFanOutPhase("fan", 1, nil, []def.Route{{To: "done"}})
	fan.Computer = otherComputer
	fan.FanOut[0] = def.Unit{ID: "audit", Call: "child", Args: map[string]string{}, Computer: placedComputer}
	workflow := def.Workflow{ID: "units", Phases: []def.Phase{fan}}
	h := newHarness(t, Config{}, map[string]def.Workflow{"units": workflow, "child": childWorkflow("child")}, []string{"project"}, nil)
	if err := h.engine.StartItem(testItem("item", "project", "units", 0)); err != nil {
		t.Fatal(err)
	}
	children, err := h.store.ListWorkItemUnitCallChildren("item", "fan", 1, "audit")
	if err != nil || len(children) != 1 {
		t.Fatalf("unit call children = %+v err=%v", children, err)
	}
	if children[0].Computer != placedComputer {
		t.Fatalf("unit call child computer = %q, want the unit's", children[0].Computer)
	}
	if got := h.definitions.callComputersFor("child"); len(got) != 1 || got[0] != placedComputer {
		t.Fatalf("call-time resolution placements = %v, want [%s]", got, placedComputer)
	}
}

// A root started with the definition its starter resolved freezes that
// definition and does not resolve it again, so a disk edit between the
// starter's checks and the freeze cannot change what runs.
func TestARootStartFreezesTheDefinitionItWasGiven(t *testing.T) {
	onDisk := def.Workflow{ID: "flow", Phases: []def.Phase{agentPhase("disk", nil, []def.Route{{To: "done"}})}}
	given := def.Workflow{ID: "flow", Phases: []def.Phase{agentPhase("given", nil, []def.Route{{To: "done"}})}}
	h := newHarness(t, Config{}, map[string]def.Workflow{"flow": onDisk}, []string{"project"}, nil)
	item := testItem("item", "project", "flow", 0)
	if err := h.engine.StartItemDetachedStarts(item, &ResolvedDefinition{Workflow: given}); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	if start := h.runner.lastStartFor(t, item.ID); start.Key.PhaseID != "given" {
		t.Fatalf("the run entered %q, want the given definition's first phase", start.Key.PhaseID)
	}
}

func TestUnreachableComputerParksTypedAndBareResumeTriesAgain(t *testing.T) {
	phase := agentPhase("work", nil, []def.Route{{To: "done"}})
	phase.Computer = placedComputer
	h := newHarness(t, Config{}, map[string]def.Workflow{"placed": {ID: "placed", Phases: []def.Phase{phase}}}, []string{"project"}, nil)
	h.runner.startError = func(request RunRequest) error {
		if request.Recovery {
			return nil
		}
		return fmt.Errorf("%w: Mac mini (%s) is offline", ErrComputerUnavailable, request.Computer)
	}
	item := testItem("item", "project", "placed", 0)
	// The start's failure is the reply: nothing ran, and the caller hears why.
	if err := h.engine.StartItem(item); !errors.Is(err, ErrComputerUnavailable) {
		t.Fatalf("start err = %v, want the computer sentinel", err)
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, item.ID, StateNeedsHuman, ReasonComputerUnavailable)
	parked := h.phaseAttempt(t, item.ID, "work", 1)
	if !strings.Contains(parked.ParkCause, "Mac mini") || !strings.Contains(parked.ParkCause, placedComputer) {
		t.Fatalf("park cause %q does not name the computer", parked.ParkCause)
	}
	if !ContinuableReason(ReasonComputerUnavailable) {
		t.Fatal("computer-unavailable is not continuable")
	}
	if err := h.engine.Resume(item.ID, "", false); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	resumed := h.runner.lastStartFor(t, item.ID)
	if !resumed.Recovery || resumed.Computer != placedComputer || resumed.Key.Attempt != 2 {
		t.Fatalf("resume request = %+v; want a recovery attempt 2 on the same computer", resumed)
	}
	// The note says the phase starts fresh there, not that no turn ever ran.
	if resumed.Feedback == nil || !strings.Contains(resumed.Feedback.Note, "runs on another computer") ||
		strings.Contains(resumed.Feedback.Note, "never started a provider turn") {
		t.Fatalf("resume feedback = %+v", resumed.Feedback)
	}
	requireItemState(t, h.store, item.ID, StateRunning, "")
}

// A placed phase that asked a question has no thread here; the answer starts
// it fresh on its computer with the answer as feedback.
func TestPlacedPhaseQuestionIsAnsweredWithoutALocalThread(t *testing.T) {
	phase := agentPhase("work", nil, []def.Route{{To: "done"}})
	phase.Computer = placedComputer
	h := newHarness(t, Config{}, map[string]def.Workflow{"placed": {ID: "placed", Phases: []def.Phase{phase}}}, []string{"project"}, nil)
	item := testItem("item", "project", "placed", 0)
	if err := h.engine.StartItem(item); err != nil {
		t.Fatal(err)
	}
	h.runner.complete(t, item.ID, Outcome{Kind: OutcomeQuestion, Envelope: questionEnvelope()})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, item.ID, StateNeedsHuman, ReasonQuestion)
	if err := h.engine.Answer(item.ID, "use the main branch"); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	answered := h.runner.lastStartFor(t, item.ID)
	if answered.Computer != placedComputer || answered.Feedback == nil ||
		!strings.Contains(answered.Feedback.Note, "use the main branch") || !strings.Contains(answered.Feedback.Note, "runs on another computer") {
		t.Fatalf("answered request = %+v feedback %+v", answered, answered.Feedback)
	}
	requireItemState(t, h.store, item.ID, StateRunning, "")
}

func TestComputerUnavailableOutcomeParksWithItsDetail(t *testing.T) {
	h := newPauseHarness(t)
	item := testItem("item", "project", "pausable", 0)
	if err := h.engine.StartItem(item); err != nil {
		t.Fatal(err)
	}
	h.runner.complete(t, item.ID, Outcome{
		Kind: OutcomeComputerUnavailable, Detail: "GPU box accepted the phase and has not answered for 2m0s; its outcome is unknown",
	})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, item.ID, StateNeedsHuman, ReasonComputerUnavailable)
	if cause := h.phaseAttempt(t, item.ID, "work", 1).ParkCause; !strings.Contains(cause, "outcome is unknown") {
		t.Fatalf("park cause = %q", cause)
	}
}

func TestUnitRetryIsARecoveryOfItsAttempt(t *testing.T) {
	h := newFanOutHarness(t, 1)
	item := startFanOut(t, h, "fan")
	key := unitKey(item, "work", 1, "work-unit-0")
	if first := h.runner.startFor(t, key); first.Recovery {
		t.Fatal("a unit's first try is a recovery")
	}
	h.runner.completeRun(t, key, Outcome{Kind: OutcomeComputerUnavailable, Detail: "offline"})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, item, StateNeedsHuman, ReasonUnitFailed)
	if err := h.engine.RetryUnit(item, "work-unit-0", ""); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	var retry RunRequest
	for _, start := range h.runner.started() {
		if start.Key == key {
			retry = start
		}
	}
	if retry.UnitAttempt != 2 || !retry.Recovery {
		t.Fatalf("retried unit request = try %d recovery %v", retry.UnitAttempt, retry.Recovery)
	}
}

func TestParkStartFailureMapsTheComputerSentinel(t *testing.T) {
	wrapped := errors.Join(errors.New("dial"), fmt.Errorf("%w: refused", ErrComputerUnavailable))
	if !errors.Is(wrapped, ErrComputerUnavailable) {
		t.Fatal("sentinel lost through a join")
	}
}

// A late completion from a unit's earlier try never settles its retry: the
// retry keeps running until its own outcome arrives.
func TestAStaleUnitTryNeverSettlesItsRetry(t *testing.T) {
	h := newFanOutHarness(t, 1)
	item := startFanOut(t, h, "fan")
	key := unitKey(item, "work", 1, "work-unit-0")
	h.runner.mu.Lock()
	firstTry := h.runner.callbacks[runMapKey(key)]
	h.runner.mu.Unlock()
	firstTry(Outcome{Kind: OutcomeComputerUnavailable, Detail: "offline"})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.RetryUnit(item, "work-unit-0", ""); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	// The first try's settlement arrives late, after the retry started.
	firstTry(Outcome{Kind: OutcomeDone, Envelope: unitDoneEnvelope("work-unit-0")})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	units, err := h.store.ListWorkItemPhaseUnits(item, "work", 1)
	if err != nil || len(units) == 0 {
		t.Fatalf("units = %+v err=%v", units, err)
	}
	for _, unit := range units {
		if unit.UnitID == "work-unit-0" && unit.Status != "running" {
			t.Fatalf("a stale try settled the retry: %+v", unit)
		}
	}
	h.runner.completeRun(t, key, Outcome{Kind: OutcomeDone, Envelope: unitDoneEnvelope("work-unit-0")})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	units, _ = h.store.ListWorkItemPhaseUnits(item, "work", 1)
	for _, unit := range units {
		if unit.UnitID == "work-unit-0" && unit.Status != "done" {
			t.Fatalf("the retry's own outcome did not settle it: %+v", unit)
		}
	}
}

// A question a placed join asked is answered like a placed phase's: the join
// has no thread here, so it starts fresh on its computer with the answer.
func TestPlacedJoinQuestionIsAnsweredWithoutALocalThread(t *testing.T) {
	fan := staticFanOutPhase("fan", 1, nil, []def.Route{{To: "done"}})
	fan.Join.Computer = placedComputer
	h := newHarness(t, Config{}, map[string]def.Workflow{"placed": {ID: "placed", Phases: []def.Phase{fan}}}, []string{"project"}, nil)
	item := testItem("item", "project", "placed", 0)
	if err := h.engine.StartItem(item); err != nil {
		t.Fatal(err)
	}
	h.runner.completeRun(t, unitKey(item.ID, "fan", 1, "fan-unit-0"), Outcome{Kind: OutcomeDone, Envelope: unitDoneEnvelope("fan-unit-0")})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	joinKey := unitKey(item.ID, "fan", 1, "fan-join")
	h.runner.completeRun(t, joinKey, Outcome{Kind: OutcomeQuestion, Envelope: questionEnvelope()})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, item.ID, StateNeedsHuman, ReasonQuestion)
	if err := h.engine.Answer(item.ID, "merge them in order"); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	join := h.runner.startFor(t, joinKey)
	if join.Computer != placedComputer || join.UnitAttempt != 2 || join.Feedback == nil ||
		!strings.Contains(join.Feedback.Note, "merge them in order") {
		t.Fatalf("answered join = try %d on %q feedback %+v", join.UnitAttempt, join.Computer, join.Feedback)
	}
}
