package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/triage"
)

// TestSessionTimersSurfaceReadOnlyInListThreadWakes verifies that provider-native
// session timers (Claude ScheduleWakeup / CronCreate, AGY schedule) appear in
// ListThreadWakes as read-only SessionScoped rows, are excluded from standing
// agent sidebar wakes, refuse Wake/Cancel/Detail actions, and emit
// thread:wakes_changed on set and session disconnect.
func TestSessionTimersSurfaceReadOnlyInListThreadWakes(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.app.setTestEmitHook(f.bus.emit)
	thread := f.caller

	countWakeChanges := func() int {
		f.bus.mu.Lock()
		defer f.bus.mu.Unlock()
		n := 0
		for _, ev := range f.bus.all {
			if ev.Name != eventchan.ThreadWakesChanged.String() {
				continue
			}
			if change, ok := ev.Data.(ThreadWakeChange); ok && change.ThreadID == thread.ID {
				n++
			}
		}
		return n
	}

	handler := startedSessionEventHandler(f.app, thread.ID, "tok-timer", string(provider.Claude))
	f.app.triageRouter().MarkThreadActive(thread.ID, "tok-timer")

	fireAt := time.Now().Add(15 * time.Minute).UnixMilli()
	wakeupMeta, _ := json.Marshal(provider.SessionWakeupMeta{
		ScheduledForUnixMs: fireAt,
		Label:              "Check deployment",
	})
	handler(provider.ProviderEvent{
		Kind:      provider.EventSessionWakeup,
		ThreadID:  thread.ID,
		Meta:      wakeupMeta,
		Timestamp: time.Now(),
	})

	cronMatchAt := time.Now().Add(5 * time.Minute).UnixMilli()
	cronFireBy := time.Now().Add(10 * time.Minute).UnixMilli()
	jobsMeta, _ := json.Marshal(provider.ScheduledJobsMeta{
		Jobs: []provider.ScheduledJob{
			{ID: "cron-1", Cron: "*/5 * * * *", Recurring: true, MatchUnixMs: cronMatchAt, FireByUnixMs: cronFireBy, Label: "Poll CI"},
		},
	})
	handler(provider.ProviderEvent{
		Kind:      provider.EventScheduledJobs,
		ThreadID:  thread.ID,
		Meta:      jobsMeta,
		Timestamp: time.Now(),
	})
	waitProviderEvents(t, f.app, thread.ID)
	if setChanges := countWakeChanges(); setChanges < 2 {
		t.Fatalf("setting wakeup and cron emitted %d thread:wakes_changed frames, want >= 2", setChanges)
	}

	wakes, err := f.app.ListThreadWakes(thread.ID)
	if err != nil {
		t.Fatalf("ListThreadWakes: %v", err)
	}
	if len(wakes.Rows) != 2 {
		t.Fatalf("ListThreadWakes rows = %+v, want 2 session-scoped rows", wakes.Rows)
	}
	var sawWakeup, sawCron bool
	for _, row := range wakes.Rows {
		if !row.SessionScoped {
			t.Errorf("row %+v has SessionScoped=false, want true", row)
		}
		switch row.ID {
		case sessionTimerWakeupID:
			if row.Kind != threadWakeKindReminder || row.Label != "Check deployment" || row.NextAt != fireAt {
				t.Errorf("wakeup row = %+v", row)
			}
			sawWakeup = true
		case sessionTimerJobPrefix + "cron-1":
			if row.Kind != store.AgentWakeLoop || row.Label != "Poll CI" || row.NextAt != cronMatchAt {
				t.Errorf("cron row = %+v (want NextAt=%d MatchUnixMs, not FireByUnixMs=%d)", row, cronMatchAt, cronFireBy)
			}
			sawCron = true
		}
	}
	if !sawWakeup || !sawCron {
		t.Fatalf("missing expected session timers in %+v", wakes.Rows)
	}

	// Standing agent bulk wakes must NOT include session-scoped timers.
	standing, err := f.app.ListStandingAgentWakes()
	if err != nil {
		t.Fatalf("ListStandingAgentWakes: %v", err)
	}
	for _, entry := range standing {
		for _, row := range entry.Rows {
			if row.SessionScoped {
				t.Fatalf("ListStandingAgentWakes leaked session-scoped row: %+v", row)
			}
		}
	}

	// Read-only actions on session-scoped timers must fail explicitly.
	if err := f.app.WakeThreadWakeNow(t.Context(), thread.ID, threadWakeKindReminder, sessionTimerWakeupID); err == nil || !strings.Contains(err.Error(), "active provider session") {
		t.Fatalf("WakeThreadWakeNow(session-wakeup) err = %v, want explicit refusal", err)
	}
	if err := f.app.CancelThreadWake(thread.ID, store.AgentWakeLoop, sessionTimerJobPrefix+"cron-1"); err == nil || !strings.Contains(err.Error(), "active provider session") {
		t.Fatalf("CancelThreadWake(session-job) err = %v, want explicit refusal", err)
	}
	if _, err := f.app.GetThreadWakeDetail(thread.ID, sessionTimerJobPrefix+"cron-1"); err == nil {
		t.Fatal("GetThreadWakeDetail(session-job) expected error")
	}

	// Session disconnect clears session timers and emits a refresh frame.
	beforeDisconnect := countWakeChanges()
	f.app.unregisterSession(thread.ID, "tok-timer")

	wakes, err = f.app.ListThreadWakes(thread.ID)
	if err != nil {
		t.Fatalf("ListThreadWakes after disconnect: %v", err)
	}
	if len(wakes.Rows) != 0 {
		t.Fatalf("after disconnect: ListThreadWakes = %+v, want 0 rows", wakes.Rows)
	}
	afterDisconnect := countWakeChanges()
	if afterDisconnect <= beforeDisconnect {
		t.Fatalf("disconnect emitted no thread:wakes_changed refresh (before=%d after=%d)", beforeDisconnect, afterDisconnect)
	}
}

