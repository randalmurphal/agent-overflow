package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
)

// MaxHumanNoteBytes bounds one operator-authored note (an answer, a gate
// note, a repair instruction) at its write. Exported because the prompt
// renderer's own ceiling is derived from it — see
// `workflowrunner.MaxFeedbackNoteRunes`.
const MaxHumanNoteBytes = 16 * 1024

func (e *Engine) takeOver(itemID string, parkedOnly bool) error {
	item, tracked := e.items[itemID]
	if tracked {
		if State(item.item.State) != StateRunning {
			return fmt.Errorf("take over item %q: invalid state %s", itemID, item.item.State)
		}
		if parkedOnly {
			return fmt.Errorf("take over item %q: %w", itemID, ErrRunActive)
		}
	} else {
		var err error
		item, err = e.loadParked(itemID)
		if err != nil {
			return err
		}
	}
	if item.phaseID == "" || item.attempt < 1 {
		return fmt.Errorf("take over item %q: current phase attempt is missing", itemID)
	}
	var partial json.RawMessage
	if tracked {
		if item.runnerStarting {
			return fmt.Errorf("take over item %q: phase runner is still starting", itemID)
		}
		if item.runnerActive {
			var stopErr error
			partial, stopErr = e.runner.StopForTakeover(e.ctx, RunKey{ItemID: item.item.ID, PhaseID: item.phaseID, Attempt: item.attempt})
			if stopErr != nil {
				return fmt.Errorf("take over item %q: stop live attempt: %w", itemID, stopErr)
			}
			item.runnerActive = false
		}
	}
	intervention, err := json.Marshal(TakeoverIntervention{Kind: TakeoverInterventionKind, At: e.timestamp()})
	if err != nil {
		return fmt.Errorf("take over item %q: encode intervention: %w", itemID, err)
	}
	interventionErr := e.store.UpdateWorkItemPhaseIntervention(itemID, item.phaseID, item.attempt, intervention)
	if tracked {
		teardownErr := e.teardown(item, teardownRequest{
			output: partial, phaseStatus: "parked", nextState: StateNeedsHuman, reason: ReasonTakenOver,
		})
		if interventionErr != nil {
			interventionErr = fmt.Errorf("take over item %q: persist intervention: %w", itemID, interventionErr)
		}
		return errors.Join(interventionErr, teardownErr)
	}
	if interventionErr != nil {
		return fmt.Errorf("take over item %q: persist intervention: %w", itemID, interventionErr)
	}
	endedAt := item.item.EndedAt
	if endedAt == 0 {
		endedAt = e.timestamp()
	}
	if err := e.store.UpdateWorkItemState(itemID, string(StateNeedsHuman), string(ReasonTakenOver), endedAt); err != nil {
		return fmt.Errorf("take over item %q: persist parked state: %w", itemID, err)
	}
	item.item.Reason = string(ReasonTakenOver)
	item.item.EndedAt = endedAt
	e.emitItemStateAt(item, StateNeedsHuman, StateNeedsHuman, ReasonTakenOver)
	return nil
}

func (e *Engine) completeTakeover(itemID string) error {
	item, err := e.loadParked(itemID)
	if err != nil {
		return err
	}
	if Reason(item.item.Reason) != ReasonTakenOver {
		return fmt.Errorf("complete takeover %q: item reason is %q, want %q", itemID, item.item.Reason, ReasonTakenOver)
	}
	phases, err := e.store.ListWorkItemPhases(itemID)
	if err != nil {
		return fmt.Errorf("complete takeover %q phases: %w", itemID, err)
	}
	current, ok := phaseAttempt(phases, item.phaseID, item.attempt)
	if !ok || current.ThreadID == "" {
		return fmt.Errorf("complete takeover %q: parked attempt thread is missing", itemID)
	}
	threadID, err := e.resumableThread(item, current.ThreadID, "complete takeover")
	if err != nil {
		return err
	}
	if threadID == "" {
		return fmt.Errorf("complete takeover %q: the provider session used for the takeover is no longer available", itemID)
	}
	e.noteHumanVerb(LogEventTakeoverComplete, item, threadID, takeoverFinalizeNote)
	return e.continueParkedAttempt(item, threadID, nil, true, "complete takeover")
}

