package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"agent-overflow/internal/itemmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflowhost"

	"github.com/google/uuid"
)

// run_steer: one instruction into the turn a run has in flight.
//
// The engine decides the targets and the runner fences delivery to a live
// turn (engine.Steer, workflowhost.Runner.Steer). This file owns the two
// pieces only the App can do: the provider write into the phase thread, and
// who is allowed to ask and whose name goes on the instruction.

// WorkflowAgentSteerRunInput is run_steer's request.
type WorkflowAgentSteerRunInput struct {
	ItemID          string   `json:"itemId"`
	Text            string   `json:"text"`
	UnitIDs         []string `json:"unitIds,omitempty"`
	AllUnits        bool     `json:"allUnits,omitempty"`
	FallbackToGuide bool     `json:"fallbackToGuide,omitempty"`
}

// WorkflowAgentSteerRunResult is what happened, target by target.
type WorkflowAgentSteerRunResult struct {
	ItemID  string `json:"itemId"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
	PhaseID string `json:"phaseId,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	// Outcome is every target's shared outcome, or `mixed`.
	Outcome string                    `json:"outcome"`
	Targets []engine.SteerTarget      `json:"targets"`
	Skipped []engine.SteerSkippedUnit `json:"skipped,omitempty"`
	// Question is the text of the question a parked run is waiting on.
	Question string `json:"question,omitempty"`
	// By is the author the ENGINE stamped from the caller's credential.
	By    string `json:"by"`
	ByRun string `json:"byRun,omitempty"`
	// GuidancePending and DeliversNote are set when fallback_to_guide queued
	// the instruction for the next phase entry.
	GuidancePending int    `json:"guidancePending,omitempty"`
	DeliversNote    string `json:"deliversNote,omitempty"`
	// GuideError is why a requested fallback could not queue it.
	GuideError string `json:"guideError,omitempty"`
}

// workflowAgentSteerRun steers a run's live turn. It takes the start-run
// grant, the same authority as run_guide: it changes what an autonomous
// provider session is told to do.
func (a *App) workflowAgentSteerRun(ctx context.Context, input WorkflowAgentSteerRunInput) (WorkflowAgentSteerRunResult, error) {
	workflowEngine, err := a.requireWorkflowEngine()
	if err != nil {
		return WorkflowAgentSteerRunResult{}, err
	}
	if err := a.authorizeScopedRunAction(ctx, input.ItemID, "steer workflow run"); err != nil {
		return WorkflowAgentSteerRunResult{}, err
	}
	draft := guidanceDraftFor(ctx, input.Text)
	report, err := workflowEngine.Steer(ctx, input.ItemID, engine.SteerRequest{
		Text: draft.Text, By: draft.By, ByRun: draft.ByRun,
		UnitIDs: input.UnitIDs, AllUnits: input.AllUnits, FallbackToGuide: input.FallbackToGuide,
	})
	if err != nil {
		return WorkflowAgentSteerRunResult{}, err
	}
	result := WorkflowAgentSteerRunResult{
		ItemID: report.ItemID, State: string(report.State), Reason: string(report.Reason),
		PhaseID: report.PhaseID, Attempt: report.Attempt, Outcome: string(report.Outcome),
		Targets: report.Targets, Skipped: report.Skipped, Question: report.Question,
		By: string(report.Entry.By), ByRun: report.Entry.ByRun, GuideError: report.GuideError,
	}
	if report.Guidance != nil {
		result.GuidancePending = len(report.Guidance.Pending)
		result.DeliversNote = workflowGuidanceNote(*report.Guidance)
	}
	return result, nil
}

