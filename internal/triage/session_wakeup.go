package triage

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/provider"
)

// handleSessionWakeup records (or clears) the thread's pending harness
// wakeup. The Claude harness holds a ScheduleWakeup timer purely
// in-process (no task lifecycle, no wire traffic until it fires and the
// stored prompt arrives as a fresh user turn) so this per-thread fire
// time and the armed-job list (handleScheduledJobs) are the only state
// anywhere that says "this idle-looking session is scheduled to resume
// itself." The idle-session reaper consults
// PendingWakeupAt before closing a session; killing the process would
// silently kill the timer.
//
// Call-sequence coverage (not just value coverage): a schedule replaces
// any prior pending fire time (the harness keeps one wakeup per loop;
// re-scheduling supersedes), a `{stop:true}` ack arrives as
// ScheduledForUnixMs <= 0 and deletes the entry, an elapsed wakeup is
// cleared when the next turn opens or when its display timer fires, and
// the entry ends with its CLI process on every path (ClearProcessSchedule
// or MarkThreadActive replacement).
func (r *Router) handleSessionWakeup(evt provider.ProviderEvent) error {
	var meta provider.SessionWakeupMeta
	if len(evt.Meta) > 0 {
		if err := json.Unmarshal(evt.Meta, &meta); err != nil {
			return fmt.Errorf("triage: decode session wakeup meta for thread %s: %w", evt.ThreadID, err)
		}
	}
	var notify func(string)
	r.mu.Lock()
	if !r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		if meta.ScheduledForUnixMs <= 0 {
			if st := r.threadStateIfPresent(evt.ThreadID); st != nil && st.pendingWakeupSet {
				st.pendingWakeupAt, st.pendingWakeupSet, st.pendingWakeupLabel = 0, false, ""
				r.armScheduleExpiryTimerLocked(evt.ThreadID, st, time.Now())
				notify = r.sessionScheduleChanged
			}
		} else {
			st := r.state(evt.ThreadID)
			st.pendingWakeupAt = meta.ScheduledForUnixMs
			st.pendingWakeupSet = true
			st.pendingWakeupLabel = strings.TrimSpace(meta.Label)
			r.armScheduleExpiryTimerLocked(evt.ThreadID, st, time.Now())
			notify = r.sessionScheduleChanged
		}
	}
	r.mu.Unlock()
	if notify != nil {
		notify(evt.ThreadID)
	}
	return nil
}

// handleScheduledJobs replaces the thread's list of armed scheduled jobs
// (Claude CronCreate, claude-wire.md §E11). A job, like a ScheduleWakeup
// timer, lives only in the CLI process and fires as a turn the CLI starts
// itself, so killing an idle-looking session would silently cancel it.
// The provider sends the FULL list whenever it changes, each job with the
// next match time and latest time it can fire: a create, a delete, a CronList
// and every fire (which moves a recurring job's deadline forward and releases
// a fired one-shot). An empty list clears the record, and the record ends
// with its CLI process like pendingWakeupAt (ClearProcessSchedule or
// MarkThreadActive replacement).
func (r *Router) handleScheduledJobs(evt provider.ProviderEvent) error {
	var meta provider.ScheduledJobsMeta
	if len(evt.Meta) > 0 {
		if err := json.Unmarshal(evt.Meta, &meta); err != nil {
			return fmt.Errorf("triage: decode scheduled jobs meta for thread %s: %w", evt.ThreadID, err)
		}
	}
	var notify func(string)
	r.mu.Lock()
	if !r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		if len(meta.Jobs) == 0 {
			if st := r.threadStateIfPresent(evt.ThreadID); st != nil && len(st.scheduledJobs) > 0 {
				st.scheduledJobs = nil
				r.armScheduleExpiryTimerLocked(evt.ThreadID, st, time.Now())
				notify = r.sessionScheduleChanged
			}
		} else {
			st := r.state(evt.ThreadID)
			st.scheduledJobs = meta.Jobs
			r.armScheduleExpiryTimerLocked(evt.ThreadID, st, time.Now())
			notify = r.sessionScheduleChanged
		}
	}
	r.mu.Unlock()
	if notify != nil {
		notify(evt.ThreadID)
	}
	return nil
}