// takeoverFinalizeNote is the whole of what a finalize can be about to do: a
// takeover with no session left is refused above, so this branch always has one.
const takeoverFinalizeNote = "finalizing the takeover on the session it was steered in: dispatching to the runner"

func (e *Engine) answer(itemID, answer string) error {
	if strings.TrimSpace(answer) == "" {
		return fmt.Errorf("answer question %q: answer cannot be empty", itemID)
	}
	if len(answer) > MaxHumanNoteBytes {
		return fmt.Errorf("answer question %q: answer is %d bytes; maximum is %d", itemID, len(answer), MaxHumanNoteBytes)
	}
	item, err := e.loadParked(itemID)
	if err != nil {
		return err
	}
	if Reason(item.item.Reason) != ReasonQuestion {
		return fmt.Errorf("answer question %q: item reason is %q, want %q", itemID, item.item.Reason, ReasonQuestion)
	}
	phases, err := e.store.ListWorkItemPhases(itemID)
	if err != nil {
		return fmt.Errorf("answer question %q phases: %w", itemID, err)
	}
	current, ok := phaseAttempt(phases, item.phaseID, item.attempt)
	placed := ok && current.ThreadID == "" && placedPhase(item)
	if !ok || (current.ThreadID == "" && !placed) {
		return fmt.Errorf("answer question %q: parked attempt thread is missing", itemID)
	}
	threadID := ""
	if !placed {
		if threadID, err = e.resumableThread(item, current.ThreadID, "answer question"); err != nil {
			return err
		}
	}
	feedback := &Feedback{Note: answer}
	switch {
	case placed:
		feedback = appendFeedbackNote(feedback, placedContinuationNote)
	case threadID == "":
		feedback = appendFeedbackNote(feedback, continuationUnavailableNote)
	}
	// Emitted here for the reason noteResume is: the answer has been accepted and
	// the session it will run on is resolved, so this line states what the verb is
	// about to do, before it does any of it. The answer TEXT is deliberately not
	// in it — it is model-facing prose a human authored, it is already persisted
	// as the attempt's feedback, and the engine log carries engine prose only.
	note := answerNote(threadID)
	if placed {
		note = "the phase runs on another computer, which starts it fresh with the answer: dispatching to the runner"
	}
	e.noteHumanVerb(LogEventAnswer, item, threadID, note)
	return e.continueParkedAttempt(item, threadID, feedback, false, "answer question")
}

// answerNote states which of the two continuations the answer is dispatching:
// the parked session's next turn, or the same round reconstructed cold because
// that session is gone. Both are honest about being a dispatch — the runner's
// own outcome is `LogEventRunnerStart`, or a park.
func answerNote(threadID string) string {
	if threadID == "" {
		return "the parked attempt's provider session is unavailable: dispatching the reconstructed round to the runner"
	}
	return "continuing the parked attempt on its own session: dispatching to the runner"
}

