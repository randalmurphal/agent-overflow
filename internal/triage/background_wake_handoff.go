package triage

import (
	"strings"
	"time"
)

// defaultBackgroundWakeHandoffDelay bounds the handoff between a top-level
// background task completing (either while idle or unconsumed at turn end) and
// the provider opening the wake turn that reports the completion. Providers
// emit the completion signal before the wake turn's start frame arrives
// (10-50 ms on Claude, and across event batches on Codex and AGY). Holding
// rest across this window prevents premature settlement of held notify
// requests; if the provider does not wake, expiry triggers a fresh liveness
// reassessment.
const defaultBackgroundWakeHandoffDelay = 2 * time.Second

// SetBackgroundWakeHandoffDelayForTest overrides the handoff grace duration
// for deterministic tests. Passing a non-positive value disables arming.
func (r *Router) SetBackgroundWakeHandoffDelayForTest(d time.Duration) {
	r.mu.Lock()
	r.delays.backgroundWakeHandoff = d
	r.mu.Unlock()
}

// noteBackgroundCompletion records a top-level background task completion for
// a live session BEFORE the caller persists the completion sibling or drops
// in-memory live background state.
//
//   - If no turn is open, arms the bounded handoff lease immediately so rest
//     assessment never observes an unprotected gap before the wake turn opens.
//   - If a turn is open and stageMidTurn is true (Claude system/task_notification),
//     records the unconsumed completion keyed by task/launch id; if the model
//     does not consume it mid-turn (Claude isReplay echo), clearOpenTurn
//     promotes it into the timed handoff lease atomically as the turn closes.
//   - If a turn is open and stageMidTurn is false (Codex mailbox delivery or
//     AGY in-turn completion, which are already delivered into the open turn
//     without a separate cascade wake), does not stage a post-turn lease.
func (r *Router) noteBackgroundCompletion(threadID, sessionToken, key, detail string, stageMidTurn bool) {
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
			onChanged = r.armBackgroundWakeHandoffLocked(threadID, st, detail, delay)
		} else if stageMidTurn {
			if st.midTurnBgCompletions == nil {
				st.midTurnBgCompletions = make(map[string]string)
			}
			k := strings.TrimSpace(key)
			if k == "" {
				k = strings.TrimSpace(detail)
			}
			st.midTurnBgCompletions[k] = strings.TrimSpace(detail)
		}
	}
	r.mu.Unlock()
	if onChanged != nil {
		onChanged(threadID)
	}
}

// markMidTurnBackgroundCompletionConsumed clears a mid-turn completion record
// once the provider confirms the running turn consumed its notification (for
// example Claude's isReplay `<task-notification>` echo), so closing that turn
// does not open a spurious handoff lease.
func (r *Router) markMidTurnBackgroundCompletionConsumed(threadID, sessionToken, key string) {
	threadID = strings.TrimSpace(threadID)
	key = strings.TrimSpace(key)
	if r == nil || threadID == "" || key == "" {
		return
	}
	r.mu.Lock()
	if !r.frameRetiredLocked(threadID, sessionToken) {
		if st := r.threadStateIfPresent(threadID); st != nil && len(st.midTurnBgCompletions) > 0 {
			delete(st.midTurnBgCompletions, key)
		}
	}
	r.mu.Unlock()
}

// armBackgroundWakeHandoffLocked starts or refreshes the timed handoff lease
// on st. Caller holds r.mu.
func (r *Router) armBackgroundWakeHandoffLocked(threadID string, st *threadState, detail string, delay time.Duration) func(string) {
	if st == nil || delay <= 0 {
		return nil
	}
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
	return r.backgroundWakeChanged
}

// promoteMidTurnBackgroundCompletionsLocked promotes any unconsumed mid-turn
// background completions into the timed handoff lease as a turn closes.
// Caller holds r.mu.
func (r *Router) promoteMidTurnBackgroundCompletionsLocked(threadID string, st *threadState) func(string) {
	if st == nil || len(st.midTurnBgCompletions) == 0 {
		return nil
	}
	var detail string
	for _, d := range st.midTurnBgCompletions {
		if d != "" {
			detail = d
			break
		}
	}
	clear(st.midTurnBgCompletions)
	if r.delays.backgroundWakeHandoff <= 0 {
		return nil
	}
	return r.armBackgroundWakeHandoffLocked(threadID, st, detail, r.delays.backgroundWakeHandoff)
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

// clearBackgroundWakeHandoffLocked cancels any active handoff lease and
// mid-turn completion records on st. Caller holds r.mu.
func (st *processBound) clearBackgroundWakeHandoffLocked() bool {
	if st == nil {
		return false
	}
	if len(st.midTurnBgCompletions) > 0 {
		clear(st.midTurnBgCompletions)
	}
	if st.bgWakeHandoffUntil == 0 && st.bgWakeHandoffTimer == nil {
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
	if st.scheduleExpiryTimer != nil {
		st.scheduleExpiryTimer.Stop()
		st.scheduleExpiryTimer = nil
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
