package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
)

// classifyInteractiveResponseError tags a provider-level "this request is no
// longer open" as already-handled at the RPC boundary.
//
// The provider keeps its own request table and refuses a stale id itself, so
// this condition predates several clients — but the client-side filter that
// recognized it matched on the error TEXT, and the transport redacts method
// error text for anything that is not the loopback caller. That filter has
// therefore never worked over the network: a remote client answering a prompt
// the CLI had already cancelled saw an error banner where the desktop saw
// nothing. The typed code crosses the wire intact, so both behave the same.
//
// The wrap keeps the original error, so callers testing for
// provider.ErrStaleInteractiveRequest are unaffected. The failure event is
// still emitted exactly as before — this changes the RPC's classification,
// not the thread's state.
func classifyInteractiveResponseError(err error) error {
	if err == nil || !errors.Is(err, provider.ErrStaleInteractiveRequest) {
		return err
	}
	return fmt.Errorf("%w: %w", transport.ErrAlreadyHandled, err)
}

// claimPrompt is triage.Router.ClaimPrompt; with no router every answer
// passes.
func (a *App) claimPrompt(threadID, requestID string, occurrence provider.PromptOccurrence) (triage.PromptClaim, bool) {
	if a.triageRouter() == nil {
		return triage.PromptClaim{Ref: triage.PromptRef{ThreadID: threadID, RequestID: requestID}}, true
	}
	return a.triageRouter().ClaimPrompt(threadID, requestID, occurrence)
}

// releasePrompt hands a claimed prompt back when the answer never reached
// the provider. Every failure path between the claim and a successful write
// calls it; missing one wedges the prompt open with nobody able to answer
// it.
func (a *App) releasePrompt(claim triage.PromptClaim) {
	if a.triageRouter() == nil {
		return
	}
	a.triageRouter().ReleasePrompt(claim)
}

// ListPendingInteractiveRequests returns live approval and structured-input
// prompts for a thread so a pane that missed the original event can hydrate
// its composer controls.
//
//ao:scope approvals:respond
func (a *App) ListPendingInteractiveRequests(threadID string) (provider.PendingInteractiveRequests, error) {
	snapshot := provider.PendingInteractiveRequests{
		Approvals:  []provider.ApprovalRequest{},
		UserInputs: []provider.UserInputRequest{},
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return snapshot, nil
	}
	if a.triageRouter() == nil {
		return snapshot, nil
	}
	return a.triageRouter().PendingInteractiveRequests(threadID), nil
}