// steerWorkflowTurn writes content into the phase thread's running turn
// through the provider's native mid-turn input, and never opens a turn.
//
// Only Codex is steered (workflowhost/steer.go says why the others are not),
// and the check is repeated here so the door is correct for any caller. The
// row follows the Codex steer shape the timeline already knows
// (`RegisterPendingSteerSendWithExpectation`): persisted quietly at the active
// turn under its client id, published when the provider echoes it, and
// retired when the provider definitely refused it, so a steer that never
// reached the turn leaves nothing in the thread.
func (a *App) steerWorkflowTurn(ctx context.Context, threadID, content string) (err error) {
	unlock, err := a.threadLocks().LockCtx(ctx, threadID)
	if err != nil {
		return fmt.Errorf("workflow steer: thread %s: %w", threadID, err)
	}
	defer unlock()
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return fmt.Errorf("workflow steer: load thread: %w", err)
	}
	if thread.Mode != threadmode.ModeWorkflow {
		return fmt.Errorf("workflow steer: thread %s is not a workflow thread", threadID)
	}
	if thread.Provider != string(provider.Codex) {
		return fmt.Errorf("%w: thread %s runs %s", workflowhost.ErrSteerUnsupported, threadID, thread.Provider)
	}
	sess, ok := a.sessionManager().get(threadID)
	if !ok || sess.Codex == nil {
		return workflowhost.ErrSteerNoSession
	}
	a.ensureTriageRouter()
	router := a.triageRouter()

	unlockAllocation := router.LockTurnAllocation(threadID)
	active, found, err := a.store.GetActiveTurn(threadID)
	if err != nil {
		unlockAllocation()
		return fmt.Errorf("workflow steer: inspect active turn: %w", err)
	}
	if !found {
		unlockAllocation()
		return workflowhost.ErrSteerNoActiveTurn
	}
	meta, err := itemmeta.SetPendingFlush("", true)
	if err != nil {
		unlockAllocation()
		return fmt.Errorf("workflow steer: mark row unconfirmed: %w", err)
	}
	now := time.Now().UnixMilli()
	row := store.Item{
		ID: "user:steer:" + uuid.NewString(), ThreadID: threadID, TurnIndex: active.TurnIndex,
		Kind: "user_text", Role: "user", Status: "completed", Summary: content, Meta: meta,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := router.PersistItemQuiet(row, nil); err != nil {
		unlockAllocation()
		return fmt.Errorf("workflow steer: persist row: %w", err)
	}
	clientID, expect := providerSendIdentity(sess, row.ID, row.Meta, "")
	router.RegisterPendingSteerSendWithExpectation(threadID, row.ID, active.TurnIndex, expect)
	unlockAllocation()

	sess.Liveness.BumpActivity(time.Now())
	sendCtx, endSend := a.beginThreadSend(threadID)
	steerCtx, cancel := context.WithCancel(sendCtx)
	stopOnCaller := context.AfterFunc(ctx, cancel)
	steerErr := sess.Codex.Steer(steerCtx, content, provider.SendOptions{
		InteractionMode:     provider.NormalizeInteractionMode(thread.Mode),
		ClientUserMessageID: clientID,
	})
	stopOnCaller()
	cancel()
	endSend()
	if steerErr == nil {
		return nil
	}
	if codex.IsAmbiguousSteer(steerErr) {
		// The frame reached Codex. Its echo may still name the row, so the
		// row and its pending entry stay for it.
		return fmt.Errorf("%w: %w", workflowhost.ErrSteerUnconfirmed, steerErr)
	}
	router.ClearPendingSendForFailure(threadID, row.ID)
	if _, retireErr := a.store.RetireUndeliveredUserRow(threadID, row.ID); retireErr != nil {
		// The steer's outcome stands; the unpublished row it leaves behind is
		// reported here and on the result.
		log.Printf("workflow steer: thread %s: retire the undelivered steer row %s: %v", threadID, row.ID, retireErr)
		steerErr = errors.Join(steerErr, fmt.Errorf("retire the undelivered steer row %s: %w", row.ID, retireErr))
	}
	switch {
	case codex.IsTurnNotSteerable(steerErr):
		return fmt.Errorf("%w: %w", workflowhost.ErrSteerTurnNotSteerable, steerErr)
	case codex.IsNoActiveTurnRace(steerErr):
		return fmt.Errorf("%w: %w", workflowhost.ErrSteerNoActiveTurn, steerErr)
	case errors.Is(steerErr, codex.ErrSessionClosed):
		return fmt.Errorf("%w: %w", workflowhost.ErrSteerNoSession, steerErr)
	}
	return fmt.Errorf("workflow steer: %w", steerErr)
}
