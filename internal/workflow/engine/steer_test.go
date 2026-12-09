package engine

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
)

// Live steering: the engine plans targets in its command loop and hands each to
// the runner, whose answer it reports per target.

func humanSteer(text string) SteerRequest {
	return SteerRequest{Text: text, By: GuidanceByHuman}
}

func steerTargetKeys(calls []steerCall) []RunKey {
	keys := make([]RunKey, 0, len(calls))
	for _, call := range calls {
		keys = append(keys, call.key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].UnitID < keys[j].UnitID })
	return keys
}

// A single-shape agent phase in flight is the plain target: the runner is asked
// for exactly that attempt, with an entry the engine stamped.
func TestSteerDeliversToTheRunningPhaseTurn(t *testing.T) {
	h, itemID := startGuidedRun(t, guidanceWorkflow())

	report, err := h.engine.Steer(context.Background(), itemID, SteerRequest{
		Text: "  prefer the smaller diff  ", By: GuidanceByPhase, ByRun: "supervisor-run",
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := h.runner.steerCalls()
	if len(calls) != 1 || calls[0].key != (RunKey{ItemID: itemID, PhaseID: "work", Attempt: 1}) {
		t.Fatalf("runner steers = %+v, want the work phase's first attempt", calls)
	}
	entry := calls[0].entry
	if entry.Text != "prefer the smaller diff" || entry.By != GuidanceByPhase || entry.ByRun != "supervisor-run" || entry.At == 0 {
		t.Fatalf("steered entry = %+v, want the trimmed text with the caller's stamp", entry)
	}
	if report.Outcome != SteerDeliveredLive || len(report.Targets) != 1 ||
		report.Targets[0] != (SteerTarget{PhaseID: "work", Attempt: 1, Outcome: SteerDeliveredLive}) {
		t.Fatalf("report = %+v", report)
	}
	if report.State != StateRunning || report.PhaseID != "work" || report.Attempt != 1 {
		t.Fatalf("report position = %s %s/%d", report.State, report.PhaseID, report.Attempt)
	}
	// A delivered steer leaves the guidance slot alone and the run running.
	if rows := pendingGuidanceRows(t, h, itemID); len(rows) != 0 {
		t.Fatalf("a delivered steer left guidance: %+v", rows)
	}
	requireItemState(t, h.store, itemID, StateRunning, "")

	// The phase still finishes on its own envelope and the run moves on.
	h.runner.complete(t, itemID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	if last := h.runner.lastStartFor(t, itemID); last.Key.PhaseID != "verify" {
		t.Fatalf("after the steered phase finished the run started %s, want verify", last.Key.PhaseID)
	}
}

// Every malformed request is refused before the loop or the runner sees it.
func TestSteerRefusesRequestsItCannotDeliver(t *testing.T) {
	h, itemID := startGuidedRun(t, guidanceWorkflow())
	for name, request := range map[string]SteerRequest{
		"empty":         humanSteer("  "),
		"oversized":     humanSteer(strings.Repeat("x", MaxGuidanceEntryBytes+1)),
		"no author":     {Text: "steer"},
		"forged author": {Text: "steer", By: "the-operator"},
		"both selectors": {Text: "steer", By: GuidanceByHuman, AllUnits: true,
			UnitIDs: []string{"u"}},
		"units on a single phase": {Text: "steer", By: GuidanceByHuman, UnitIDs: []string{"u"}},
		"all on a single phase":   {Text: "steer", By: GuidanceByHuman, AllUnits: true},
	} {
		if _, err := h.engine.Steer(context.Background(), itemID, request); err == nil {
			t.Fatalf("%s steer was accepted", name)
		}
	}
	if calls := h.runner.steerCalls(); len(calls) != 0 {
		t.Fatalf("a refused steer reached the runner: %+v", calls)
	}
}

// A turn that ended before the steer landed is reported as missed by default,
// so the caller can inspect what the turn did; nothing is queued.
func TestSteerReportsAMissedTurnWithoutQueueingByDefault(t *testing.T) {
	h, itemID := startGuidedRun(t, guidanceWorkflow())
	h.runner.steerAnswer = func(RunKey, GuidanceEntry) SteerDelivery {
		return SteerDelivery{Outcome: SteerMissedTurnEnded, Detail: "the turn ended before the steer arrived"}
	}
	report, err := h.engine.Steer(context.Background(), itemID, humanSteer("use the cache"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerMissedTurnEnded || report.Targets[0].Detail == "" || report.Guidance != nil {
		t.Fatalf("report = %+v, want a reported miss and no guidance", report)
	}
	if rows := pendingGuidanceRows(t, h, itemID); len(rows) != 0 {
		t.Fatalf("a miss without fallback queued guidance: %+v", rows)
	}
}

// With fallback_to_guide, the miss becomes one guidance entry for the next
// fresh phase entry, stamped with the steer's author.
func TestSteerFallsBackToGuidanceWhenAsked(t *testing.T) {
	h, itemID := startGuidedRun(t, guidanceWorkflow())
	h.runner.steerAnswer = func(RunKey, GuidanceEntry) SteerDelivery {
		return SteerDelivery{Outcome: SteerMissedTurnEnded}
	}
	request := humanSteer("use the cache")
	request.FallbackToGuide = true
	report, err := h.engine.Steer(context.Background(), itemID, request)
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerQueuedAsGuide || report.Guidance == nil || len(report.Guidance.Pending) != 1 {
		t.Fatalf("report = %+v, want the miss queued as one guidance entry", report)
	}
	rows := pendingGuidanceRows(t, h, itemID)
	if len(rows) != 1 || rows[0].Text != "use the cache" || rows[0].By != GuidanceByHuman {
		t.Fatalf("pending guidance = %+v", rows)
	}
	// It is delivered at the next fresh phase entry like any guidance.
	h.runner.complete(t, itemID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	verify := h.runner.lastStartFor(t, itemID)
	if verify.Key.PhaseID != "verify" || len(verify.Guidance) != 1 || verify.Guidance[0].Text != "use the cache" {
		t.Fatalf("verify start = %s with guidance %+v", verify.Key.PhaseID, verify.Guidance)
	}
}

// A run that ended between the plan and the fallback is re-read by `Guide`, so
// the fallback is refused there and the miss stays a miss, said out loud.
func TestSteerFallbackIsRefusedWhenTheRunEndedMeanwhile(t *testing.T) {
	workflow := onePhaseWorkflow("single", nil, []def.Route{{To: "done"}})
	h, itemID := startGuidedRun(t, workflow)
	h.runner.steerAnswer = func(RunKey, GuidanceEntry) SteerDelivery {
		h.runner.complete(t, itemID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
		if err := h.engine.Sync(); err != nil {
			t.Fatal(err)
		}
		return SteerDelivery{Outcome: SteerMissedTurnEnded}
	}
	request := humanSteer("one more thing")
	request.FallbackToGuide = true
	report, err := h.engine.Steer(context.Background(), itemID, request)
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerMissedTurnEnded || report.Guidance != nil || !strings.Contains(report.GuideError, "done") {
		t.Fatalf("report = %+v, want the miss kept and the guide refusal reported", report)
	}
}

// A question park is never answered by a steer: the run stays parked, the
// runner is not asked, and the report carries the question for run_resolve.
func TestSteerNeverSettlesAParkedQuestion(t *testing.T) {
	h, itemID := startGuidedRun(t, guidanceWorkflow())
	h.runner.complete(t, itemID, Outcome{Kind: OutcomeQuestion, Envelope: questionEnvelope()})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, itemID, StateNeedsHuman, ReasonQuestion)
	request := humanSteer("yes, go ahead")
	request.FallbackToGuide = true
	report, err := h.engine.Steer(context.Background(), itemID, request)
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerParkedNeedsHuman || report.Question != "Need input" ||
		!strings.Contains(report.Targets[0].Detail, "run_resolve") || report.Targets[0].PhaseID != "work" {
		t.Fatalf("report = %+v", report)
	}
	if calls := h.runner.steerCalls(); len(calls) != 0 {
		t.Fatalf("a parked run's steer reached the runner: %+v", calls)
	}
	if rows := pendingGuidanceRows(t, h, itemID); len(rows) != 0 {
		t.Fatalf("a parked steer queued guidance: %+v", rows)
	}
	requireItemState(t, h.store, itemID, StateNeedsHuman, ReasonQuestion)
}

// A human gate is the same: it takes a decision, not an instruction.
func TestSteerNeverSettlesAHumanGate(t *testing.T) {
	h, itemID := startGuidedRun(t, humanWorkflow())
	parkAtHumanGate(t, h, itemID)
	report, err := h.engine.Steer(context.Background(), itemID, humanSteer("approve it"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerParkedNeedsHuman || !strings.Contains(report.Targets[0].Detail, "human gate") {
		t.Fatalf("report = %+v", report)
	}
	if calls := h.runner.steerCalls(); len(calls) != 0 {
		t.Fatalf("a gated run's steer reached the runner: %+v", calls)
	}
	requireItemState(t, h.store, itemID, StateNeedsHuman, ReasonGate)
}

// A finished run has no turn left.
func TestSteerReportsATerminalRunAsNotSteerable(t *testing.T) {
	workflow := onePhaseWorkflow("single", nil, []def.Route{{To: "done"}})
	h, itemID := startGuidedRun(t, workflow)
	h.runner.complete(t, itemID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	report, err := h.engine.Steer(context.Background(), itemID, humanSteer("late"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerNotSteerable || !strings.Contains(report.Targets[0].Detail, "done") {
		t.Fatalf("report = %+v", report)
	}
	if calls := h.runner.steerCalls(); len(calls) != 0 {
		t.Fatalf("a finished run's steer reached the runner: %+v", calls)
	}
}

// A deterministic command takes no input, so the loop refuses it without
// asking the runner.
func TestSteerRefusesAToolPhase(t *testing.T) {
	workflow := def.Workflow{ID: "tool", Phases: []def.Phase{{
		ID: "check", Driver: def.DriverTool, Check: "test",
		Outputs: map[string]def.Variable{"ok": {Schema: def.JSONSchema{Type: "boolean"}}},
		Gate:    def.Gate{Routes: []def.Route{{To: "done"}}},
	}}}
	h, itemID := startGuidedRun(t, workflow)
	report, err := h.engine.Steer(context.Background(), itemID, humanSteer("faster"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerNotSteerable || !strings.Contains(report.Targets[0].Detail, "deterministic command") {
		t.Fatalf("report = %+v", report)
	}
	if calls := h.runner.steerCalls(); len(calls) != 0 {
		t.Fatalf("a tool phase's steer reached the runner: %+v", calls)
	}
}

// A fan-out has no single turn: with no selection the steer is refused and the
// refusal lists the units that are running.
func TestSteerRefusesAnUntargetedFanOutListingRunningUnits(t *testing.T) {
	h := newFanOutHarness(t, 3)
	h.limitProviderCapacity("project", 3)
	item := startFanOut(t, h, "fan")
	_, err := h.engine.Steer(context.Background(), item, humanSteer("narrower"))
	if err == nil || !strings.Contains(err.Error(), "work-unit-0, work-unit-1, work-unit-2") {
		t.Fatalf("untargeted fan-out steer = %v, want a refusal listing the running units", err)
	}
	if _, err := h.engine.Steer(context.Background(), item, SteerRequest{
		Text: "narrower", By: GuidanceByHuman, UnitIDs: []string{"work-unit-9"},
	}); err == nil || !strings.Contains(err.Error(), `no unit "work-unit-9"`) || !strings.Contains(err.Error(), "work-join") {
		t.Fatalf("unknown unit steer = %v, want a refusal listing the units", err)
	}
	if calls := h.runner.steerCalls(); len(calls) != 0 {
		t.Fatalf("a refused fan-out steer reached the runner: %+v", calls)
	}
}

// One unit, several units: exactly the named running units are steered.
func TestSteerTargetsNamedUnits(t *testing.T) {
	h := newFanOutHarness(t, 3)
	item := startFanOut(t, h, "fan")

	report, err := h.engine.Steer(context.Background(), item, SteerRequest{
		Text: "narrower", By: GuidanceByHuman, UnitIDs: []string{"work-unit-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := steerTargetKeys(h.runner.steerCalls()); !reflect.DeepEqual(got, []RunKey{unitKey(item, "work", 1, "work-unit-1")}) {
		t.Fatalf("steered = %+v", got)
	}
	if report.Outcome != SteerDeliveredLive || report.Targets[0].UnitID != "work-unit-1" {
		t.Fatalf("report = %+v", report)
	}

	h.runner.steers = nil
	report, err = h.engine.Steer(context.Background(), item, SteerRequest{
		Text: "narrower", By: GuidanceByHuman, UnitIDs: []string{"work-unit-0", "work-unit-2", "work-unit-0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Capacity 2 keeps work-unit-2 pending: its prompt is composed and no turn
	// runs, so it is refused without the runner being asked.
	want := []RunKey{unitKey(item, "work", 1, "work-unit-0")}
	if got := steerTargetKeys(h.runner.steerCalls()); !reflect.DeepEqual(got, want) {
		t.Fatalf("steered = %+v, want %+v (a repeated id once, the pending unit never)", got, want)
	}
	if len(report.Targets) != 2 || report.Outcome != SteerMixed ||
		report.Targets[1].UnitID != "work-unit-2" || report.Targets[1].Outcome != SteerNotSteerable ||
		!strings.Contains(report.Targets[1].Detail, "has not started") {
		t.Fatalf("report = %+v", report)
	}
}

// `all_units` steers every running unit and lists the rest as skipped with
// their status; a unit that already finished is never sent to.
func TestSteerAllUnitsSkipsUnitsThatAreNotRunning(t *testing.T) {
	h := newFanOutHarness(t, 3)
	item := startFanOut(t, h, "fan")
	h.runner.completeRun(t, unitKey(item, "work", 1, "work-unit-1"),
		Outcome{Kind: OutcomeDone, Envelope: unitDoneEnvelope("b")})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}

	report, err := h.engine.Steer(context.Background(), item, SteerRequest{Text: "narrower", By: GuidanceByHuman, AllUnits: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []RunKey{unitKey(item, "work", 1, "work-unit-0"), unitKey(item, "work", 1, "work-unit-2")}
	if got := steerTargetKeys(h.runner.steerCalls()); !reflect.DeepEqual(got, want) {
		t.Fatalf("steered = %+v, want only the running units", got)
	}
	skipped := map[string]string{}
	for _, unit := range report.Skipped {
		skipped[unit.UnitID] = unit.Status
	}
	if !reflect.DeepEqual(skipped, map[string]string{"work-unit-1": store.WorkItemUnitDone, "work-join": store.WorkItemUnitPending}) {
		t.Fatalf("skipped = %v", skipped)
	}

	// Naming the finished unit explicitly reports its ended turn as a miss,
	// still without asking the runner, and the fallback queues it once.
	h.runner.steers = nil
	request := SteerRequest{Text: "narrower", By: GuidanceByHuman, UnitIDs: []string{"work-unit-1", "work-unit-0"}, FallbackToGuide: true}
	h.runner.steerAnswer = func(RunKey, GuidanceEntry) SteerDelivery { return SteerDelivery{Outcome: SteerMissedTurnEnded} }
	report, err = h.engine.Steer(context.Background(), item, request)
	if err != nil {
		t.Fatal(err)
	}
	if got := steerTargetKeys(h.runner.steerCalls()); !reflect.DeepEqual(got, []RunKey{unitKey(item, "work", 1, "work-unit-0")}) {
		t.Fatalf("steered = %+v, want only the running unit", got)
	}
	for _, target := range report.Targets {
		if target.Outcome != SteerQueuedAsGuide {
			t.Fatalf("target %+v, want both misses queued", target)
		}
	}
	if rows := pendingGuidanceRows(t, h, item); len(rows) != 1 {
		t.Fatalf("two misses queued %d guidance entries, want one", len(rows))
	}
}

// Mixed answers are reported per target, with the report saying so.
func TestSteerReportsMixedOutcomesPerTarget(t *testing.T) {
	h := newFanOutHarness(t, 2)
	item := startFanOut(t, h, "fan")
	h.runner.steerAnswer = func(key RunKey, _ GuidanceEntry) SteerDelivery {
		if key.UnitID == "work-unit-1" {
			return SteerDelivery{Outcome: SteerNotSteerable, Detail: "between turns"}
		}
		return SteerDelivery{Outcome: SteerDeliveredLive}
	}
	report, err := h.engine.Steer(context.Background(), item, SteerRequest{Text: "narrower", By: GuidanceByHuman, AllUnits: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerMixed || len(report.Targets) != 2 {
		t.Fatalf("report = %+v", report)
	}
}

// A run that parked between the miss and the fallback is answered as parked:
// the fallback never queues guidance onto a question or a gate, which wait
// for run_resolve, not for an instruction.
func TestSteerFallbackNeverQueuesOntoAParkThatHappenedMeanwhile(t *testing.T) {
	cases := []struct {
		name     string
		workflow def.Workflow
		park     func(*testing.T, *testHarness, string)
		reason   Reason
		question string
	}{
		{"question", guidanceWorkflow(), func(t *testing.T, h *testHarness, itemID string) {
			h.runner.complete(t, itemID, Outcome{Kind: OutcomeQuestion, Envelope: questionEnvelope()})
			if err := h.engine.Sync(); err != nil {
				t.Fatal(err)
			}
		}, ReasonQuestion, "Need input"},
		{"human gate", humanWorkflow(), func(t *testing.T, h *testHarness, itemID string) {
			for step := 0; step < 2; step++ {
				h.runner.complete(t, itemID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
				if err := h.engine.Sync(); err != nil {
					t.Fatal(err)
				}
			}
		}, ReasonGate, ""},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			h, itemID := startGuidedRun(t, test.workflow)
			h.runner.steerAnswer = func(RunKey, GuidanceEntry) SteerDelivery {
				test.park(t, h, itemID)
				return SteerDelivery{Outcome: SteerMissedTurnEnded}
			}
			request := humanSteer("use the cache")
			request.FallbackToGuide = true
			report, err := h.engine.Steer(context.Background(), itemID, request)
			if err != nil {
				t.Fatal(err)
			}
			if report.Outcome != SteerParkedNeedsHuman || report.Guidance != nil || report.GuideError != "" ||
				report.State != StateNeedsHuman || report.Reason != test.reason || report.Question != test.question ||
				!strings.Contains(report.Targets[0].Detail, "run_resolve") {
				t.Fatalf("report = %+v, want the park reported and nothing queued", report)
			}
			if rows := pendingGuidanceRows(t, h, itemID); len(rows) != 0 {
				t.Fatalf("the fallback queued guidance onto a park: %+v", rows)
			}
			requireItemState(t, h.store, itemID, StateNeedsHuman, test.reason)
		})
	}
}

// The runner's plan-time answer decides a target the runner already knows it
// cannot steer, and delivery is never attempted for it.
func TestSteerTakesTheRunnersPlanTimeRefusal(t *testing.T) {
	h, itemID := startGuidedRun(t, guidanceWorkflow())
	h.runner.steerTurnAnswer = func(key RunKey) SteerTurn {
		return SteerTurn{Key: key, Refused: SteerDelivery{Outcome: SteerNotSteerable, Detail: "between turns"}}
	}
	report, err := h.engine.Steer(context.Background(), itemID, humanSteer("now"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != SteerNotSteerable || report.Targets[0].Detail != "between turns" {
		t.Fatalf("report = %+v", report)
	}
	if calls := h.runner.steerCalls(); len(calls) != 0 {
		t.Fatalf("a refused target was delivered: %+v", calls)
	}
}
