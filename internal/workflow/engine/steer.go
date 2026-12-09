package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
)

// Steering a turn that is in flight.
//
// `Guide` leaves an instruction for the run's next fresh phase entry and never
// touches a running turn. `Steer` is the live half: it hands one instruction to
// the provider turn that is running now, through the provider's own mid-turn
// input (Codex `turn/steer`), so the turn takes it in before it ends and still
// ends with its envelope.
//
// The work is split across two owners on purpose. The command loop decides
// WHAT to steer: it reads the run row and the resident attempt in one turn of
// the loop, so the state a target was chosen from is a state that existed, and
// every refusal that depends on run state (terminal, parked on a person, a
// call or tool phase, an unknown unit) is decided there. The runner decides
// WHETHER the turn takes it: delivery is a provider round-trip that must not
// stall every other run, so it happens off the loop, under the attempt's send
// lock, which is the same fence every other send to that turn passes through.
// A target whose attempt ended between the two is reported as missed, never
// delivered and never silently dropped.
//
// The author is stamped here, as `Guide` stamps it: the entry is quoted into a
// live prompt as data, and "a human said this" is the claim worth forging.

// SteerOutcome is what happened to one steer target.
type SteerOutcome string

const (
	// SteerDeliveredLive: the running turn accepted the instruction.
	SteerDeliveredLive SteerOutcome = "delivered_live"
	// SteerMissedTurnEnded: the turn had already ended when the steer arrived,
	// so nothing was delivered.
	SteerMissedTurnEnded SteerOutcome = "missed_turn_ended"
	// SteerQueuedAsGuide: the turn had ended and the caller asked for the
	// instruction to wait for the run's next fresh phase entry instead.
	SteerQueuedAsGuide SteerOutcome = "queued_as_guide"
	// SteerParkedNeedsHuman: the run is parked; a steer never settles a park.
	SteerParkedNeedsHuman SteerOutcome = "parked_needs_human"
	// SteerNotSteerable: nothing running here can take mid-turn input.
	SteerNotSteerable SteerOutcome = "not_steerable"
	// SteerFailed: the delivery itself failed, or its result is unknown.
	SteerFailed SteerOutcome = "error"
)

// SteerMixed is the report-level outcome when targets ended differently.
const SteerMixed SteerOutcome = "mixed"

// SteerRequest is what a caller may ask. UnitIDs and AllUnits select fan-out
// units and are refused on a single-shape phase; By and ByRun come from the
// caller's credential, never from its text.
type SteerRequest struct {
	Text            string
	By              GuidanceAuthor
	ByRun           string
	UnitIDs         []string
	AllUnits        bool
	FallbackToGuide bool
}

// SteerDelivery is the runner's answer for one target.
type SteerDelivery struct {
	Outcome SteerOutcome
	// Detail says why a target was not delivered, in words the caller can act
	// on. Empty for a delivery.
	Detail string
}

// SteerTurn is the runner's snapshot of the turn an element is running,
// taken in the command loop when the steer is planned. Turn is the runner's
// own identity for that turn; delivery reaches it and no other, so an element
// that rolled over to a new turn (a retry, an envelope correction) while
// another target was being delivered is a miss, not a steer into a turn the
// caller never saw. Refused carries the runner's answer when it already knows
// no delivery is possible.
type SteerTurn struct {
	Key     RunKey
	Turn    uint64
	Refused SteerDelivery
}

// SteerTarget is one element the steer was aimed at and what happened to it.
type SteerTarget struct {
	PhaseID string       `json:"phaseId"`
	Attempt int          `json:"attempt"`
	UnitID  string       `json:"unitId,omitempty"`
	Outcome SteerOutcome `json:"outcome"`
	Detail  string       `json:"detail,omitempty"`
}

// SteerSkippedUnit is a unit an `all units` steer did not aim at because it is
// not running, with the status that says why.
type SteerSkippedUnit struct {
	UnitID string `json:"unitId"`
	Status string `json:"status"`
}