// continueParkedAttempt resumes a parked run on the provider session it parked
// on. A single-shape phase re-enters with a fresh attempt. A fan-out instead
// re-runs its join on the existing attempt: the join is the only unit whose
// envelope is the phase's, so a phase-level continuation is always the join's,
// and the work units already produced the results the join exists to
// consolidate — replacing the attempt would throw every one of them away and
// redo it.
//
// `action` names the verb that asked for the continuation ("answer question",
// "complete takeover", "resume item") so a refusal reads as the human's own
// action failing rather than as an internal step they never invoked.
func (e *Engine) continueParkedAttempt(item *runtimeItem, threadID string, feedback *Feedback, finalize bool, action string) error {
	phase, ok := findPhase(item.workflow, item.phaseID)
	if !ok {
		return fmt.Errorf("%s %q: phase %q is absent from snapshot", action, item.item.ID, item.phaseID)
	}
	if phase.EffectiveShape() == def.ShapeFanOut {
		return e.continueFanOutJoin(item, threadID, feedback, finalize, action)
	}
	if threadID == "" && finalize {
		return fmt.Errorf("%s %q: the provider session is no longer available", action, item.item.ID)
	}
	if err := e.transition(item, StateRunning, ""); err != nil {
		return err
	}
	item.feedback = feedback
	item.priorThreadID = threadID
	item.takeoverFinalize = finalize
	item.attempt = 0
	e.items[item.item.ID] = item
	entry := entryContinuation
	if threadID == "" {
		entry = entryRestart
	}
	return e.enterPhase(item, entry)
}

// continueFanOutJoin reopens a parked fan-out attempt and returns its join to
// pending so it runs again on the thread it parked on. It repairs the attempt
// rather than replacing it, the same contract RetryUnit follows.
//
// A fan-out that parked before its join ever ran, or whose work units still rest
// failed or taken over, is refused: there is nothing for a join to consolidate
// yet, and the units are what a human has to decide about first.
func (e *Engine) continueFanOutJoin(item *runtimeItem, threadID string, feedback *Feedback, finalize bool, action string) error {
	if threadID == "" && finalize {
		return fmt.Errorf("%s %q: the provider session is no longer available", action, item.item.ID)
	}
	if err := e.restoreFanOut(item); err != nil {
		return fmt.Errorf("%s %q: %w", action, item.item.ID, err)
	}
	join := item.fan.join
	if join.status == store.WorkItemUnitPending {
		return fmt.Errorf(
			"%s %q: the fan-out parked before its join ran; repair its units instead",
			action, item.item.ID,
		)
	}
	if reason, _ := item.fan.blocked(); reason != "" {
		return fmt.Errorf(
			"%s %q: units of the parked attempt rest %s; retry or drop them first",
			action, item.item.ID, reason,
		)
	}
	if err := e.reopenUnit(item, join, feedback); err != nil {
		return fmt.Errorf("%s %q: reopen join: %w", action, item.item.ID, err)
	}
	// Consumed by startUnitRunner when it launches the join, exactly as
	// startRunner consumes them for a single-shape phase.
	item.priorThreadID = threadID
	item.takeoverFinalize = finalize
	item.entry = entryContinuation
	if threadID == "" {
		item.entry = entryRestart
	}
	return e.resumeRepairedFanOut(item)
}