// ClearProcessSchedule drops the thread's wakeup and armed-job records.
// Both live only in the CLI process, so they end with it: the host calls
// this when the session's read loop reports "disconnected", which follows
// every process end, whether the process exited by itself (a clean exit,
// a crash or a signal) or a stop closed it (an idle reap, a transfer, an
// explicit stop, a replacement start). MarkThreadActive also drops them
// for a replacement process, and CleanupThread with the rest of the thread
// state. Without it a one-shot job's deadline, up to a week away, would
// hold service updates and transfers for a process that is gone.
func (r *Router) ClearProcessSchedule(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return false
	}
	var notify func(string)
	var hadTimers bool
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil {
		hadTimers = st.pendingWakeupSet || len(st.scheduledJobs) > 0
		st.clearProcessSchedule()
		if hadTimers {
			notify = r.sessionScheduleChanged
		}
	}
	r.mu.Unlock()
	if notify != nil {
		notify(threadID)
	}
	return hadTimers
}

func (st *threadState) clearProcessSchedule() {
	st.pendingWakeupAt, st.pendingWakeupSet, st.pendingWakeupLabel = 0, false, ""
	st.scheduledJobs = nil
	if st.scheduleExpiryTimer != nil {
		st.scheduleExpiryTimer.Stop()
		st.scheduleExpiryTimer = nil
	}
	st.scheduleExpiryGen++
	st.reopenPendingTurn = 0
	st.reopenPendingTurnSet = false
	st.clearBackgroundWakeHandoffLocked()
}

// clearElapsedWakeupLocked drops an already-due ScheduleWakeup when a turn
// opens (its wake turn has started) and re-arms the expiry timer for any
// remaining jobs. Caller holds r.mu.
func (r *Router) clearElapsedWakeupLocked(threadID string, st *threadState, now time.Time) func(string) {
	if st == nil || !st.pendingWakeupSet || now.UnixMilli() < st.pendingWakeupAt {
		return nil
	}
	st.pendingWakeupAt, st.pendingWakeupSet, st.pendingWakeupLabel = 0, false, ""
	r.armScheduleExpiryTimerLocked(threadID, st, now)
	return r.sessionScheduleChanged
}

// armScheduleExpiryTimerLocked schedules a single one-shot callback at the
// earliest future display deadline across pendingWakeupAt and scheduledJobs,
// so trays and sidebar counts refresh automatically if a timer lapses without
// another provider frame. Caller holds r.mu.
func (r *Router) armScheduleExpiryTimerLocked(threadID string, st *threadState, now time.Time) {
	if st == nil {
		return
	}
	if st.scheduleExpiryTimer != nil {
		st.scheduleExpiryTimer.Stop()
		st.scheduleExpiryTimer = nil
	}
	st.scheduleExpiryGen++
	gen := st.scheduleExpiryGen
	nowMs := now.UnixMilli()
	var earliest int64
	if st.pendingWakeupSet && st.pendingWakeupAt > nowMs {
		earliest = st.pendingWakeupAt
	}
	for _, job := range st.scheduledJobs {
		if job.FireByUnixMs > nowMs && (earliest == 0 || job.FireByUnixMs < earliest) {
			earliest = job.FireByUnixMs
		}
	}
	if earliest == 0 {
		return
	}
	delay := time.Duration(earliest-nowMs)*time.Millisecond + time.Millisecond
	st.scheduleExpiryTimer = time.AfterFunc(delay, func() {
		r.expireSessionSchedule(threadID, gen)
	})
}

func (r *Router) expireSessionSchedule(threadID string, gen uint64) {
	var notify func(string)
	r.mu.Lock()
	if st := r.threadStateIfPresent(threadID); st != nil && st.scheduleExpiryGen == gen {
		st.scheduleExpiryTimer = nil
		r.armScheduleExpiryTimerLocked(threadID, st, time.Now())
		notify = r.sessionScheduleChanged
	}
	r.mu.Unlock()
	if notify != nil {
		notify(threadID)
	}
}

// wakeDeadline is the latest time the session is known to resume itself:
// its ScheduleWakeup fire time or an armed job's next-fire deadline. With
// includeRecurring false, recurring jobs are left out: they never count
// as unfinished work for service updates or transfers, which end the
// session and its jobs either way, while the idle reaper still keeps
// the session alive for them. A past value is returned as-is; the caller
// applies its own clock and grace.
func (st *threadState) wakeDeadline(includeRecurring bool) (int64, bool) {
	at, ok := st.pendingWakeupAt, st.pendingWakeupSet
	for _, job := range st.scheduledJobs {
		if job.Recurring && !includeRecurring {
			continue
		}
		if !ok || job.FireByUnixMs > at {
			at, ok = job.FireByUnixMs, true
		}
	}
	return at, ok
}