// SteerReport is the whole answer.
type SteerReport struct {
	ItemID  string `json:"itemId"`
	State   State  `json:"state"`
	Reason  Reason `json:"reason,omitempty"`
	PhaseID string `json:"phaseId,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	// Outcome is the targets' shared outcome, or SteerMixed.
	Outcome SteerOutcome       `json:"outcome"`
	Targets []SteerTarget      `json:"targets"`
	Skipped []SteerSkippedUnit `json:"skipped,omitempty"`
	// Question is the parked question's text, so a caller can answer it with
	// run_resolve instead of steering at it.
	Question string `json:"question,omitempty"`
	// Entry is the stamped instruction as it was offered to each target.
	Entry GuidanceEntry `json:"entry"`
	// Guidance is the slot after a fallback queued the entry.
	Guidance *GuidanceState `json:"guidance,omitempty"`
	// GuideError is why a requested fallback could not queue the entry.
	GuideError string `json:"guideError,omitempty"`
}

// steerPlan is the command loop's half: the run-level facts, the stamped
// entry, and the targets the runner is asked to deliver to. A target with an
// outcome already set was decided by the loop and is never sent.
type steerPlan struct {
	report  SteerReport
	targets []steerPlanTarget
}

type steerPlanTarget struct {
	key     RunKey
	decided SteerDelivery
	turn    SteerTurn
}

// Steer delivers one instruction to the turn or turns a running run has in
// flight, and reports each target's outcome. Run-level refusals (a parked or
// terminal run) are answers, not errors; a malformed request or a unit target
// the phase cannot honour is an error.
func (e *Engine) Steer(ctx context.Context, itemID string, request SteerRequest) (SteerReport, error) {
	text := strings.TrimSpace(request.Text)
	if text == "" {
		return SteerReport{}, fmt.Errorf("steer run %q: steer text cannot be empty", itemID)
	}
	if len(text) > MaxGuidanceEntryBytes {
		return SteerReport{}, fmt.Errorf(
			"steer run %q: this steer is %d bytes; one steer may be at most %d. Say the correction in a sentence",
			itemID, len(text), MaxGuidanceEntryBytes)
	}
	if request.By != GuidanceByHuman && request.By != GuidanceByPhase {
		return SteerReport{}, fmt.Errorf("steer run %q: steer author must be %q or %q", itemID, GuidanceByHuman, GuidanceByPhase)
	}
	if request.AllUnits && len(request.UnitIDs) > 0 {
		return SteerReport{}, fmt.Errorf("steer run %q: name units or ask for all units, not both", itemID)
	}
	request.Text = text
	plan := &steerPlan{}
	if err := e.request(steerPlanCommand{itemID: itemID, request: request, result: plan}); err != nil {
		return SteerReport{}, err
	}
	report := plan.report
	missed := false
	for _, target := range plan.targets {
		delivery := target.decided
		if delivery.Outcome == "" {
			delivery = e.runner.Steer(ctx, target.turn, report.Entry)
		}
		if delivery.Outcome == SteerMissedTurnEnded {
			missed = true
		}
		report.Targets = append(report.Targets, SteerTarget{
			PhaseID: target.key.PhaseID, Attempt: target.key.Attempt, UnitID: target.key.UnitID,
			Outcome: delivery.Outcome, Detail: delivery.Detail,
		})
	}
	if missed && request.FallbackToGuide {
		e.steerFallback(itemID, request, &report)
	}
	report.Outcome = steerReportOutcome(report.Targets)
	return report, nil
}

// steerFallback queues the entry once for the run's next fresh phase entry
// when any target missed its turn. One entry, however many units missed: the
// slot is read once per phase entry and every unit of that entry renders it.
//
// It is decided in one turn of the command loop against the run as it is
// NOW: a run that parked since the plan (a question, a gate, any park) is
// answered as parked and nothing is queued, because a steer never stands in
// for the decision a park waits on; a run that ended is refused by `guide`
// and the misses stay misses.
func (e *Engine) steerFallback(itemID string, request SteerRequest, report *SteerReport) {
	result := &steerFallbackResult{}
	if err := e.request(steerFallbackCommand{itemID: itemID, request: request, result: result}); err != nil {
		report.GuideError = err.Error()
		return
	}
	if result.parked != nil {
		report.State, report.Reason = result.parked.report.State, result.parked.report.Reason
		report.Question = result.parked.report.Question
		parkedAs := result.parked.targets[0].decided
		for index := range report.Targets {
			if report.Targets[index].Outcome == SteerMissedTurnEnded {
				report.Targets[index].Outcome = parkedAs.Outcome
				report.Targets[index].Detail = parkedAs.Detail
			}
		}
		return
	}
	report.Guidance = &result.guidance
	for index := range report.Targets {
		if report.Targets[index].Outcome == SteerMissedTurnEnded {
			report.Targets[index].Outcome = SteerQueuedAsGuide
		}
	}
}

// steerFallbackResult is the loop's answer to a fallback: the slot after the
// entry was queued, or the park that refused it.
type steerFallbackResult struct {
	guidance GuidanceState
	parked   *steerPlan
}

// fallBackToGuide is the command-loop half of steerFallback.
func (e *Engine) fallBackToGuide(itemID string, request SteerRequest) (steerFallbackResult, error) {
	row, err := e.store.GetWorkItem(itemID)
	if err != nil {
		return steerFallbackResult{}, fmt.Errorf("steer run %q: %w", itemID, err)
	}
	if State(row.State) == StateNeedsHuman && Reason(row.Reason) != ReasonDisposition {
		parked, err := e.planParkedSteer(steerPlan{report: SteerReport{
			ItemID: itemID, State: State(row.State), Reason: Reason(row.Reason),
		}})
		if err != nil {
			return steerFallbackResult{}, err
		}
		return steerFallbackResult{parked: &parked}, nil
	}
	state, err := e.guide(itemID, GuidanceDraft{Text: request.Text, By: request.By, ByRun: request.ByRun})
	if err != nil {
		return steerFallbackResult{}, err
	}
	return steerFallbackResult{guidance: state}, nil
}

func steerReportOutcome(targets []SteerTarget) SteerOutcome {
	if len(targets) == 0 {
		return SteerNotSteerable
	}
	outcome := targets[0].Outcome
	for _, target := range targets[1:] {
		if target.Outcome != outcome {
			return SteerMixed
		}
	}
	return outcome
}

// planSteer is the command-loop half. It reads the row and the resident
// attempt together, so the targets it returns were all live in one state.
func (e *Engine) planSteer(itemID string, request SteerRequest) (steerPlan, error) {
	row, err := e.store.GetWorkItem(itemID)
	if err != nil {
		return steerPlan{}, fmt.Errorf("steer run %q: %w", itemID, err)
	}
	plan := steerPlan{report: SteerReport{
		ItemID: itemID, State: State(row.State), Reason: Reason(row.Reason),
		Entry: GuidanceEntry{Text: request.Text, At: e.timestamp(), By: request.By, ByRun: request.ByRun},
	}}
	switch State(row.State) {
	case StateRunning:
		return e.planRunningSteer(plan, request)
	case StateNeedsHuman:
		return e.planParkedSteer(plan)
	case StateDone, StateFailed, StateCancelled:
	}
	phaseID, attempt, err := e.steerCurrentAttempt(itemID)
	if err != nil {
		return steerPlan{}, err
	}
	plan.decide(RunKey{ItemID: itemID, PhaseID: phaseID, Attempt: attempt}, SteerNotSteerable,
		fmt.Sprintf("the run is %s, so no turn of it will run again", row.State))
	return plan, nil
}

// planParkedSteer answers a parked run. A steer is never an answer to a gate
// or a question: those take run_resolve, which records a decision, and a
// casual instruction must not be mistaken for one.
func (e *Engine) planParkedSteer(plan steerPlan) (steerPlan, error) {
	itemID := plan.report.ItemID
	phases, err := e.store.ListWorkItemPhases(itemID)
	if err != nil {
		return steerPlan{}, fmt.Errorf("steer run %q phases: %w", itemID, err)
	}
	current, _ := currentPhaseAttempt(phases)
	key := RunKey{ItemID: itemID, PhaseID: current.PhaseID, Attempt: current.Attempt}
	reason := plan.report.Reason
	if reason == ReasonDisposition {
		plan.decide(key, SteerNotSteerable,
			"the run is done and awaiting disposition, so no turn of it will run again")
		return plan, nil
	}
	detail := fmt.Sprintf(
		"the run is parked %s and has no turn running; settle the park first (run_status names the call), or leave the instruction for the next phase entry with run_guide",
		reason)
	if reason == ReasonGate {
		detail = "the run is parked on a human gate; decide it with run_resolve (approve or reject), which a steer never does"
	}
	if reason == ReasonQuestion {
		var envelope historyEnvelope
		if len(current.OutputEnvelope) > 0 && decodeJSON(current.OutputEnvelope, &envelope) == nil {
			plan.report.Question = envelope.Question
		}
		detail = "the run is parked on a question; answer it with run_resolve (decision answer), which a steer never does"
	}
	if current.ParkCause != "" {
		detail += "; park cause: " + current.ParkCause
	}
	plan.decide(key, SteerParkedNeedsHuman, detail)
	return plan, nil
}

func (e *Engine) planRunningSteer(plan steerPlan, request SteerRequest) (steerPlan, error) {
	itemID := plan.report.ItemID
	item := e.items[itemID]
	if item == nil || item.phaseID == "" {
		phaseID, attempt, err := e.steerCurrentAttempt(itemID)
		if err != nil {
			return steerPlan{}, err
		}
		plan.decide(RunKey{ItemID: itemID, PhaseID: phaseID, Attempt: attempt}, SteerNotSteerable,
			"the run has no phase attempt in progress")
		return plan, nil
	}
	plan.report.PhaseID, plan.report.Attempt = item.phaseID, item.attempt
	key := RunKey{ItemID: itemID, PhaseID: item.phaseID, Attempt: item.attempt}
	phase, ok := findPhase(item.workflow, item.phaseID)
	if !ok {
		return steerPlan{}, fmt.Errorf("steer run %q: phase %q is not in the run's workflow", itemID, item.phaseID)
	}
	if item.fan != nil {
		return e.planFanOutSteer(plan, item, request)
	}
	if request.AllUnits || len(request.UnitIDs) > 0 {
		return steerPlan{}, fmt.Errorf(
			"steer run %q: phase %q is not a fan-out, so it has no units to name; omit unit_ids and all_units", itemID, item.phaseID)
	}
	switch {
	case phase.IsCall():
		plan.decide(key, SteerNotSteerable, e.callChildrenDetail(
			fmt.Sprintf("phase %q is a call: its work runs in a child run", item.phaseID),
			func() ([]store.WorkItem, error) {
				return e.store.ListWorkItemCallChildren(itemID, item.phaseID, item.attempt)
			}))
	case phase.Driver != def.DriverAgent:
		plan.decide(key, SteerNotSteerable,
			fmt.Sprintf("phase %q runs a deterministic command, which takes no mid-turn input", item.phaseID))
	case item.waiting:
		plan.decide(key, SteerNotSteerable,
			fmt.Sprintf("phase %q is waiting for resource capacity, so its turn has not started", item.phaseID))
	case !item.runnerActive && !item.runnerStarting:
		plan.decide(key, SteerNotSteerable,
			fmt.Sprintf("phase %q has no turn running", item.phaseID))
	default:
		plan.targets = append(plan.targets, steerPlanTarget{key: key})
	}
	return plan, nil
}

// planFanOutSteer resolves unit targets. A fan-out runs several turns at once
// and none of them is "the" turn, so the caller must say which; a steer with
// no selection is refused with the running units listed rather than guessed.
func (e *Engine) planFanOutSteer(plan steerPlan, item *runtimeItem, request SteerRequest) (steerPlan, error) {
	itemID := plan.report.ItemID
	units := item.fan.all()
	if !request.AllUnits && len(request.UnitIDs) == 0 {
		running := make([]string, 0, len(units))
		for _, unit := range units {
			if unit.status == store.WorkItemUnitRunning {
				running = append(running, unit.id)
			}
		}
		if len(running) == 0 {
			return steerPlan{}, fmt.Errorf(
				"steer run %q: phase %q is a fan-out with no unit running right now; name a unit with unit_ids or use all_units once one is", itemID, item.phaseID)
		}
		return steerPlan{}, fmt.Errorf(
			"steer run %q: phase %q is a fan-out; name the units to steer with unit_ids, or set all_units. Running units: %s",
			itemID, item.phaseID, strings.Join(running, ", "))
	}
	if request.AllUnits {
		for _, unit := range units {
			if unit.status != store.WorkItemUnitRunning {
				plan.report.Skipped = append(plan.report.Skipped, SteerSkippedUnit{UnitID: unit.id, Status: unit.status})
				continue
			}
			e.planUnitSteer(&plan, item, unit)
		}
		if len(plan.targets) == 0 {
			plan.decide(RunKey{ItemID: itemID, PhaseID: item.phaseID, Attempt: item.attempt}, SteerNotSteerable,
				fmt.Sprintf("no unit of fan-out phase %q is running", item.phaseID))
		}
		return plan, nil
	}
	seen := make(map[string]bool, len(request.UnitIDs))
	for _, raw := range request.UnitIDs {
		unitID := strings.TrimSpace(raw)
		if unitID == "" || seen[unitID] {
			continue
		}
		seen[unitID] = true
		unit := item.fan.find(unitID)
		if unit == nil {
			ids := make([]string, 0, len(units))
			for _, candidate := range units {
				ids = append(ids, candidate.id)
			}
			sort.Strings(ids)
			return steerPlan{}, fmt.Errorf(
				"steer run %q: phase %q attempt %d has no unit %q; its units are: %s",
				itemID, item.phaseID, item.attempt, unitID, strings.Join(ids, ", "))
		}
		e.planUnitSteer(&plan, item, unit)
	}
	if len(plan.targets) == 0 {
		return steerPlan{}, fmt.Errorf("steer run %q: unit_ids named no unit", itemID)
	}
	return plan, nil
}

func (e *Engine) planUnitSteer(plan *steerPlan, item *runtimeItem, unit *unitRun) {
	key := RunKey{ItemID: item.item.ID, PhaseID: item.phaseID, Attempt: item.attempt, UnitID: unit.id}
	driver, hasDriver := unit.definition.EffectiveDriver()
	switch {
	case unit.status == store.WorkItemUnitTakenOver:
		plan.decide(key, SteerNotSteerable,
			fmt.Sprintf("unit %q was taken over by a person; send to its thread instead", unit.id))
	case unit.status == store.WorkItemUnitDone || unit.status == store.WorkItemUnitFailed ||
		unit.status == store.WorkItemUnitDropped:
		plan.decide(key, SteerMissedTurnEnded,
			fmt.Sprintf("unit %q already ended (%s)", unit.id, unit.status))
	case !hasDriver:
		plan.decide(key, SteerNotSteerable, e.callChildrenDetail(
			fmt.Sprintf("unit %q is a call: its work runs in a child run", unit.id),
			func() ([]store.WorkItem, error) {
				return e.store.ListWorkItemUnitCallChildren(item.item.ID, item.phaseID, item.attempt, unit.id)
			}))
	case driver != def.DriverAgent:
		plan.decide(key, SteerNotSteerable,
			fmt.Sprintf("unit %q runs a deterministic command, which takes no mid-turn input", unit.id))
	case unit.status == store.WorkItemUnitPending || unit.waiting:
		plan.decide(key, SteerNotSteerable,
			fmt.Sprintf("unit %q has not started; its prompt is already composed, so a steer cannot reach it", unit.id))
	default:
		plan.targets = append(plan.targets, steerPlanTarget{key: key})
	}
}

// callChildrenDetail names the child runs a call element is running, which is
// the run a caller should steer instead.
func (e *Engine) callChildrenDetail(prefix string, list func() ([]store.WorkItem, error)) string {
	children, err := list()
	if err != nil {
		return prefix + fmt.Sprintf("; its child runs could not be listed (%v)", err)
	}
	ids := make([]string, 0, len(children))
	for _, child := range children {
		if !isTerminal(State(child.State)) {
			ids = append(ids, child.ID)
		}
	}
	if len(ids) == 0 {
		return prefix + "; no child run is active"
	}
	return prefix + "; steer the child run directly: " + strings.Join(ids, ", ")
}

// steerCurrentAttempt names the attempt a run without a resident one last
// entered, so a refusal still says where the run is.
func (e *Engine) steerCurrentAttempt(itemID string) (string, int, error) {
	phases, err := e.store.ListWorkItemPhases(itemID)
	if err != nil {
		return "", 0, fmt.Errorf("steer run %q phases: %w", itemID, err)
	}
	current, ok := currentPhaseAttempt(phases)
	if !ok {
		return "", 0, nil
	}
	return current.PhaseID, current.Attempt, nil
}

// snapshotSteerTurns asks the runner, in the same turn of the loop that
// chose the targets, which turn each one is running. A target the runner
// already knows it cannot steer is decided here.
func (e *Engine) snapshotSteerTurns(plan *steerPlan) {
	for index := range plan.targets {
		target := &plan.targets[index]
		if target.decided.Outcome != "" {
			continue
		}
		target.turn = e.runner.SteerTurn(target.key)
		if target.turn.Refused.Outcome != "" {
			target.decided = target.turn.Refused
		}
	}
}

func (p *steerPlan) decide(key RunKey, outcome SteerOutcome, detail string) {
	if p.report.PhaseID == "" {
		p.report.PhaseID, p.report.Attempt = key.PhaseID, key.Attempt
	}
	p.targets = append(p.targets, steerPlanTarget{key: key, decided: SteerDelivery{Outcome: outcome, Detail: detail}})
}