func (e *Engine) resolveHumanGate(itemID string, choice HumanDecision, note string) error {
	if choice != HumanApprove && choice != HumanReject {
		return fmt.Errorf("resolve human gate %q: decision must be approve or reject", itemID)
	}
	if len(note) > MaxHumanNoteBytes {
		return fmt.Errorf("resolve human gate %q: note is %d bytes; maximum is %d", itemID, len(note), MaxHumanNoteBytes)
	}
	item, err := e.loadParked(itemID)
	if err != nil {
		return err
	}
	if Reason(item.item.Reason) != ReasonGate {
		return fmt.Errorf("resolve human gate %q: item reason is %q, want %q", itemID, item.item.Reason, ReasonGate)
	}
	phase, ok := findPhase(item.workflow, item.phaseID)
	if !ok {
		return fmt.Errorf("resolve human gate %q: phase %q is absent from snapshot", itemID, item.phaseID)
	}
	phases, err := e.store.ListWorkItemPhases(itemID)
	if err != nil {
		return err
	}
	current, ok := phaseAttempt(phases, item.phaseID, item.attempt)
	if !ok || len(current.GateTrace) == 0 {
		return fmt.Errorf("resolve human gate %q: parked phase trace is missing", itemID)
	}
	var trace def.GateTrace
	if err := decodeJSON(current.GateTrace, &trace); err != nil {
		return fmt.Errorf("resolve human gate %q trace: %w", itemID, err)
	}
	vars, _, err := e.variableContext(item, item.currentAttempt(current.OutputEnvelope))
	if err != nil {
		return err
	}
	if trace.Decision.Kind != def.DecisionHuman {
		if item.item.StepMode && stepModeAutomaticDecision(trace.Decision.Kind) && len(current.Intervention) == 0 {
			if choice == HumanReject {
				return fmt.Errorf("resolve human gate %q: step gates support approve; use cancel, resume, or take over", itemID)
			}
			intervention, err := json.Marshal(HumanIntervention{Decision: choice, Note: note})
			if err != nil {
				return err
			}
			phaseStatus := "completed"
			if trace.Decision.Kind == def.DecisionFailed {
				phaseStatus = "failed"
			}
			endedAt := e.timestamp()
			if err := e.store.CompleteWorkItemPhase(
				itemID, item.phaseID, item.attempt, current.OutputEnvelope,
				current.GateTrace, phaseStatus, "", 0, endedAt,
			); err != nil {
				return err
			}
			// Complete the phase before recording approval. If the first write
			// lands alone, approval can be retried. Once intervention exists,
			// startup recovery may safely execute the persisted decision because
			// downstream variable reconstruction can see the completed phase.
			if err := e.store.UpdateWorkItemPhaseIntervention(itemID, item.phaseID, item.attempt, intervention); err != nil {
				return err
			}
			e.emitPhaseState(PhaseEvent{
				ItemID: itemID, PhaseID: item.phaseID, Attempt: item.attempt, Status: phaseStatus,
				OccurredAt: endedAt,
			})
			if err := e.transition(item, StateRunning, ""); err != nil {
				return err
			}
			e.items[itemID] = item
			return e.continueHumanDecision(item, trace.Decision, feedbackFor(vars, trace.Decision.Feedback, note))
		}
		if len(current.Intervention) == 0 {
			// A park: route is the undecidable form on purpose: it declares no
			// approve target and no reject loop, so there is nothing a decision
			// could select. Saying so — and naming both the repair and the
			// construct that IS decidable — is what stops a caller from reading
			// this as a missing verb.
			if trace.Decision.Kind == def.DecisionPark {
				return fmt.Errorf(
					"resolve human gate %q: this gate parked on a park: route (%q), which declares no approve or reject; resume the run to re-enter the phase once the cause is addressed — an approvable park is authored as a human: route",
					itemID, trace.Decision.Target)
			}
			return fmt.Errorf("resolve human gate %q: persisted decision is %q without a human intervention", itemID, trace.Decision.Kind)
		}
		return e.continuePersistedHumanDecision(item, current, trace.Decision, vars)
	}
	if trace.Decision.RouteIndex < 0 || trace.Decision.RouteIndex >= len(phase.Gate.Routes) {
		return fmt.Errorf("resolve human gate %q: persisted decision is not a valid human route", itemID)
	}
	route := phase.Gate.Routes[trace.Decision.RouteIndex]
	if route.Human == nil || route.Human.Reject == nil {
		return fmt.Errorf("resolve human gate %q: route %d has no complete human decision", itemID, trace.Decision.RouteIndex)
	}

	decision := decisionForTarget(route.Human.Approve, trace.Decision.RouteIndex)
	if choice == HumanReject {
		reject := *route.Human.Reject
		edge := def.GateEdgeKey(phase.ID, trace.Decision.RouteIndex)
		phaseContexts, err := e.store.ListWorkItemPhaseContexts(itemID)
		if err != nil {
			return err
		}
		counts, err := loopCounts(itemID, phaseContexts)
		if err != nil {
			return err
		}
		// The reject bound resolves against this attempt's variables under the
		// same rules a loop route's does. A bound that will not resolve is not
		// an exhausted budget: nothing can say how many rejections are left, so
		// the human's action fails loudly and the run stays parked on its gate.
		max, err := reject.Max.Resolve(vars)
		if err != nil {
			return fmt.Errorf("resolve human gate %q: %w", itemID, err)
		}
		if counts[edge] >= max {
			// The reject route has no traversals left. Refused, not converted: the
			// gate declared two verbs, and turning the spent one into a
			// retries-exhausted park would silently take the other away as well —
			// approve is still a live, declared answer to this gate. The run stays
			// parked exactly as it was, gate trace intact.
			return fmt.Errorf(
				"resolve human gate %q: the reject route has spent its bound of %d; approve is still open, a resume with phase_id %s re-enters that phase with refilled loop budgets, and cancel stops the run",
				itemID, max, reject.Loop,
			)
		}
		decision = def.HumanRejectDecision(phase.ID, trace.Decision.RouteIndex, reject, max)
	}
	intervention, err := json.Marshal(HumanIntervention{Decision: choice, Note: note})
	if err != nil {
		return err
	}
	if err := e.store.UpdateWorkItemPhaseIntervention(itemID, item.phaseID, item.attempt, intervention); err != nil {
		return err
	}
	trace.Decision = decision
	encodedTrace, err := json.Marshal(trace)
	if err != nil {
		return err
	}
	// Both remaining outcomes continue the run: an approve takes its declared
	// target, a reject inside its bound takes the loop. A decision that could not
	// be taken returned above, leaving the attempt parked.
	endedAt := e.timestamp()
	if err := e.store.CompleteWorkItemPhase(
		itemID, item.phaseID, item.attempt, current.OutputEnvelope,
		encodedTrace, "completed", "", 0, endedAt,
	); err != nil {
		return err
	}
	e.emitPhaseState(PhaseEvent{
		ItemID: itemID, PhaseID: item.phaseID, Attempt: item.attempt, Status: "completed",
		OccurredAt: endedAt,
	})

	if err := e.transition(item, StateRunning, ""); err != nil {
		return err
	}
	e.items[itemID] = item
	return e.continueHumanDecision(item, decision, feedbackFor(vars, decision.Feedback, note))
}

