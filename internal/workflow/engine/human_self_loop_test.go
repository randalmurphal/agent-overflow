package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
)

// A `human:` gate whose reject loops to the gate's own phase: `design` parks
// for approval, approve advances to `implement`, and reject re-enters `design`
// for a revision round. No intermediate phase exists only to host the gate.

func selfLoopWorkflow(reject def.LoopTarget) def.Workflow {
	design := agentPhase("design", nil, []def.Route{{Human: &def.HumanRoute{Approve: "implement", Reject: &reject}}})
	design.Inputs = map[string]def.Variable{
		"design.ok":      {Schema: def.JSONSchema{Type: "boolean"}, Optional: true},
		"history.design": {Schema: def.JSONSchema{Type: "array"}},
	}
	return def.Workflow{ID: "self", Phases: []def.Phase{design, agentPhase("implement", nil, []def.Route{{To: "done"}})}}
}

func startSelfLoop(t *testing.T, config Config, reject def.LoopTarget) (*testHarness, string) {
	t.Helper()
	h := newHarness(t, config, map[string]def.Workflow{"self": selfLoopWorkflow(reject)}, []string{"project"}, nil)
	if err := h.engine.StartItem(testItem("item", "project", "self", 0)); err != nil {
		t.Fatal(err)
	}
	return h, "item"
}

func designKey(attempt int) RunKey {
	return RunKey{ItemID: "item", PhaseID: "design", Attempt: attempt}
}

// parkDesign completes one design attempt, which parks on the human gate.
func parkDesign(t *testing.T, h *testHarness, attempt int) {
	t.Helper()
	h.runner.completeRun(t, designKey(attempt), Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, "item", StateNeedsHuman, ReasonGate)
}

func historyLength(t *testing.T, request RunRequest) int {
	t.Helper()
	entries, ok := request.Vars["history.design"].([]any)
	if !ok {
		t.Fatalf("%s/%d history.design = %#v, want a bound array", request.Key.PhaseID, request.Key.Attempt, request.Vars["history.design"])
	}
	return len(entries)
}

func TestHumanSelfLoopRejectReentersTheGatesOwnPhaseUntilItsBound(t *testing.T) {
	h, item := startSelfLoop(t, Config{}, def.LoopTarget{Loop: "design", Max: def.LiteralBound(2), Feedback: []string{"design.ok"}})

	first := h.runner.startFor(t, designKey(1))
	if _, ok := first.Vars["design.ok"]; ok || historyLength(t, first) != 0 {
		t.Fatalf("attempt 1 vars = %#v, want no own output and empty history", first.Vars)
	}
	parkDesign(t, h, 1)
	if err := h.engine.ResolveHumanGate(item, HumanReject, "tighten the API"); err != nil {
		t.Fatal(err)
	}

	second := h.runner.startFor(t, designKey(2))
	if second.Feedback == nil || second.Feedback.Note != "tighten the API" || second.Feedback.Values["design.ok"] != true {
		t.Fatalf("attempt 2 feedback = %+v, want the note and the gate's own-output feedback", second.Feedback)
	}
	if second.Vars["design.ok"] != true || historyLength(t, second) != 1 {
		t.Fatalf("attempt 2 vars = %#v, want attempt 1's output and history", second.Vars)
	}
	if second.Launch.ReusesThread() {
		t.Fatalf("default reject re-entered warm on %q", second.Launch.ThreadID())
	}
	phases, err := h.store.ListWorkItemPhases(item)
	if err != nil {
		t.Fatal(err)
	}
	decided, ok := phaseAttempt(phases, "design", 1)
	var trace def.GateTrace
	if !ok || decided.Status != "completed" || json.Unmarshal(decided.GateTrace, &trace) != nil {
		t.Fatalf("attempt 1 row = %+v", decided)
	}
	if trace.Decision.Kind != def.DecisionLoop || trace.Decision.Target != "design" || trace.Decision.LoopEdge != "design:0" {
		t.Fatalf("attempt 1 decision = %+v, want the self-loop", trace.Decision)
	}

	parkDesign(t, h, 2)
	if err := h.engine.ResolveHumanGate(item, HumanReject, "again"); err != nil {
		t.Fatal(err)
	}
	parkDesign(t, h, 3)
	err = h.engine.ResolveHumanGate(item, HumanReject, "a third time")
	if err == nil || !strings.Contains(err.Error(), "resume with phase_id design") || !strings.Contains(err.Error(), "approve") {
		t.Fatalf("over-budget reject error = %v, want a refusal naming approve and resume", err)
	}
	if err := h.engine.ResolveHumanGate(item, HumanApprove, ""); err != nil {
		t.Fatal(err)
	}
	if next := h.runner.lastStartFor(t, item); next.Key.PhaseID != "implement" || next.Key.Attempt != 1 {
		t.Fatalf("approve started %+v, want implement attempt 1", next.Key)
	}
}

