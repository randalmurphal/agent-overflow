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
// `SteerTurn` runs on the engine's command loop when the steer is planned and
// reads which turn each target is running (`turnToken`). `Steer` then delivers
// to exactly that turn: it holds the attempt's send lock for the whole
// decision and write, the lock `sendIfActive` and `Stop` already serialize
// on, so no workflow send can open a new turn on the thread while a steer is
// in flight, and it refuses as a miss a target whose turn is no longer the
// one planned (ended, or replaced by a retry or an envelope correction while
// another target was being delivered). The turn may still end on its own
// during the provider call, and the provider answers that race: Codex
// refuses a `turn/steer` whose expected turn is no longer active, and the ACP
// steer re-checks its open turn under its own lock after its pre-prompt I/O
// and, once admitted, holds that turn open until the steer's prompt finishes,
// so the turn's single completion (and the envelope it settles on) comes
// after the steered input.
//
// Claude is not steered: Claude Code drains stdin input into a running turn
// only between model calls and otherwise runs it as a NEW turn after the
// result that carries the phase's envelope, which would leave a turn working
// on the phase thread after the attempt settled.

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
// the turn it joins. See the file comment for why Claude is not.
func steerableProvider(name string) bool {
	return name == string(provider.Codex) || name == string(provider.Agy)
}

// SteerTurn implements `engine.Runner`. It runs on the engine's command loop,
// so it takes only the runner lock.
func (r *Runner) SteerTurn(key engine.RunKey) engine.SteerTurn {
	runKey := workflowRunKey(key)
	turn := engine.SteerTurn{Key: key}
	r.mu.Lock()
	defer r.mu.Unlock()
	attempt := r.runs[runKey]
	_, isTool := r.tools[runKey]
	remote, isRemote := r.remotes[runKey]
	_, starting := r.startProgress[runKey]
	switch {
	case isRemote:
		turn.Refused = notSteerable(fmt.Sprintf(
			"this element runs on %s, and steering a turn on a paired computer is not supported; use run_guide for its next phase entry",
			remote.computerName))
	case isTool:
		turn.Refused = notSteerable("this element runs a deterministic command, which takes no mid-turn input")
	case attempt == nil && starting:
		turn.Refused = notSteerable("this element's session is starting and no turn is running yet")
	case attempt == nil:
		turn.Refused = missedTurn("the turn ended before the steer arrived")
	case !steerableProvider(attempt.provider):
		turn.Refused = notSteerable(fmt.Sprintf(
			"provider %q cannot take a steer bounded to the running turn (its mid-turn input can start a new turn after the phase's envelope); use run_guide for the next phase entry",
			attempt.provider))
	default:
		if refusal := r.steerRefusalLocked(attempt); refusal != "" {
			turn.Refused = notSteerable(refusal)
		} else {
			turn.Turn = attempt.turnToken
		}
	}
	return turn
}

// steerRefusalLocked says why an installed attempt has no turn a steer may
// join right now, or nothing. The caller holds r.mu.
func (r *Runner) steerRefusalLocked(attempt *workflowAttempt) string {
	switch {
	case r.takeovers[attempt.threadID].itemID != "":
		return "a person is taking this thread over; send to the thread instead"
	case attempt.pendingSessionDeath:
		return "the provider session died and the retry ladder owns the next turn"
	case attempt.timerMode == workflowTimerBackoff:
		return "the element is waiting out a provider retry backoff, so no turn is running"
	case !attempt.turnStarted:
		return "no turn is running right now: the element is between turns (starting, or being asked to correct its envelope)"
	}
	return ""
}

// Steer implements `engine.Runner`: it delivers to the turn SteerTurn named,
// and to no other.
func (r *Runner) Steer(ctx context.Context, turn engine.SteerTurn, entry engine.GuidanceEntry) engine.SteerDelivery {
	if turn.Refused.Outcome != "" {
		return turn.Refused
	}
	runKey := workflowRunKey(turn.Key)
	r.mu.Lock()
	attempt := r.runs[runKey]
	r.mu.Unlock()
	if attempt == nil {
		return missedTurn("the turn ended before the steer arrived")
	}

	attempt.sendMu.Lock()
	defer attempt.sendMu.Unlock()
	r.mu.Lock()
	threadID := attempt.threadID
	var refusal string
	missed := r.runs[runKey] != attempt || attempt.turnToken != turn.Turn
	if !missed {
		refusal = r.steerRefusalLocked(attempt)
	}
	r.mu.Unlock()
	if missed {
		return missedTurn("the turn the steer was planned for ended before it arrived")
	}
	if refusal != "" {
		return notSteerable(refusal)
	}
	return steerDeliveryFor(r.host.SteerWorkflowTurn(ctx, threadID, workflowrunner.SteerMessage(entry)))
}

// beginTurnLocked gives the attempt's new turn its own token. The caller
// holds r.mu and has just set turnStarted.
func (r *Runner) beginTurnLocked(attempt *workflowAttempt) {
	r.lastTurnToken++
	attempt.turnToken = r.lastTurnToken
}

// steerDeliveryFor maps the host door's answer. An error that is none of the
// typed ones is a failed delivery reported as such, never as delivered.
func steerDeliveryFor(err error) engine.SteerDelivery {
	switch {
	case err == nil:
		return engine.SteerDelivery{Outcome: engine.SteerDeliveredLive}
	case errors.Is(err, ErrSteerNoActiveTurn):
		return missedTurn("the turn ended before the steer reached the provider")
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

func missedTurn(detail string) engine.SteerDelivery {
	return engine.SteerDelivery{Outcome: engine.SteerMissedTurnEnded, Detail: detail}
}

func notSteerable(detail string) engine.SteerDelivery {
	return engine.SteerDelivery{Outcome: engine.SteerNotSteerable, Detail: detail}
}
