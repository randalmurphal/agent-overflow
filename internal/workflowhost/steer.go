package workflowhost

import (
	"context"
	"errors"
	"fmt"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/workflow/engine"
	workflowrunner "agent-overflow/internal/workflow/runner"
)

// Live steering of a running element's turn: the runner half of
// `engine.Steer`.
//
// The engine chose the target in its command loop; this decides whether the
// turn running for that target takes the instruction. It holds the attempt's
// send lock for the whole decision and delivery, the lock `sendIfActive` and
// `Stop` already serialize on, so no workflow send can open a new turn on the
// thread while a steer is in flight: the only turn a steer can reach is the one
// it checked. The turn may still end on its own during the provider call, and
// the provider is what answers that race (Codex refuses a `turn/steer` whose
// expected turn is no longer active), which comes back as a miss.
//
// Only providers whose mid-turn input is bounded to the running turn are
// steered. Codex `turn/steer` names the turn it joins and is refused once that
// turn ends. Claude Code drains stdin input into the running turn only between
// model calls and otherwise runs it as a NEW turn after the result that
// carries the phase's envelope; the Antigravity (ACP) steer checks for an open
// turn and then opens a fresh one if the turn closed in between. Either would
// leave a turn running on the phase thread after the attempt settled, possibly
// writing to a workspace the next phase already owns, so both are refused as
// not steerable rather than delivered with that risk.

// Sentinels the host's steer door returns, so the runner maps outcomes by type
// and never by message text.
var (
	// ErrSteerNoActiveTurn: the provider reports no turn running to steer.
	ErrSteerNoActiveTurn = errors.New("workflow steer: no active turn")
	// ErrSteerTurnNotSteerable: a turn is running but cannot take input
	// (a Codex review or compaction turn).
	ErrSteerTurnNotSteerable = errors.New("workflow steer: the active turn cannot take input")
	// ErrSteerUnsupported: the thread's provider has no bounded mid-turn input.
	ErrSteerUnsupported = errors.New("workflow steer: the provider cannot steer a running turn")
	// ErrSteerNoSession: the thread has no live provider session.
	ErrSteerNoSession = errors.New("workflow steer: no live provider session")
	// ErrSteerUnconfirmed: the steer was written to the provider and its
	// acknowledgement never arrived, so whether the turn took it is unknown.
	ErrSteerUnconfirmed = errors.New("workflow steer: written but not acknowledged")
)

// steerableProvider reports whether a provider's mid-turn input is bounded to
// the turn it names. See the file comment for why the others are refused.
func steerableProvider(name string) bool {
	return name == string(provider.Codex)
}

// Steer implements `engine.Runner`.
func (r *Runner) Steer(ctx context.Context, key engine.RunKey, entry engine.GuidanceEntry) engine.SteerDelivery {
	runKey := workflowRunKey(key)
	r.mu.Lock()
	attempt := r.runs[runKey]
	_, isTool := r.tools[runKey]
	remote, isRemote := r.remotes[runKey]
	_, starting := r.startProgress[runKey]
	r.mu.Unlock()
	switch {
	case isRemote:
		return notSteerable(fmt.Sprintf(
			"this element runs on %s, and steering a turn on a paired computer is not supported; use run_guide for its next phase entry",
			remote.computerName))
	case isTool:
		return notSteerable("this element runs a deterministic command, which takes no mid-turn input")
	case attempt == nil && starting:
		return notSteerable("this element's session is starting and no turn is running yet")
	case attempt == nil:
		return engine.SteerDelivery{Outcome: engine.SteerMissedTurnEnded,
			Detail: "the turn ended before the steer arrived"}
	}
	if !steerableProvider(attempt.provider) {
		return notSteerable(fmt.Sprintf(
			"provider %q cannot take a steer bounded to the running turn (its mid-turn input can start a new turn after the phase's envelope); use run_guide for the next phase entry",
			attempt.provider))
	}

	attempt.sendMu.Lock()
	defer attempt.sendMu.Unlock()
	r.mu.Lock()
	threadID := attempt.threadID
	var refusal string
	missed := false
	switch {
	case r.runs[runKey] != attempt:
		missed = true
	case r.takeovers[threadID].itemID != "":
		refusal = "a person is taking this thread over; send to the thread instead"
	case attempt.pendingSessionDeath:
		refusal = "the provider session died and the retry ladder owns the next turn"
	case attempt.timerMode == workflowTimerBackoff:
		refusal = "the element is waiting out a provider retry backoff, so no turn is running"
	case !attempt.turnStarted:
		refusal = "no turn is running right now: the element is between turns (starting, or being asked to correct its envelope)"
	}
	r.mu.Unlock()
	if missed {
		return engine.SteerDelivery{Outcome: engine.SteerMissedTurnEnded,
			Detail: "the turn ended before the steer arrived"}
	}
	if refusal != "" {
		return notSteerable(refusal)
	}
	return steerDeliveryFor(r.host.SteerWorkflowTurn(ctx, threadID, workflowrunner.SteerMessage(entry)))
}

// steerDeliveryFor maps the host door's answer. An error that is none of the
// typed ones is a failed delivery reported as such, never as delivered.
func steerDeliveryFor(err error) engine.SteerDelivery {
	switch {
	case err == nil:
		return engine.SteerDelivery{Outcome: engine.SteerDeliveredLive}
	case errors.Is(err, ErrSteerNoActiveTurn):
		return engine.SteerDelivery{Outcome: engine.SteerMissedTurnEnded,
			Detail: "the turn ended before the steer reached the provider"}
	case errors.Is(err, ErrSteerTurnNotSteerable):
		return notSteerable("the running turn cannot take input (a review or a compaction): " + err.Error())
	case errors.Is(err, ErrSteerUnsupported):
		return notSteerable(err.Error())
	case errors.Is(err, ErrSteerNoSession):
		return notSteerable("the element's provider session is not live")
	case errors.Is(err, ErrSteerUnconfirmed):
		return engine.SteerDelivery{Outcome: engine.SteerFailed,
			Detail: "the steer was written to the provider but never acknowledged, so it may or may not have reached the turn; check the phase thread before steering again: " + err.Error()}
	default:
		return engine.SteerDelivery{Outcome: engine.SteerFailed, Detail: "the steer was not delivered: " + err.Error()}
	}
}

func notSteerable(detail string) engine.SteerDelivery {
	return engine.SteerDelivery{Outcome: engine.SteerNotSteerable, Detail: detail}
}