// RespondToApproval forwards an interactive response to the active provider session.
// A tracker write's approval is the app's own, answered to the call that
// waits on it (respondToTrackerWrite): the open prompt's kind says so,
// never the request ID's text.
//
// Several clients render the same prompt, so two of them can answer it. The
// router arbitrates: the loser gets transport.ErrAlreadyHandled and no
// failure event, because nothing failed — the question was answered without
// them, which is the state they wanted. Forwarding both answers would send
// the provider a second response for a request it has already resolved.
//
// ctx is here for the CALLER's identity, not for cancellation: the failure
// events below are stamped with the connection that asked, so the sticky
// banner they raise lands on that screen and not on every other one. The
// generated TS bindings strip a leading ctx, so the wire signature is
// unchanged.
//
// The answer is for the prompt response.Occurrence names, the one the
// client showed (triage.PromptRef), and is written only to the session
// that asked it: a prompt of a session that no longer holds the thread was
// handled by that session's end, and a later prompt under the same request
// id, in that session or a replacement, is not the one answered. Zero, from
// a client that predates the occurrence, answers the prompt open under
// response.RequestID.
//
//ao:scope approvals:respond
func (a *App) RespondToApproval(ctx context.Context, threadID string, response provider.ApprovalResponse) error {
	who := clientOf(ctx)
	claim, claimed := a.claimPrompt(threadID, response.RequestID, response.Occurrence)
	if !claimed {
		return fmt.Errorf("approval %s: %w", response.RequestID, transport.ErrAlreadyHandled)
	}
	if claim.Kind == triage.ApprovalKindTrackerWrite {
		return a.respondToTrackerWrite(threadID, claim, response)
	}
	sess, ok := a.sessionManager().get(threadID)
	if claim.SessionToken != "" && (!ok || sess.Token != claim.SessionToken) {
		a.releasePrompt(claim)
		return fmt.Errorf("approval %s of an ended session: %w", response.RequestID, transport.ErrAlreadyHandled)
	}
	if !ok {
		err := fmt.Errorf("no active session for thread %s", threadID)
		a.releasePrompt(claim)
		a.emitApprovalFailure(who, threadID, response.RequestID, err)
		return err
	}

	providerSess := sess.ProviderSession()
	if providerSess == nil {
		err := fmt.Errorf("session has no provider")
		a.releasePrompt(claim)
		a.emitApprovalFailure(who, threadID, response.RequestID, err)
		return err
	}
	// Approval responses write to provider stdin; stamp activity
	// before the write so the idle reaper can't tear down a session
	// the user just answered a permission prompt on. The follow-up
	// EventApprovalResolved bumps again via sessionEventHandler — this
	// guards the window before that lands.
	sess.Liveness.BumpActivity(time.Now())
	// Detached from ctx: the RPC's context ends when the answer is written
	// back, and abandoning a stdin write half-done would leave the provider
	// holding a torn response to a prompt it is still waiting on.
	if err := providerSess.RespondToApproval(context.WithoutCancel(ctx), response); err != nil {
		// The write never reached the provider, so the prompt is still
		// open. Give the claim back or no client could ever answer it.
		a.releasePrompt(claim)
		a.emitApprovalFailure(who, threadID, response.RequestID, err)
		return classifyInteractiveResponseError(err)
	}

	decision := provider.NormalizeApprovalDecision(response)
	// Forward updatedInput through the resolution event so triage can
	// refresh the tool_call summary to reflect the MODIFIED input on an
	// "amended" decision (spec invariant: an amended tool row shows the
	// input that will actually run, not the original).
	var updatedInput json.RawMessage
	if len(response.UpdatedInput) > 0 {
		updatedInput = response.UpdatedInput
	}
	a.emitApprovalResolution(threadID, claim.Ref.Occurrence, response.RequestID, decision, updatedInput)
	return nil
}

// RespondToUserInput forwards structured answers to the active provider session.
//
// Arbitrated the same way as RespondToApproval: a form two screens can both
// submit is answered once, and the second submitter is told it arrived second
// rather than handed a failure.
//
//ao:scope approvals:respond
func (a *App) RespondToUserInput(ctx context.Context, threadID string, response provider.UserInputResponse) error {
	who := clientOf(ctx)
	claim, claimed := a.claimPrompt(threadID, response.RequestID, response.Occurrence)
	if !claimed {
		return fmt.Errorf("user input %s: %w", response.RequestID, transport.ErrAlreadyHandled)
	}
	sess, ok := a.sessionManager().get(threadID)
	if claim.SessionToken != "" && (!ok || sess.Token != claim.SessionToken) {
		a.releasePrompt(claim)
		return fmt.Errorf("user input %s of an ended session: %w", response.RequestID, transport.ErrAlreadyHandled)
	}
	if !ok {
		err := fmt.Errorf("no active session for thread %s", threadID)
		a.releasePrompt(claim)
		a.emitUserInputFailure(who, threadID, response.RequestID, err)
		return err
	}

	providerSess := sess.ProviderSession()
	if providerSess == nil {
		err := fmt.Errorf("session has no provider")
		a.releasePrompt(claim)
		a.emitUserInputFailure(who, threadID, response.RequestID, err)
		return err
	}
	// Same rationale as RespondToApproval: bump before stdin write so
	// the reaper doesn't kill a session mid-structured-input round-trip.
	sess.Liveness.BumpActivity(time.Now())
	// Detached for the same reason as RespondToApproval.
	if err := providerSess.RespondToUserInput(context.WithoutCancel(ctx), response); err != nil {
		// The form is still open; hand the claim back (see RespondToApproval).
		a.releasePrompt(claim)
		a.emitUserInputFailure(who, threadID, response.RequestID, err)
		return classifyInteractiveResponseError(err)
	}

	decision := "answered"
	if response.Decision == "decline" || response.Decision == "cancel" {
		decision = "declined"
	}
	a.emitUserInputResolution(threadID, claim.Ref.Occurrence, response.RequestID, decision, response.Answers)
	return nil
}

