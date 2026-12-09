package triage

import (
	"strings"
	"time"

	"agent-overflow/internal/provider"
)

// defaultBackgroundWakeHandoffDelay bounds the handoff between a top-level
// background task completing while a thread has no open turn and the provider
// opening the wake turn that reports the completion. Providers emit the
// completion signal before the wake turn's start frame arrives (10-50 ms on
// Claude, and across event batches on Codex and AGY). Holding rest across this
// window prevents premature settlement of held notify requests; if the
// provider does not wake, expiry triggers a fresh liveness reassessment.
const defaultBackgroundWakeHandoffDelay = 2 * time.Second

// SetBackgroundWakeHandoffDelayForTest overrides the handoff grace duration
// for deterministic tests. Passing a non-positive value disables arming.
func (r *Router) SetBackgroundWakeHandoffDelayForTest(d time.Duration) {
	r.mu.Lock()
	r.delays.backgroundWakeHandoff = d
	r.mu.Unlock()
}

// armBackgroundWakeHandoff opens a bounded handoff lease for a live session
// whose top-level background task just completed while no turn is open.
// Callers invoke this BEFORE persisting the completion sibling or dropping
// in-memory live background state so rest assessment never observes an
// unprotected gap between live background work and the upcoming wake turn.
func (r *Router) armBackgroundWakeHandoff(threadID, sessionToken, detail string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return
	}
	var onChanged func(string)
	r.mu.Lock()
	delay := r.delays.backgroundWakeHandoff
	if delay > 0 && !r.frameRetiredLocked(threadID, sessionToken) {
		st := r.state(threadID)
		if !st.openTurnSet {
			if st.bgWakeHandoffTimer != nil {
				st.bgWakeHandoffTimer.Stop()
			}
			st.bgWakeHandoffGen++
			gen := st.bgWakeHandoffGen
			st.bgWakeHandoffUntil = time.Now().Add(delay).UnixMilli()
			st.bgWakeHandoffDetail = strings.TrimSpace(detail)
			st.bgWakeHandoffTimer = time.AfterFunc(delay, func() {
				r.expireBackgroundWakeHandoff(threadID, gen)
			})
			onChanged = r.backgroundWakeChanged
		}
	}
	r.mu.Unlock()
	if onChanged != nil {
		onChanged(threadID)
	}
}

func (r *Router) expireBackgroundWakeHandoff(threadID string, gen uint64) {
	var onChanged func(string)
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil && st.bgWakeHandoffGen == gen && st.bgWakeHandoffUntil != 0 {
		st.bgWakeHandoffTimer = nil
		st.bgWakeHandoffUntil = 0
		st.bgWakeHandoffDetail = ""
		onChanged = r.backgroundWakeChanged
	}
	r.mu.Unlock()
	if onChanged != nil {
		onChanged(threadID)
	}
}

// clearBackgroundWakeHandoffLocked cancels any active handoff lease on st.
// Caller holds r.mu.
func (st *processBound) clearBackgroundWakeHandoffLocked() bool {
	if st == nil || (st.bgWakeHandoffUntil == 0 && st.bgWakeHandoffTimer == nil) {
		return false
	}
	if st.bgWakeHandoffTimer != nil {
		st.bgWakeHandoffTimer.Stop()
		st.bgWakeHandoffTimer = nil
	}
	st.bgWakeHandoffGen++
	st.bgWakeHandoffUntil = 0
	st.bgWakeHandoffDetail = ""
	return true
}

// stopProcessTimers stops timers owned by processBound before it is dropped or
// replaced. Caller holds r.mu.
func (st *processBound) stopProcessTimers() {
	if st == nil {
		return
	}
	if st.bgWakeHandoffTimer != nil {
		st.bgWakeHandoffTimer.Stop()
		st.bgWakeHandoffTimer = nil
	}
}

// PendingBackgroundWake reports whether threadID is in the bounded handoff
// window waiting for a completed top-level background task to open its wake
// turn, along with the task's summary when available.
func (r *Router) PendingBackgroundWake(threadID string) (string, bool) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil || st.bgWakeHandoffUntil == 0 {
		return "", false
	}
	return st.bgWakeHandoffDetail, true
}

// HasPendingBackgroundWake reports whether threadID has an active background
// completion wake handoff lease.
func (r *Router) HasPendingBackgroundWake(threadID string) bool {
	_, ok := r.PendingBackgroundWake(threadID)
	return ok
}

// isTopLevelTurnOutputEvent reports whether evt represents provider output
// produced during a top-level turn (as opposed to session bookkeeping or a
// subagent's nested stream).
func isTopLevelTurnOutputEvent(evt provider.ProviderEvent) bool {
	if eventParentID(evt) != "" {
		return false
	}
	switch evt.Kind {
	case provider.EventTextDelta,
		provider.EventThinking,
		provider.EventToolStart,
		provider.EventToolComplete,
		provider.EventContentBlockStart,
		provider.EventProposedPlan,
		provider.EventCommandOutput,
		provider.EventCommandResult,
		provider.EventDiff,
		provider.EventCompactBoundary,
		provider.EventTodoUpdate,
		provider.EventTaskCreate,
		provider.EventTaskUpdate,
		provider.EventError:
		return true
	default:
		return false
	}
}

func (r *Router) markOpenTurnHadOutput(threadID, sessionToken string) {
	if r == nil || threadID == "" {
		return
	}
	r.mu.Lock()
	if !r.frameRetiredLocked(threadID, sessionToken) {
		if st := r.threadStateIfPresent(threadID); st != nil && st.openTurnSet {
			st.openTurnHadOutput = true
		}
	}
	r.mu.Unlock()
}