// A spent self-loop reject has one escape besides approve and cancel: a resume
// naming the gate's own phase, which is its reject target. That entry is from
// outside the cycle and refills the reject bound.
func TestResumeToASpentSelfLoopGatesOwnPhaseRefillsTheRejectBudget(t *testing.T) {
	h, item := startSelfLoop(t, Config{}, def.LoopTarget{Loop: "design", Max: def.LiteralBound(1)})
	parkDesign(t, h, 1)
	if err := h.engine.ResolveHumanGate(item, HumanReject, "once"); err != nil {
		t.Fatal(err)
	}
	parkDesign(t, h, 2)
	if err := h.engine.ResolveHumanGate(item, HumanReject, "twice"); err == nil {
		t.Fatal("a reject past its bound was taken")
	}
	if err := h.engine.Resume(item, "", false); err == nil {
		t.Fatal("a bare resume took the human gate's decision")
	}
	if err := h.engine.Resume(item, "design", false); err != nil {
		t.Fatalf("resume naming the self-loop target: %v", err)
	}
	parkDesign(t, h, 3)
	if err := h.engine.ResolveHumanGate(item, HumanReject, "after a fresh entry"); err != nil {
		t.Fatalf("a refilled reject budget was still refused: %v", err)
	}
	h.runner.startFor(t, designKey(4))
}