func (e *Engine) recoverPersistedHumanDecision(itemID string) (bool, error) {
	item, err := e.loadParked(itemID)
	if err != nil {
		return false, err
	}
	phases, err := e.store.ListWorkItemPhases(itemID)
	if err != nil {
		return false, err
	}
	current, ok := phaseAttempt(phases, item.phaseID, item.attempt)
	if !ok || len(current.GateTrace) == 0 {
		return false, nil
	}
	var trace def.GateTrace
	if err := decodeJSON(current.GateTrace, &trace); err != nil {
		return false, err
	}
	if trace.Decision.Kind == def.DecisionHuman {
		return false, nil
	}
	if len(current.Intervention) == 0 {
		return false, nil
	}
	vars, _, err := e.variableContext(item, item.currentAttempt(current.OutputEnvelope))
	if err != nil {
		return false, err
	}
	return true, e.continuePersistedHumanDecision(item, current, trace.Decision, vars)
}

// isHumanGate reports whether a gate-parked item waits on a human decision,
// and whether a resume naming the parked phase itself may abandon that gate.
// The second is true only for an undecided `human:` route whose reject loops
// to its own phase: there, re-entering the phase is the reject target, so it is
// the same escape a resume naming an earlier reject target is for any other
// gate, and the one way out once the reject bound is spent.
func (e *Engine) isHumanGate(item *runtimeItem) (isGate, allowsSelfResume bool, err error) {
	phases, err := e.store.ListWorkItemPhases(item.item.ID)
	if err != nil {
		return false, false, err
	}
	current, ok := phaseAttempt(phases, item.phaseID, item.attempt)
	if !ok || len(current.GateTrace) == 0 {
		return false, false, nil
	}
	var trace def.GateTrace
	if err := decodeJSON(current.GateTrace, &trace); err != nil {
		return false, false, err
	}
	isGate = trace.Decision.Kind == def.DecisionHuman ||
		item.item.StepMode && stepModeAutomaticDecision(trace.Decision.Kind) ||
		len(current.Intervention) > 0
	if trace.Decision.Kind == def.DecisionHuman && len(current.Intervention) == 0 {
		route, found := loopRoute(item.workflow, item.phaseID, trace.Decision.RouteIndex)
		allowsSelfResume = found && route.Human != nil && route.Human.Reject != nil &&
			route.Human.Reject.Loop == item.phaseID
	}
	return isGate, allowsSelfResume, nil
}