// PendingWakeupAt returns the latest time the thread's session is
// scheduled to resume itself: a harness-wakeup fire time or any armed
// scheduled job's next-fire deadline, recurring jobs included. The idle
// reaper reads it. It performs no clock comparison: the caller decides
// what "still pending" means against its own notion of now (the reaper
// uses its injectable clock plus a grace window), so an already-elapsed
// time is returned as-is with ok=true. Nil-safe like HasPendingWork (test
// fixtures, partial init).
func (r *Router) PendingWakeupAt(threadID string) (time.Time, bool) {
	return r.scheduleDeadline(threadID, true)
}

// PendingScheduledWorkAt is PendingWakeupAt without recurring jobs: the
// deadline a conversation transfer waits for. A ScheduleWakeup or a
// one-shot job is a turn the session still owes; a recurring job is a
// loop the transfer ends, so it never blocks (RecurringScheduledJobs
// names it instead).
func (r *Router) PendingScheduledWorkAt(threadID string) (time.Time, bool) {
	return r.scheduleDeadline(threadID, false)
}

func (r *Router) scheduleDeadline(threadID string, includeRecurring bool) (time.Time, bool) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return time.Time{}, false
	}
	r.mu.Lock()
	st := r.threadStateIfPresent(threadID)
	var at int64
	var ok bool
	if st != nil {
		at, ok = st.wakeDeadline(includeRecurring)
	}
	r.mu.Unlock()
	if !ok {
		return time.Time{}, false
	}
	return time.UnixMilli(at), true
}

// RecurringScheduledJobs returns a copy of the thread's armed recurring
// jobs, deadlines included, so a caller that ends the session can name
// the jobs it ends.
func (r *Router) RecurringScheduledJobs(threadID string) []provider.ScheduledJob {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return nil
	}
	var jobs []provider.ScheduledJob
	for _, job := range st.scheduledJobs {
		if job.Recurring {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

// LiveSessionTimer describes one active provider-native session timer
// (Claude ScheduleWakeup / CronCreate) held in memory by a live session.
type LiveSessionTimer struct {
	ID        string
	Kind      string
	Label     string
	NextAt    int64
	Recurring bool
}

// LiveSessionTimers returns the thread's active provider-native session timers
// whose deadline is still in the future at now (without reaper grace). Nil-safe.
func (r *Router) LiveSessionTimers(threadID string, now time.Time) []LiveSessionTimer {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return nil
	}
	return st.liveSessionTimersLocked(now.UnixMilli())
}

// ThreadsWithLiveSessionTimers returns every thread ID that currently holds at
// least one active provider-native session timer at now. Nil-safe.
func (r *Router) ThreadsWithLiveSessionTimers(now time.Time) []string {
	if r == nil {
		return nil
	}
	nowMs := now.UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for threadID, st := range r.threads {
		if st != nil && st.hasLiveSessionTimerLocked(nowMs) {
			ids = append(ids, threadID)
		}
	}
	return ids
}

func (st *threadState) hasLiveSessionTimerLocked(nowMs int64) bool {
	if st.pendingWakeupSet && nowMs < st.pendingWakeupAt {
		return true
	}
	for _, job := range st.scheduledJobs {
		if nowMs < job.FireByUnixMs {
			return true
		}
	}
	return false
}

func (st *threadState) liveSessionTimersLocked(nowMs int64) []LiveSessionTimer {
	var out []LiveSessionTimer
	if st.pendingWakeupSet && nowMs < st.pendingWakeupAt {
		label := strings.TrimSpace(st.pendingWakeupLabel)
		if label == "" {
			label = "Session wakeup"
		}
		out = append(out, LiveSessionTimer{
			ID:     "session-wakeup",
			Kind:   "reminder",
			Label:  label,
			NextAt: st.pendingWakeupAt,
		})
	}
	for _, job := range st.scheduledJobs {
		if nowMs >= job.FireByUnixMs {
			continue
		}
		kind := "reminder"
		if job.Recurring {
			kind = "loop"
		}
		label := strings.TrimSpace(job.Label)
		if label == "" {
			label = strings.TrimSpace(job.Cron)
		}
		if label == "" {
			label = "Session timer"
		}
		nextAt := job.MatchUnixMs
		if nextAt <= 0 {
			nextAt = job.FireByUnixMs
		}
		out = append(out, LiveSessionTimer{
			ID:        "session-job:" + job.ID,
			Kind:      kind,
			Label:     label,
			NextAt:    nextAt,
			Recurring: job.Recurring,
		})
	}
	return out
}
