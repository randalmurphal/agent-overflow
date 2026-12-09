package acp

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

func TestACPScheduleTracksSynchronousTimersAndCrons(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, &DefaultFlavor{Kind: provider.Agy}, &events, &mu)
	lastJobs := func() []provider.ScheduledJob {
		mu.Lock()
		defer mu.Unlock()
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Kind != provider.EventScheduledJobs {
				continue
			}
			var meta provider.ScheduledJobsMeta
			if err := json.Unmarshal(events[i].Meta, &meta); err != nil {
				t.Fatalf("unmarshal EventScheduledJobs: %v", err)
			}
			return meta.Jobs
		}
		return nil
	}
	countJobEvents := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, ev := range events {
			if ev.Kind == provider.EventScheduledJobs {
				n++
			}
		}
		return n
	}

	// 1. Synchronous one-shot timer (DurationSeconds) completes immediately.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    "call-timer-1",
		Name:          "schedule",
		Kind:          "other",
		Status:        "in_progress",
		RawInput:      json.RawMessage(`{"DurationSeconds":120,"Prompt":"Check build status\nwith details"}`),
	})
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    "call-timer-1",
		Status:        "completed",
		RawOutput:     json.RawMessage(`{"output":"Scheduled timer with task_id: timer-abc"}`),
	})

	jobs := lastJobs()
	if len(jobs) != 1 {
		t.Fatalf("after one-shot schedule: got %d jobs (%+v), want 1", len(jobs), jobs)
	}
	if jobs[0].ID != "timer-abc" || jobs[0].Recurring || jobs[0].Label != "Check build status" {
		t.Fatalf("one-shot job = %+v, want id=timer-abc recurring=false label='Check build status'", jobs[0])
	}
	if jobs[0].FireByUnixMs < time.Now().Add(100*time.Second).UnixMilli() {
		t.Fatalf("one-shot FireByUnixMs = %d, want ~now+120s", jobs[0].FireByUnixMs)
	}

	// 2. Synchronous recurring daemon cron (CronExpression + IsDaemon).
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    "call-cron-1",
		Name:          "schedule",
		Kind:          "other",
		Status:        "in_progress",
		RawInput:      json.RawMessage(`{"CronExpression":"*/5 * * * *","IsDaemon":true,"Prompt":"Poll deployment"}`),
	})
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    "call-cron-1",
		Status:        "completed",
		RawOutput:     json.RawMessage(`{"output":"Scheduled cron job task_id=cron-xyz"}`),
	})

	jobs = lastJobs()
	if len(jobs) != 2 {
		t.Fatalf("after recurring cron: got %d jobs (%+v), want 2", len(jobs), jobs)
	}
	var sawCron bool
	for _, j := range jobs {
		if j.ID == "cron-xyz" && j.Recurring && j.Cron == "*/5 * * * *" && j.Label == "Poll deployment" {
			sawCron = true
		}
	}
	if !sawCron {
		t.Fatalf("missing recurring cron-xyz in %+v", jobs)
	}

	// 3. manage_task(Action: "kill", TaskId: "timer-abc") removes the killed timer.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    "call-kill-1",
		Name:          "manage_task",
		Kind:          "other",
		Status:        "in_progress",
		RawInput:      json.RawMessage(`{"Action":"kill","TaskId":"timer-abc"}`),
	})
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    "call-kill-1",
		Status:        "completed",
		RawOutput:     json.RawMessage(`{"output":"Killed timer-abc"}`),
	})

	jobs = lastJobs()
	if len(jobs) != 1 || jobs[0].ID != "cron-xyz" {
		t.Fatalf("after kill: jobs = %+v, want only cron-xyz", jobs)
	}

	// 4. Close the previous turn, re-add a short one-shot, advance past its
	// fire time, and verify spontaneous wake retires the one-shot while
	// re-anchoring the recurring cron.
	beforeCount := countJobEvents()
	s.mu.Lock()
	s.turnOpen = false
	s.inFlightPrompts = 0
	s.scheduledJobs["fast-shot"] = acpScheduledJob{
		id:        "fast-shot",
		label:     "Done soon",
		recurring: false,
		match:     time.Now().Add(-time.Second),
		fireBy:    time.Now().Add(-time.Second),
	}
	s.mu.Unlock()
	s.ensureSpontaneousTurnOpen()

	if countJobEvents() <= beforeCount {
		t.Fatal("expected spontaneous wake past due time to emit updated EventScheduledJobs")
	}
	jobs = lastJobs()
	if len(jobs) != 1 || jobs[0].ID != "cron-xyz" {
		t.Fatalf("after spontaneous wake: jobs = %+v, want fast-shot retired and cron-xyz kept", jobs)
	}
}

// bgScheduleFlavor mimics a flavor whose NormalizeToolComplete marks a schedule
// call as IsBackground=true (running in the background tray, not synchronous).
type bgScheduleFlavor struct {
	DefaultFlavor
}

func (f *bgScheduleFlavor) NormalizeToolComplete(tc *ToolCallUpdate, started NormalizedToolStart) NormalizedToolComplete {
	norm := f.DefaultFlavor.NormalizeToolComplete(tc, started)
	norm.IsBackground = true
	return norm
}

// TestACPPromotedBackgroundScheduleDoesNotDoubleCountAsScheduledJob proves
// structural disjointness: a schedule tool either promoted via
// promoteBackgroundCommand or normalized with IsBackground=true (tracked by
// ListLiveBackgroundTasks) must NOT also emit EventScheduledJobs.
func TestACPPromotedBackgroundScheduleDoesNotDoubleCountAsScheduledJob(t *testing.T) {
	t.Parallel()

	t.Run("promoted via promoteBackgroundCommand", func(t *testing.T) {
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(t, &DefaultFlavor{Kind: provider.Agy}, &events, &mu)
		s.sessionID = "sess"

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "sched-bg",
			Name:          "schedule",
			Kind:          "other",
			Status:        "in_progress",
			RawInput:      json.RawMessage(`{"DurationSeconds":60,"Prompt":"Later"}`),
		})
		s.promoteBackgroundCommand("sched-bg", "", "", BackgroundCommandInfo{TaskID: "sess/task-bg"})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "sched-bg",
			Status:        "completed",
		})

		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Kind == provider.EventScheduledJobs {
				t.Fatal("promoted background schedule must not emit EventScheduledJobs")
			}
		}
	})

	t.Run("normalized with IsBackground=true", func(t *testing.T) {
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(t, &bgScheduleFlavor{DefaultFlavor: DefaultFlavor{Kind: provider.Agy}}, &events, &mu)

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "sched-norm-bg",
			Name:          "schedule",
			Kind:          "other",
			Status:        "in_progress",
			RawInput:      json.RawMessage(`{"DurationSeconds":60,"Prompt":"Later"}`),
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "sched-norm-bg",
			Status:        "completed",
			RawOutput:     json.RawMessage(`{"output":"Scheduled task_id: timer-bg"}`),
		})

		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Kind == provider.EventScheduledJobs {
				t.Fatal("background-normalized schedule must not emit EventScheduledJobs")
			}
		}
	})
}