// emitApprovalResolution resolves the prompt occurrence names, or the one
// open under requestID when it is zero, as answered by this app.
func (a *App) emitApprovalResolution(threadID string, occurrence provider.PromptOccurrence, requestID, decision string, updatedInput json.RawMessage) {
	metaFields := map[string]any{
		"requestId": requestID,
		"decision":  decision,
	}
	if len(updatedInput) > 0 {
		metaFields["updatedInput"] = updatedInput
	}
	meta, _ := json.Marshal(metaFields)
	evt := provider.ProviderEvent{
		Kind:      provider.EventApprovalResolved,
		ThreadID:  threadID,
		ItemID:    requestID,
		Meta:      meta,
		Timestamp: time.Now(),

		PromptOccurrence: occurrence,
	}
	// Handle (not HandleSynthetic) is deliberate here and in
	// emitUserInputResolution: both are reachable only with a live
	// registered session (the bindings error out at sessionManager().get
	// first), and a live session implies the stopped marker was cleared
	// at start.
	if a.triageRouter() != nil {
		if err := a.triageRouter().Handle(evt); err != nil {
			log.Printf("respond to approval triage update failed: %v", err)
		}
	} else {
		a.emit(provider.ApprovalChannel.With(provider.ApprovalEvent{
			Action:     "resolve",
			ThreadID:   threadID,
			RequestID:  requestID,
			Decision:   decision,
			Occurrence: occurrence,
		}))
	}
}

// emitApprovalFailure announces that ONE client's answer never reached the
// provider. It carries that client's connection id, because the prompt is
// still open for everybody else and a banner saying otherwise is a lie on
// every screen but the one that tried (see ApprovalEvent.ConnectionID).
func (a *App) emitApprovalFailure(who transport.ClientIdentity, threadID, requestID string, err error) {
	a.emit(provider.ApprovalChannel.With(provider.ApprovalEvent{
		Action:       "fail",
		ThreadID:     threadID,
		RequestID:    requestID,
		Decision:     "failed",
		Detail:       err.Error(),
		ConnectionID: who.ConnectionID,
	}))
}

// emitUserInputResolution is emitApprovalResolution's twin.
func (a *App) emitUserInputResolution(threadID string, occurrence provider.PromptOccurrence, requestID, decision string, answers map[string]provider.UserInputAnswer) {
	meta, _ := json.Marshal(map[string]any{
		"requestId": requestID,
		"decision":  decision,
		"answers":   answers,
	})
	evt := provider.ProviderEvent{
		Kind:      provider.EventUserInputResolved,
		ThreadID:  threadID,
		ItemID:    requestID,
		Meta:      meta,
		Timestamp: time.Now(),

		PromptOccurrence: occurrence,
	}
	if a.triageRouter() != nil {
		if err := a.triageRouter().Handle(evt); err != nil {
			log.Printf("respond to user input triage update failed: %v", err)
		}
	} else {
		a.emit(provider.UserInputChannel.With(provider.UserInputEvent{
			Action:     "resolve",
			ThreadID:   threadID,
			RequestID:  requestID,
			Decision:   decision,
			Occurrence: occurrence,
		}))
	}
}

// emitUserInputFailure is emitApprovalFailure's twin, and carries the
// connection for the same reason.
func (a *App) emitUserInputFailure(who transport.ClientIdentity, threadID, requestID string, err error) {
	a.emit(provider.UserInputChannel.With(provider.UserInputEvent{
		Action:       "fail",
		ThreadID:     threadID,
		RequestID:    requestID,
		Decision:     "failed",
		Detail:       err.Error(),
		ConnectionID: who.ConnectionID,
	}))
}