// Same-phase resume abandons a gate only where the reject itself re-enters that
// phase and nothing has decided the gate yet.
func TestSamePhaseResumeStaysRefusedOnOtherGates(t *testing.T) {
	t.Run("reject loops to an earlier phase", func(t *testing.T) {
		h := newHarness(t, Config{}, map[string]def.Workflow{"human": humanWorkflow()}, []string{"project"}, nil)
		if err := h.engine.StartItem(testItem("item", "project", "human", 0)); err != nil {
			t.Fatal(err)
		}
		parkAtHumanGate(t, h, "item")
		if err := h.engine.Resume("item", "review", false); err == nil {
			t.Fatal("resume re-entered a gate phase its reject does not target")
		}
	})
	t.Run("step-mode gate", func(t *testing.T) {
		h := newHarness(t, Config{}, map[string]def.Workflow{"step": stepWorkflow()}, []string{"project"}, nil)
		item := testItem("item", "project", "step", 0)
		item.StepMode = true
		if err := h.engine.StartItem(item); err != nil {
			t.Fatal(err)
		}
		h.runner.complete(t, item.ID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
		if err := h.engine.Sync(); err != nil {
			t.Fatal(err)
		}
		requireItemState(t, h.store, item.ID, StateNeedsHuman, ReasonGate)
		if err := h.engine.Resume(item.ID, "first", false); err == nil {
			t.Fatal("resume re-entered a step-mode gate's phase")
		}
	})
	t.Run("self-loop gate already decided", func(t *testing.T) {
		h, item := startSelfLoop(t, Config{}, def.LoopTarget{Loop: "design", Max: def.LiteralBound(1)})
		parkDesign(t, h, 1)
		// The first of ResolveHumanGate's two writes landed alone: the decision
		// belongs to the recorded intervention, not to a resume.
		intervention, err := json.Marshal(HumanIntervention{Decision: HumanApprove})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.UpdateWorkItemPhaseIntervention(item, "design", 1, intervention); err != nil {
			t.Fatal(err)
		}
		if err := h.engine.Resume(item, "design", false); err == nil {
			t.Fatal("resume re-entered a gate that already holds a decision")
		}
	})
}

// `session: continue` on a reject runs the revision round as the next turn of
// the phase's own previous session, carrying the operator's note.
func TestHumanSelfLoopRejectSessionContinueReusesThePhasesThread(t *testing.T) {
	reject := def.LoopTarget{Loop: "design", Max: def.LiteralBound(1), Session: def.SessionContinue}
	t.Run("live thread", func(t *testing.T) {
		h, item := startSelfLoop(t, Config{}, reject)
		seedThread(t, h.store, "design-thread")
		if err := h.store.AttachWorkItemPhaseRun(item, "design", 1, "design-thread", ""); err != nil {
			t.Fatal(err)
		}
		parkDesign(t, h, 1)
		if err := h.engine.ResolveHumanGate(item, HumanReject, "split the module"); err != nil {
			t.Fatal(err)
		}
		second := h.runner.startFor(t, designKey(2))
		if !second.Launch.ReusesThread() || second.Launch.ContinuesThread() || second.Launch.ThreadID() != "design-thread" {
			t.Fatalf("attempt 2 launch = %+v, want a new round on design-thread", second.Launch)
		}
		if second.Feedback == nil || second.Feedback.Note != "split the module" {
			t.Fatalf("attempt 2 feedback = %+v, want the operator's note alone", second.Feedback)
		}
		phases, err := h.store.ListWorkItemPhases(item)
		if err != nil {
			t.Fatal(err)
		}
		decided, _ := phaseAttempt(phases, "design", 1)
		var trace def.GateTrace
		if err := json.Unmarshal(decided.GateTrace, &trace); err != nil || trace.Decision.Session != def.SessionContinue {
			t.Fatalf("attempt 1 decision = %+v (%v), want session continue recorded", trace.Decision, err)
		}
	})
	t.Run("deleted thread", func(t *testing.T) {
		h, item := startSelfLoop(t, Config{}, reject)
		if err := h.store.AttachWorkItemPhaseRun(item, "design", 1, "deleted-thread", ""); err != nil {
			t.Fatal(err)
		}
		parkDesign(t, h, 1)
		if err := h.engine.ResolveHumanGate(item, HumanReject, "split the module"); err != nil {
			t.Fatal(err)
		}
		second := h.runner.startFor(t, designKey(2))
		if second.Launch.ReusesThread() {
			t.Fatalf("attempt 2 reused %q, which no longer exists", second.Launch.ThreadID())
		}
		if second.Feedback == nil || !strings.Contains(second.Feedback.Note, "split the module") ||
			!strings.Contains(second.Feedback.Note, loopContinuationNote) {
			t.Fatalf("attempt 2 feedback = %+v, want the note and the degradation", second.Feedback)
		}
		requireItemState(t, h.store, item, StateRunning, "")
	})
	t.Run("provider context unavailable", func(t *testing.T) {
		h, item := startSelfLoop(t, Config{}, reject)
		seedThread(t, h.store, "design-thread")
		if err := h.store.AttachWorkItemPhaseRun(item, "design", 1, "design-thread", ""); err != nil {
			t.Fatal(err)
		}
		parkDesign(t, h, 1)
		h.runner.startErrs["item/design/2"] = errors.Join(ErrProviderContextUnavailable, errors.New("provider thread missing"))
		if err := h.engine.ResolveHumanGate(item, HumanReject, "split the module"); err != nil {
			t.Fatal(err)
		}
		if err := h.engine.Sync(); err != nil {
			t.Fatal(err)
		}
		restarted := h.runner.startFor(t, designKey(3))
		if restarted.Launch.ReusesThread() {
			t.Fatalf("restart reused %q", restarted.Launch.ThreadID())
		}
		if restarted.Feedback == nil || !strings.Contains(restarted.Feedback.Note, "split the module") ||
			!strings.Contains(restarted.Feedback.Note, loopContinuationNote) {
			t.Fatalf("restart feedback = %+v, want the note and the degradation", restarted.Feedback)
		}
		requireItemState(t, h.store, item, StateRunning, "")
	})
}

// A collaborative fan-out design whose join's envelope parks on the human
// gate: a reject re-expands the fan-out as attempt 2, leaving attempt 1's units
// and their results untouched, and the operator's note reaches every unit and
// the join of the new round.
func TestHumanSelfLoopRejectReentersAFanOutWithoutTouchingThePriorAttempt(t *testing.T) {
	design := staticFanOutPhase("design", 2, nil, []def.Route{{Human: &def.HumanRoute{
		Approve: "implement", Reject: &def.LoopTarget{Loop: "design", Max: def.LiteralBound(1)},
	}}})
	workflow := def.Workflow{ID: "fanself", Phases: []def.Phase{design, agentPhase("implement", nil, []def.Route{{To: "done"}})}}
	h := newHarness(t, Config{}, map[string]def.Workflow{"fanself": workflow}, []string{"project"}, nil)
	item := startFanOut(t, h, "fanself")
	finishRound := func(attempt int) {
		t.Helper()
		for index := 0; index < 2; index++ {
			h.runner.completeRun(t, unitKey(item, "design", attempt, fmt.Sprintf("design-unit-%d", index)),
				Outcome{Kind: OutcomeDone, Envelope: unitDoneEnvelope(fmt.Sprintf("a%d-u%d", attempt, index))})
		}
		if err := h.engine.Sync(); err != nil {
			t.Fatal(err)
		}
		h.runner.completeRun(t, unitKey(item, "design", attempt, "design-join"), Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
		if err := h.engine.Sync(); err != nil {
			t.Fatal(err)
		}
		requireItemState(t, h.store, item, StateNeedsHuman, ReasonGate)
	}
	finishRound(1)
	if err := h.engine.ResolveHumanGate(item, HumanReject, "merge the two proposals"); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		unit := h.runner.startFor(t, unitKey(item, "design", 2, fmt.Sprintf("design-unit-%d", index)))
		if unit.Feedback == nil || unit.Feedback.Note != "merge the two proposals" {
			t.Fatalf("attempt 2 unit %d feedback = %+v, want the operator's note", index, unit.Feedback)
		}
	}
	done := map[string]string{
		"design-unit-0": store.WorkItemUnitDone, "design-unit-1": store.WorkItemUnitDone, "design-join": store.WorkItemUnitDone,
	}
	h.requireUnitStatuses(t, item, "design", 1, done)

	finishRound(2)
	join := h.runner.startFor(t, unitKey(item, "design", 2, "design-join"))
	if join.Feedback == nil || join.Feedback.Note != "merge the two proposals" {
		t.Fatalf("attempt 2 join feedback = %+v, want the operator's note", join.Feedback)
	}
	units, ok := join.Vars[def.UnitsVariable].([]any)
	if !ok || len(units) != 2 {
		t.Fatalf("attempt 2 join units = %#v", join.Vars[def.UnitsVariable])
	}
	for index, entry := range units {
		outputs := entry.(map[string]any)["outputs"].(map[string]any)
		if want := fmt.Sprintf("a2-u%d", index); outputs["value"] != want {
			t.Fatalf("attempt 2 join unit %d value = %v, want %s from its own round", index, outputs["value"], want)
		}
	}
	h.requireUnitStatuses(t, item, "design", 1, done)
	h.requireUnitStatuses(t, item, "design", 2, done)
	if err := h.engine.ResolveHumanGate(item, HumanApprove, ""); err != nil {
		t.Fatal(err)
	}
	if next := h.runner.lastStartFor(t, item); next.Key.PhaseID != "implement" {
		t.Fatalf("approve started %+v, want implement", next.Key)
	}
}

// A reject persisted before a crash is executed on startup with the same
// per-round knobs the live path applies, whether the crash left the run parked
// with the intervention recorded or already running with no next attempt.
func TestStartupExecutesAPersistedSelfLoopRejectWithItsSession(t *testing.T) {
	workflow := selfLoopWorkflow(def.LoopTarget{Loop: "design", Max: def.LiteralBound(2), Session: def.SessionContinue})
	snapshot, err := json.Marshal(Snapshot{Workflow: workflow})
	if err != nil {
		t.Fatal(err)
	}
	trace, err := json.Marshal(def.GateTrace{Decision: def.HumanRejectDecision(
		"design", 0, *workflow.Phases[0].Gate.Routes[0].Human.Reject, 2)})
	if err != nil {
		t.Fatal(err)
	}
	intervention, err := json.Marshal(HumanIntervention{Decision: HumanReject, Note: "persisted note"})
	if err != nil {
		t.Fatal(err)
	}
	for name, parked := range map[string]bool{"parked with intervention": true, "running before re-entry": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Config{}, map[string]def.Workflow{"self": workflow}, []string{"project"}, func(database *store.Store) {
				item := testItem("item", "project", "self", 0)
				item.Snapshot, item.StartedAt = snapshot, 20
				if parked {
					item.State, item.Reason = string(StateNeedsHuman), string(ReasonGate)
				}
				if err := database.CreateWorkItem(item); err != nil {
					t.Fatal(err)
				}
				seedThread(t, database, "design-thread")
				if err := database.CreateWorkItemPhase(store.WorkItemPhase{
					ItemID: item.ID, PhaseID: "design", Attempt: 1, ThreadID: "design-thread",
					InputEnvelope: json.RawMessage(`{"vars":{}}`), OutputEnvelope: doneEnvelope(true),
					GateTrace: trace, Intervention: intervention,
					Status: "completed", StartedAt: 21, EndedAt: 22,
				}); err != nil {
					t.Fatal(err)
				}
			})
			second := h.runner.startFor(t, designKey(2))
			if second.Launch.ThreadID() != "design-thread" || second.Launch.ContinuesThread() {
				t.Fatalf("recovered attempt 2 launch = %+v, want a new round on design-thread", second.Launch)
			}
			if second.Feedback == nil || second.Feedback.Note != "persisted note" {
				t.Fatalf("recovered attempt 2 feedback = %+v", second.Feedback)
			}
			requireItemState(t, h.store, "item", StateRunning, "")
		})
	}
}
