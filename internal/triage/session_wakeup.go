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
// ScheduledForUnixMs <= 0 and deletes the entry, and the entry ends with
// its CLI process on every path (ClearProcessSchedule). Entries for
// wakeups that already fired read as elapsed at the caller's comparison.
func (r *Router) handleSessionWakeup(evt provider.ProviderEvent) error {
	var meta provider.SessionWakeupMeta
	if len(evt.Meta) > 0 {
		if err := json.Unmarshal(evt.Meta, &meta); err != nil {
			return fmt.Errorf("triage: decode session wakeup meta for thread %s: %w", evt.ThreadID, err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		// The timer belongs to a process the thread no longer runs.
		return nil
	}
	if meta.ScheduledForUnixMs <= 0 {
		if st := r.threadStateIfPresent(evt.ThreadID); st != nil {
			st.pendingWakeupAt, st.pendingWakeupSet, st.pendingWakeupLabel = 0, false, ""
		}
		return nil
	}
	st := r.state(evt.ThreadID)
	st.pendingWakeupAt = meta.ScheduledForUnixMs
	st.pendingWakeupSet = true
	st.pendingWakeupLabel = strings.TrimSpace(meta.Label)
	return nil
}

// handleScheduledJobs replaces the thread's list of armed scheduled jobs
// (Claude CronCreate, claude-wire.md §E11). A job, like a ScheduleWakeup
// timer, lives only in the CLI process and fires as a turn the CLI starts
// itself, so killing an idle-looking session would silently cancel it.
// The provider sends the FULL list whenever it changes, each job with the
// latest time it can next fire: a create, a delete, a CronList and every
// fire (which moves a recurring job's deadline forward and releases a
// fired one-shot). An empty list clears the record, and the record ends
// with its CLI process like pendingWakeupAt (ClearProcessSchedule).
func (r *Router) handleScheduledJobs(evt provider.ProviderEvent) error {
	var meta provider.ScheduledJobsMeta
	if len(evt.Meta) > 0 {
		if err := json.Unmarshal(evt.Meta, &meta); err != nil {
			return fmt.Errorf("triage: decode scheduled jobs meta for thread %s: %w", evt.ThreadID, err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frameRetiredLocked(evt.ThreadID, evt.SessionToken) {
		// The jobs belong to a process the thread no longer runs.
		return nil
	}
	if len(meta.Jobs) == 0 {
		if st := r.threadStateIfPresent(evt.ThreadID); st != nil {
			st.scheduledJobs = nil
		}
		return nil
	}
	r.state(evt.ThreadID).scheduledJobs = meta.Jobs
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
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.threadStateIfPresent(threadID)
	if st == nil {
		return false
	}
	hadTimers := st.pendingWakeupSet || len(st.scheduledJobs) > 0
	st.clearProcessSchedule()
	return hadTimers
}

func (st *threadState) clearProcessSchedule() {
	st.pendingWakeupAt, st.pendingWakeupSet, st.pendingWakeupLabel = 0, false, ""
	st.scheduledJobs = nil
	st.clearBackgroundWakeHandoffLocked()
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
// (Claude ScheduleWakeup / CronCreate, or AGY synchronous schedule) held in
// memory by a live provider session.
type LiveSessionTimer struct {
	ID        string
	Kind      string
	Label     string
	NextAt    int64
	Recurring bool
}

// LiveSessionTimers returns the thread's active provider-native session timers
// whose next fire time has not elapsed past grace. Nil-safe.
func (r *Router) LiveSessionTimers(threadID string, now time.Time, grace time.Duration) []LiveSessionTimer {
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
	return st.liveSessionTimersLocked(now, grace)
}

// ThreadsWithLiveSessionTimers returns every thread ID that currently holds at
// least one active provider-native session timer within grace. Nil-safe.
func (r *Router) ThreadsWithLiveSessionTimers(now time.Time, grace time.Duration) []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for threadID, st := range r.threads {
		if st != nil && st.hasLiveSessionTimerLocked(now, grace) {
			ids = append(ids, threadID)
		}
	}
	return ids
}

func (st *threadState) hasLiveSessionTimerLocked(now time.Time, grace time.Duration) bool {
	if st.pendingWakeupSet && now.Before(time.UnixMilli(st.pendingWakeupAt).Add(grace)) {
		return true
	}
	for _, job := range st.scheduledJobs {
		if now.Before(time.UnixMilli(job.FireByUnixMs).Add(grace)) {
			return true
		}
	}
	return false
}

func (st *threadState) liveSessionTimersLocked(now time.Time, grace time.Duration) []LiveSessionTimer {
	var out []LiveSessionTimer
	if st.pendingWakeupSet && now.Before(time.UnixMilli(st.pendingWakeupAt).Add(grace)) {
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
		if !now.Before(time.UnixMilli(job.FireByUnixMs).Add(grace)) {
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
		out = append(out, LiveSessionTimer{
			ID:        "session-job:" + job.ID,
			Kind:      kind,
			Label:     label,
			NextAt:    job.FireByUnixMs,
			Recurring: job.Recurring,
		})
	}
	return out
}