func (e *Engine) continuePersistedHumanDecision(item *runtimeItem, current store.WorkItemPhase, decision def.RouteDecision, vars map[string]any) error {
	var intervention HumanIntervention
	if len(current.Intervention) > 0 {
		if err := decodeJSON(current.Intervention, &intervention); err != nil {
			return fmt.Errorf("continue human gate %q intervention: %w", item.item.ID, err)
		}
	}
	if err := e.transition(item, StateRunning, ""); err != nil {
		return err
	}
	e.items[item.item.ID] = item
	return e.continueHumanDecision(item, decision, feedbackFor(vars, decision.Feedback, intervention.Note))
}

func (e *Engine) continueHumanDecision(item *runtimeItem, decision def.RouteDecision, feedback *Feedback) error {
	switch decision.Kind {
	case def.DecisionAdvance, def.DecisionLoop:
		// The gate's own phase, captured before the item moves on: it is the
		// coordinate the decision's route index is an index INTO.
		sourcePhaseID := item.phaseID
		item.phaseID = decision.Target
		item.attempt = 0
		item.feedback = feedback
		e.applyLoopRoute(item, decision, sourcePhaseID)
		// The parked phase's locks were released at park time; hand any freed
		// capacity to the longest-waiting phase before re-entering.
		waitingErr := e.startWaiting()
		return errors.Join(waitingErr, e.enterPhase(item, entryFresh))
	case def.DecisionDone:
		return e.transition(item, StateDone, "")
	case def.DecisionFailed:
		return e.transition(item, StateFailed, ReasonCheckFailedGenuine)
	case def.DecisionRetriesExhausted:
		return e.transition(item, StateNeedsHuman, ReasonLoopLimitExhausted)
	case def.DecisionPark, def.DecisionHuman, def.DecisionNoMatch:
		fallthrough
	default:
		return fmt.Errorf("continue human gate %q: unsupported decision %q", item.item.ID, decision.Kind)
	}
}

func decisionForTarget(target string, routeIndex int) def.RouteDecision {
	switch target {
	case "done":
		return def.RouteDecision{Kind: def.DecisionDone, RouteIndex: routeIndex}
	case "failed":
		return def.RouteDecision{Kind: def.DecisionFailed, RouteIndex: routeIndex}
	default:
		return def.RouteDecision{Kind: def.DecisionAdvance, RouteIndex: routeIndex, Target: target}
	}
}

func feedbackFor(vars map[string]any, refs []string, note string) *Feedback {
	if len(refs) == 0 && note == "" {
		return nil
	}
	feedback := &Feedback{Note: note, Values: make(map[string]any, len(refs))}
	for _, ref := range refs {
		if value, ok := def.LookupVariable(vars, ref); ok {
			feedback.Values[ref] = value
		}
	}
	return feedback
}

func phaseAttempt(phases []store.WorkItemPhase, phaseID string, attempt int) (store.WorkItemPhase, bool) {
	for _, phase := range phases {
		if phase.PhaseID == phaseID && phase.Attempt == attempt {
			return phase, true
		}
	}
	return store.WorkItemPhase{}, false
}