// TestSidebarSummaryCombinesOpenWorkersAndBackgroundTrayItems verifies that:
//   - ListThreadWorkerSummaries discovers ordinary threads with background tray
//     activity even when they have 0 spawned sub-threads.
//   - GetThreadWorkerSummary sums running background tasks, wakes/reminders,
//     session timers, and active bound workflow runs into Background alongside
//     Open worker sub-threads (with zero double-counting).
//   - Background count transitions emit SummaryOnly frames while repeated
//     progress updates at the same running count emit nothing.
func TestSidebarSummaryCombinesOpenWorkersAndBackgroundTrayItems(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.app.setTestEmitHook(f.bus.emit)
	thread := f.caller
	other, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatalf("create second thread: %v", err)
	}

	now := time.Now().UnixMilli()
	// 1. Add 1 running background task (native subagent/command), 1 reminder,
	//    1 session timer, and 1 bound active workflow run (+ 1 resolved run
	//    that must NOT count) to `thread`, which has 0 open sub-thread workers.
	bgMeta, _ := json.Marshal(map[string]any{"task_id": "bg-1", "is_background": true})
	if _, err := f.app.store.UpsertItem(store.Item{
		ID: "toolu-bg-1", ThreadID: thread.ID, TurnIndex: 0,
		Kind: "tool_call", Role: "assistant", Status: "running",
		Summary: "Bash: dev server", ToolName: "Bash", IsBackground: true,
		Meta: string(bgMeta), CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("insert running bg task: %v", err)
	}
	if err := f.app.store.InsertThreadRequest(store.ThreadRequest{
		Token: "rem-1", CallerThreadID: thread.ID, Kind: store.ThreadRequestRemind,
		State: store.ThreadRequestAccepted, DueAt: now + 60_000, Answer: []byte("check server"),
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("insert reminder: %v", err)
	}
	f.app.triageRouter().MarkThreadActive(thread.ID, "tok-bg")
	jobsMeta, _ := json.Marshal(provider.ScheduledJobsMeta{
		Jobs: []provider.ScheduledJob{
			{ID: "agy-t1", FireByUnixMs: now + 120_000, Label: "Check tests"},
		},
	})
	if err := f.app.triageRouter().Handle(provider.ProviderEvent{
		Kind:         provider.EventScheduledJobs,
		ThreadID:     thread.ID,
		Meta:         jobsMeta,
		SessionToken: "tok-bg",
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("handle EventScheduledJobs: %v", err)
	}
	if err := f.app.store.CreateWorkItem(store.WorkItem{
		ID: "wf-active", ProjectID: thread.ProjectID, OriginThreadID: thread.ID,
		WorkflowID: "test-wf", WorkflowScope: "project", Source: "agent", Goal: "active run", State: "running",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("CreateWorkItem active: %v", err)
	}
	if err := f.app.store.CreateWorkItem(store.WorkItem{
		ID: "wf-done", ProjectID: thread.ProjectID, OriginThreadID: thread.ID,
		WorkflowID: "test-wf", WorkflowScope: "project", Source: "agent", Goal: "finished run", State: "done",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("CreateWorkItem done: %v", err)
	}

	// Bulk listing must discover `thread` even with Open == 0.
	page, err := f.app.ListThreadWorkerSummaries(t.Context(), "")
	if err != nil {
		t.Fatalf("ListThreadWorkerSummaries: %v", err)
	}
	var found *ThreadWorkerSummary
	for i := range page.Summaries {
		if page.Summaries[i].ThreadID == thread.ID {
			found = &page.Summaries[i]
		}
	}
	if found == nil {
		t.Fatalf("ListThreadWorkerSummaries omitted thread %s with active background items: %+v", thread.ID, page.Summaries)
	}
	if found.Open != 0 || found.Background != 4 {
		t.Fatalf("summary for %s = %+v, want Open=0 Background=4", thread.ID, *found)
	}

	// 2. Add 2 open sub-thread spawns and 2 native background tasks on `other`:
	//    Open=2, Background=2 (total = 4).
	for _, tok := range []string{"spawn-a", "spawn-b"} {
		worker, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
		if err != nil {
			t.Fatalf("create worker: %v", err)
		}
		if _, err := f.app.store.AcceptLocalThreadRequest(
			store.ThreadRequest{
				Token: tok, CallerThreadID: other.ID, Kind: store.ThreadRequestSpawn,
				TargetThreadID: worker.ID, Notify: true, State: store.ThreadRequestAccepted,
				CreatedAt: now, UpdatedAt: now,
			},
			store.ThreadRequestReceipt{
				Token: tok, OwnerDeviceID: threadReceiptLocalOwner, SourceThreadID: other.ID,
				Kind: store.ThreadRequestSpawn, TargetThreadID: worker.ID,
				State: store.ThreadReceiptAccepted, CreatedAt: now, UpdatedAt: now,
			},
		); err != nil {
			t.Fatalf("insert spawn %s: %v", tok, err)
		}
	}
	for _, id := range []string{"sub-1", "sub-2"} {
		meta, _ := json.Marshal(map[string]any{"task_id": id, "is_background": true})
		if _, err := f.app.store.UpsertItem(store.Item{
			ID: id, ThreadID: other.ID, TurnIndex: 0,
			Kind: "tool_call", Role: "assistant", Status: "running",
			Summary: "Agent: " + id, ToolName: "Agent", IsBackground: true,
			Meta: string(meta), CreatedAt: now, UpdatedAt: now,
		}, nil); err != nil {
			t.Fatalf("insert native subagent %s: %v", id, err)
		}
	}
	summary, err := f.app.GetThreadWorkerSummary(t.Context(), other.ID)
	if err != nil {
		t.Fatalf("GetThreadWorkerSummary(other): %v", err)
	}
	if summary.Open != 2 || summary.Background != 2 {
		t.Fatalf("summary(other) = %+v, want Open=2 Background=2", summary)
	}

	// 3. Live summary-only emission: repeated running progress frames for an
	//    already-known launch emit nothing; a count decrease (N -> 0) emits
	//    one SummaryOnly=true frame, and repeated 0 observations emit nothing.
	summaryFrames := func() []ThreadAgentRowChange {
		f.bus.mu.Lock()
		defer f.bus.mu.Unlock()
		var out []ThreadAgentRowChange
		for _, ev := range f.bus.all {
			if ev.Name != eventchan.ThreadAgentRowsChanged.String() {
				continue
			}
			if change, ok := ev.Data.(ThreadAgentRowChange); ok && change.ThreadID == thread.ID {
				out = append(out, change)
			}
		}
		return out
	}

	// Warmed at 4 by ListThreadWorkerSummaries above; same running launch
	// updating progress must NOT emit any frame.
	beforeFrames := len(summaryFrames())
	runningRow := store.Item{ID: "toolu-bg-1", ThreadID: thread.ID, Status: "running"}
	f.app.noteBackgroundTrayLiveness(triage.BackgroundTrayEvent{
		ThreadID: thread.ID, LaunchIDs: []string{"toolu-bg-1"}, Rows: []store.Item{runningRow},
	})
	f.app.threadRequestsWG.Wait()
	if got := len(summaryFrames()) - beforeFrames; got != 0 {
		t.Fatalf("unchanged background count emitted %d frames, want 0", got)
	}

	// Decrease count from 4 -> 3 by settling the session timer; must emit one SummaryOnly frame.
	beforeDecrease := len(summaryFrames())
	f.app.triageRouter().ClearProcessSchedule(thread.ID)
	f.app.threadRequestsWG.Wait()
	decFrames := summaryFrames()[beforeDecrease:]
	if len(decFrames) != 1 || !decFrames[0].SummaryOnly {
		t.Fatalf("count decrease 4 -> 3 emitted %+v, want 1 SummaryOnly frame", decFrames)
	}

	// Repeated zero observation on an idle thread emits nothing.
	idleThread, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatalf("create idle thread: %v", err)
	}
	f.app.noteBackgroundSummaryChanged(idleThread.ID)
	f.app.threadRequestsWG.Wait()
	f.app.noteBackgroundSummaryChanged(idleThread.ID)
	f.app.threadRequestsWG.Wait()
	f.bus.mu.Lock()
	for _, ev := range f.bus.all {
		if ev.Name == eventchan.ThreadAgentRowsChanged.String() {
			if change, ok := ev.Data.(ThreadAgentRowChange); ok && change.ThreadID == idleThread.ID {
				f.bus.mu.Unlock()
				t.Fatalf("idle thread with 0 background items emitted unexpected frame: %+v", change)
			}
		}
	}
	f.bus.mu.Unlock()
}
