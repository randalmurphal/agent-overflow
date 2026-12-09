package triage

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
)

func insertRunningBackgroundLaunch(t *testing.T, st *store.Store, threadID, id, taskID, toolName, summary string) {
	t.Helper()
	meta, _ := json.Marshal(map[string]any{"task_id": taskID, "is_background": true})
	now := time.Now().UnixMilli()
	if _, err := st.UpsertItem(store.Item{
		ID:           id,
		ThreadID:     threadID,
		TurnIndex:    0,
		Kind:         itemKindToolCall,
		Role:         "assistant",
		Status:       statusRunning,
		Summary:      summary,
		ToolName:     toolName,
		IsBackground: true,
		Meta:         string(meta),
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil); err != nil {
		t.Fatalf("insert background launch %s: %v", id, err)
	}
}

func TestBackgroundWakeHandoffLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("claude task_notification arms while idle and clears on wake turn or expiry", func(t *testing.T) {
		var changed atomic.Int32
		router, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{
			BackgroundWakeChanged: func(string) { changed.Add(1) },
		})
		createTestThread(t, st, "t-claude")
		// Nothing here waits for the expiry; the lease must outlast a
		// starved Handle between arming and the read.
		router.SetBackgroundWakeHandoffDelayForTest(30 * time.Second)
		router.MarkThreadActive("t-claude", "tok-1")

		insertRunningBackgroundLaunch(t, st, "t-claude", "toolu-bg", "task-bg", "Bash", "Bash: go test ./...")
		if err := st.UpsertPendingBackgroundTerminal(store.PendingBackgroundTaskTerminal{
			ThreadID:  "t-claude",
			TaskID:    "task-bg",
			ToolUseID: "toolu-bg",
			Status:    "completed",
			Source:    "task_updated",
			CreatedAt: time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("stash terminal: %v", err)
		}

		notifMeta, _ := json.Marshal(map[string]any{
			"task_id":     "task-bg",
			"tool_use_id": "toolu-bg",
			"status":      "completed",
		})
		if err := router.Handle(provider.ProviderEvent{
			Kind:         provider.EventBackgroundTaskNotification,
			ThreadID:     "t-claude",
			ItemID:       "toolu-bg",
			Content:      "Background command completed",
			Meta:         notifMeta,
			SessionToken: "tok-1",
			Timestamp:    time.Now(),
		}); err != nil {
			t.Fatalf("handle task_notification: %v", err)
		}

		detail, ok := router.PendingBackgroundWake("t-claude")
		if !ok || detail != "Bash: go test ./..." {
			t.Fatalf("PendingBackgroundWake = (%q, %v), want (%q, true)", detail, ok, "Bash: go test ./...")
		}
		if changed.Load() < 1 {
			t.Fatalf("BackgroundWakeChanged count = %d, want >= 1", changed.Load())
		}

		// Opening the wake turn clears the handoff immediately.
		if err := router.Handle(provider.ProviderEvent{
			Kind:         provider.EventTurnStart,
			ThreadID:     "t-claude",
			TurnIndex:    1,
			SessionToken: "tok-1",
			Timestamp:    time.Now(),
		}); err != nil {
			t.Fatalf("handle turn start: %v", err)
		}
		if router.HasPendingBackgroundWake("t-claude") {
			t.Fatal("PendingBackgroundWake must clear once the wake turn opens")
		}
	})

	t.Run("agy command completion arms while idle and expires cleanly when no wake arrives", func(t *testing.T) {
		var router *Router
		states := make(chan bool, 4)
		router, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{
			BackgroundWakeChanged: func(id string) {
				if router == nil {
					return
				}
				select {
				case states <- router.HasPendingBackgroundWake(id):
				default:
				}
			},
		})
		createTestThread(t, st, "t-agy")
		router.SetBackgroundWakeHandoffDelayForTest(80 * time.Millisecond)
		router.MarkThreadActive("t-agy", "tok-agy")
		insertRunningBackgroundLaunch(t, st, "t-agy", "call-bg", "task-agy", "run_command", "run_command: make build")

		termMeta, _ := json.Marshal(map[string]any{
			"task_id":     "task-agy",
			"tool_use_id": "call-bg",
			"status":      "completed",
			"source":      "agy_command_complete",
		})
		if err := router.Handle(provider.ProviderEvent{
			Kind:         provider.EventBackgroundTaskTerminal,
			ThreadID:     "t-agy",
			ItemID:       "call-bg",
			Meta:         termMeta,
			SessionToken: "tok-agy",
			Timestamp:    time.Now(),
		}); err != nil {
			t.Fatalf("handle agy terminal: %v", err)
		}

		// The arm transition fires synchronously before deferOrPersist runs,
		// so reading the first callback proves arming without racing SQLite.
		select {
		case armed := <-states:
			if !armed {
				t.Fatal("expected first BackgroundWakeChanged transition to observe armed=true")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for background wake handoff arm")
		}
		select {
		case armed := <-states:
			if armed {
				t.Fatal("expected expiry BackgroundWakeChanged transition to observe armed=false")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for background wake handoff expiry")
		}
		if router.HasPendingBackgroundWake("t-agy") {
			t.Fatal("PendingBackgroundWake must clear on expiry")
		}
	})

	t.Run("mid-turn unconsumed completion promotes to handoff lease on turn close", func(t *testing.T) {
		var changed atomic.Int32
		router, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{
			BackgroundWakeChanged: func(string) { changed.Add(1) },
		})
		createTestThread(t, st, "t-midturn")
		router.SetBackgroundWakeHandoffDelayForTest(30 * time.Second)
		router.MarkThreadActive("t-midturn", "tok-mid")

		// Turn 0 is open when the background task finishes via system/task_notification.
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTurnStart, ThreadID: "t-midturn", TurnIndex: 0, SessionToken: "tok-mid", Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("turn 0 start: %v", err)
		}
		insertRunningBackgroundLaunch(t, st, "t-midturn", "toolu-mid", "task-mid", "Bash", "Bash: build")
		if err := st.UpsertPendingBackgroundTerminal(store.PendingBackgroundTaskTerminal{
			ThreadID: "t-midturn", TaskID: "task-mid", ToolUseID: "toolu-mid",
			Status: "completed", Source: "task_updated", CreatedAt: time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("stash terminal: %v", err)
		}
		notifMeta, _ := json.Marshal(map[string]any{"task_id": "task-mid", "tool_use_id": "toolu-mid", "status": "completed"})
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventBackgroundTaskNotification, ThreadID: "t-midturn", ItemID: "toolu-mid",
			Content: "Background command completed", Meta: notifMeta, SessionToken: "tok-mid", Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("handle task_notification: %v", err)
		}
		// While turn 0 is still open, handoff is staged (not yet armed as an idle lease).
		if router.HasPendingBackgroundWake("t-midturn") {
			t.Fatal("handoff should not arm while turn 0 is still open")
		}
		// Closing turn 0 without a mid-turn consumed echo promotes the completion to the handoff lease.
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTurnComplete, ThreadID: "t-midturn", SessionToken: "tok-mid",
			TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}, Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("turn 0 complete: %v", err)
		}
		detail, ok := router.PendingBackgroundWake("t-midturn")
		if !ok || detail != "Bash: build" {
			t.Fatalf("PendingBackgroundWake after turn close = (%q, %v), want (%q, true)", detail, ok, "Bash: build")
		}
		if changed.Load() < 1 {
			t.Fatalf("BackgroundWakeChanged count = %d, want >= 1", changed.Load())
		}
	})

	t.Run("mid-turn consumed task_notification does not arm handoff on turn close", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createTestThread(t, st, "t-consumed")
		router.SetBackgroundWakeHandoffDelayForTest(30 * time.Second)
		router.MarkThreadActive("t-consumed", "tok-c")

		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTurnStart, ThreadID: "t-consumed", TurnIndex: 0, SessionToken: "tok-c", Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("turn 0 start: %v", err)
		}
		insertRunningBackgroundLaunch(t, st, "t-consumed", "toolu-c", "task-c", "Bash", "Bash: test")
		if err := st.UpsertPendingBackgroundTerminal(store.PendingBackgroundTaskTerminal{
			ThreadID: "t-consumed", TaskID: "task-c", ToolUseID: "toolu-c",
			Status: "completed", Source: "task_updated", CreatedAt: time.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("stash terminal: %v", err)
		}
		// Structured notification arrives mid-turn, then Claude's isReplay echo marks it consumed.
		rawMeta, _ := json.Marshal(map[string]any{"task_id": "task-c", "tool_use_id": "toolu-c", "status": "completed"})
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventBackgroundTaskNotification, ThreadID: "t-consumed", ItemID: "toolu-c",
			Content: "done", Meta: rawMeta, SessionToken: "tok-c", Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("structured notification: %v", err)
		}
		consumedMeta, _ := json.Marshal(map[string]any{"task_id": "task-c", "tool_use_id": "toolu-c", "status": "completed", "consumed": true})
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventBackgroundTaskNotification, ThreadID: "t-consumed", ItemID: "toolu-c",
			Content: "done", Meta: consumedMeta, SessionToken: "tok-c", Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("consumed replay notification: %v", err)
		}
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTurnComplete, ThreadID: "t-consumed", SessionToken: "tok-c",
			TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}, Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("turn 0 complete: %v", err)
		}
		if router.HasPendingBackgroundWake("t-consumed") {
			t.Fatal("consumed mid-turn notification must not arm a post-turn handoff lease")
		}
	})

	t.Run("codex subagent completion arms handoff while idle", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createCodexBackgroundTestThread(t, st, "t-codex")
		router.SetBackgroundWakeHandoffDelayForTest(30 * time.Second)
		router.MarkThreadActive("t-codex", "tok-cx")

		seedOpenTurn(t, router, st, "t-codex", 0)
		spawnMeta := buildSpawnAgentMeta(t, "child-1", "running")
		for _, kind := range []provider.EventKind{provider.EventToolStart, provider.EventToolComplete} {
			if err := router.Handle(provider.ProviderEvent{
				Kind: kind, ThreadID: "t-codex", ItemID: "spawn-1",
				ItemType: "collab_agent", TurnID: "turn-0", Meta: spawnMeta,
				SessionToken: "tok-cx", Timestamp: time.Now(),
			}); err != nil {
				t.Fatalf("spawn %s: %v", kind, err)
			}
		}
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTurnComplete, ThreadID: "t-codex", SessionToken: "tok-cx",
			TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}, Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("turn 0 complete: %v", err)
		}

		notifMeta, _ := json.Marshal(map[string]any{
			"agent_path": "child-1",
			"status":     "completed",
		})
		if err := router.Handle(provider.ProviderEvent{
			Kind:         provider.EventSubagentNotification,
			ThreadID:     "t-codex",
			Meta:         notifMeta,
			SessionToken: "tok-cx",
			Timestamp:    time.Now(),
		}); err != nil {
			t.Fatalf("handle codex subagent notification: %v", err)
		}
		if !router.HasPendingBackgroundWake("t-codex") {
			t.Fatal("expected PendingBackgroundWake to be armed after Codex subagent terminal notification")
		}
	})

	t.Run("codex in-turn subagent completion does not stage post-turn handoff lease", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createCodexBackgroundTestThread(t, st, "t-codex-mid")
		router.SetBackgroundWakeHandoffDelayForTest(30 * time.Second)
		router.MarkThreadActive("t-codex-mid", "tok-cxm")

		seedOpenTurn(t, router, st, "t-codex-mid", 0)
		spawnMeta := buildSpawnAgentMeta(t, "child-mid", "running")
		for _, kind := range []provider.EventKind{provider.EventToolStart, provider.EventToolComplete} {
			if err := router.Handle(provider.ProviderEvent{
				Kind: kind, ThreadID: "t-codex-mid", ItemID: "spawn-mid",
				ItemType: "collab_agent", TurnID: "turn-0", Meta: spawnMeta,
				SessionToken: "tok-cxm", Timestamp: time.Now(),
			}); err != nil {
				t.Fatalf("spawn %s: %v", kind, err)
			}
		}
		// Subagent notification lands WHILE turn 0 is still open (delivered into the open turn).
		notifMeta, _ := json.Marshal(map[string]any{
			"agent_path": "child-mid",
			"status":     "completed",
		})
		if err := router.Handle(provider.ProviderEvent{
			Kind:         provider.EventSubagentNotification,
			ThreadID:     "t-codex-mid",
			Meta:         notifMeta,
			SessionToken: "tok-cxm",
			Timestamp:    time.Now(),
		}); err != nil {
			t.Fatalf("handle codex mid-turn subagent notification: %v", err)
		}
		if err := router.Handle(provider.ProviderEvent{
			Kind: provider.EventTurnComplete, ThreadID: "t-codex-mid", SessionToken: "tok-cxm",
			TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}, Timestamp: time.Now(),
		}); err != nil {
			t.Fatalf("turn 0 complete: %v", err)
		}
		if router.HasPendingBackgroundWake("t-codex-mid") {
			t.Fatal("Codex mid-turn subagent completion must not arm a post-turn handoff lease")
		}
	})

	t.Run("clear process schedule cancels handoff lease", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createTestThread(t, st, "t-clear")
		router.SetBackgroundWakeHandoffDelayForTest(30 * time.Second)
		router.MarkThreadActive("t-clear", "tok-clear")
		router.noteBackgroundCompletion("t-clear", "tok-clear", "task-1", "Bash: sleep 1", true)
		if !router.HasPendingBackgroundWake("t-clear") {
			t.Fatal("expected handoff armed")
		}
		router.ClearProcessSchedule("t-clear")
		if router.HasPendingBackgroundWake("t-clear") {
			t.Fatal("ClearProcessSchedule must clear handoff lease")
		}
	})
}

func TestSessionTimerTransitionsEmitScheduleChanges(t *testing.T) {
	t.Parallel()
	changed := make(chan string, 16)
	awaitChange := func(label string) {
		t.Helper()
		select {
		case <-changed:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for SessionScheduleChanged (%s)", label)
		}
	}
	router, st, _ := newTestRouterWith(t, storetest.Clone(t), RouterConfig{
		SessionScheduleChanged: func(id string) {
			select {
			case changed <- id:
			default:
			}
		},
	})
	createTestThread(t, st, "t-sched")
	router.MarkThreadActive("t-sched", "tok-1")

	// 1. Short wakeup arms, emits change, then lapses cleanly at its deadline without grace.
	shortAt := time.Now().Add(60 * time.Millisecond).UnixMilli()
	wakeMeta, _ := json.Marshal(provider.SessionWakeupMeta{ScheduledForUnixMs: shortAt, Label: "Quick ping"})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventSessionWakeup, ThreadID: "t-sched", Meta: wakeMeta, SessionToken: "tok-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("handle wakeup: %v", err)
	}
	awaitChange("wakeup set")
	awaitChange("wakeup lapse")
	if timers := router.LiveSessionTimers("t-sched", time.Now()); len(timers) != 0 {
		t.Fatalf("LiveSessionTimers after lapse = %+v, want empty (no reaper grace)", timers)
	}

	// 2. Due wakeup clears when the wake turn opens (EventTurnStart).
	pastAt := time.Now().Add(-time.Second).UnixMilli()
	pastMeta, _ := json.Marshal(provider.SessionWakeupMeta{ScheduledForUnixMs: pastAt, Label: "Already due"})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventSessionWakeup, ThreadID: "t-sched", Meta: pastMeta, SessionToken: "tok-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("handle past wakeup: %v", err)
	}
	awaitChange("past wakeup set")
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: "t-sched", TurnIndex: 0, SessionToken: "tok-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("handle wake turn start: %v", err)
	}
	awaitChange("due wakeup cleared on turn open")
	if _, ok := router.PendingWakeupAt("t-sched"); ok {
		t.Fatal("expected PendingWakeupAt cleared once due wake turn opened")
	}

	// 3. Cron job surfaces MatchUnixMs (not FireByUnixMs), and MarkThreadActive
	//    session replacement clears it and emits SessionScheduleChanged.
	matchAt := time.Now().Add(5 * time.Minute).UnixMilli()
	fireBy := time.Now().Add(10 * time.Minute).UnixMilli()
	jobsMeta, _ := json.Marshal(provider.ScheduledJobsMeta{
		Jobs: []provider.ScheduledJob{{
			ID: "c1", Cron: "*/5 * * * *", Recurring: true,
			MatchUnixMs: matchAt, FireByUnixMs: fireBy, Label: "Poll CI",
		}},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventScheduledJobs, ThreadID: "t-sched", Meta: jobsMeta, SessionToken: "tok-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("handle cron: %v", err)
	}
	awaitChange("cron set")
	timers := router.LiveSessionTimers("t-sched", time.Now())
	if len(timers) != 1 || timers[0].NextAt != matchAt {
		t.Fatalf("LiveSessionTimers = %+v, want NextAt=%d (MatchUnixMs, not FireByUnixMs=%d)", timers, matchAt, fireBy)
	}
	router.MarkThreadActive("t-sched", "tok-2")
	awaitChange("session replacement drop")
	if timers := router.LiveSessionTimers("t-sched", time.Now()); len(timers) != 0 {
		t.Fatalf("LiveSessionTimers after replacement = %+v, want empty", timers)
	}
}

// TestEmptyPhantomTurnUnclaimsAndReopensDirectSend models the Claude --resume
// dead-session <task-notification> turn: a 1-3 ms empty turn with no
// stop_reason, no output, no started ack, and no echo steals the pending send's
// TurnIndex. Closing that turn must unclaim the send (so PendingSendTurn does
// not bind a request to the empty turn), and the real turn that follows must
// reclaim and reopen TurnIndex cleanly.
func TestEmptyPhantomTurnUnclaimsAndReopensDirectSend(t *testing.T) {
	t.Parallel()
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t-phantom")
	router.MarkThreadActive("t-phantom", "tok-1")

	now := time.Now().UnixMilli()
	if _, err := st.UpsertItem(store.Item{
		ID:        "user:1",
		ThreadID:  "t-phantom",
		TurnIndex: 1,
		Kind:      "user_text",
		Role:      "user",
		Status:    statusCompleted,
		Summary:   "do the follow-up",
		CreatedAt: now,
		UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("insert user row: %v", err)
	}
	router.RegisterPendingSendWithExpectation("t-phantom", "user:1", 1, PendingSendExpectation{
		ProviderItemID: "uuid-real-send",
		Members:        []string{"thread-request:tok-abc"},
	})

	// Phantom turn: system/init steals TurnIndex 1, then closes immediately with empty result.
	if err := router.Handle(provider.ProviderEvent{
		Kind:         provider.EventInit,
		ThreadID:     "t-phantom",
		SessionToken: "tok-1",
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("phantom init: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind:         provider.EventTurnComplete,
		ThreadID:     "t-phantom",
		SessionToken: "tok-1",
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: ""},
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("phantom complete: %v", err)
	}

	if _, state := router.PendingSendTurn("t-phantom", "user:1"); state != PendingSendWaiting {
		t.Fatalf("PendingSendTurn after empty phantom turn = state %d, want PendingSendWaiting (%d)", state, PendingSendWaiting)
	}
	if !router.IsTurnOpenOrAwaitingReopen("t-phantom", 1) {
		t.Fatal("expected IsTurnOpenOrAwaitingReopen(1) to be true after empty phantom turn unclaimed send")
	}

	// Real turn arrives: system/init reclaims TurnIndex 1 and reopens the turns row.
	// Prove there is NO unprotected gap between claimTurnOpeningPendingSend +
	// store.ReopenTurn and setOpenTurn publishing openTurnSet.
	var gateHit, guardedAtGate bool
	router.SetTurnRowWrittenGate(func(threadID string) {
		if threadID == "t-phantom" {
			gateHit = true
			guardedAtGate = router.IsTurnOpenOrAwaitingReopen(threadID, 1)
		}
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind:         provider.EventInit,
		ThreadID:     "t-phantom",
		SessionToken: "tok-1",
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("real init: %v", err)
	}
	router.SetTurnRowWrittenGate(nil)
	if !gateHit {
		t.Fatal("expected turnRowWrittenGate to fire on real init")
	}
	if !guardedAtGate {
		t.Fatal("IsTurnOpenOrAwaitingReopen(1) dropped to false between claim and setOpenTurn")
	}
	openTurn, ok := router.openTurnIndex("t-phantom")
	if !ok || openTurn != 1 {
		t.Fatalf("openTurnIndex after real init = (%d, %v), want (1, true)", openTurn, ok)
	}
	turnRow, found, err := st.GetTurnByThreadIndex("t-phantom", 1)
	if err != nil || !found {
		t.Fatalf("GetTurnByThreadIndex(1): found=%v err=%v", found, err)
	}
	if turnRow.CompletedAt != nil {
		t.Fatalf("reopened turn 1 still has CompletedAt=%v, want nil while real turn runs", *turnRow.CompletedAt)
	}

	// Echo confirms user:1, assistant streams reply into turn 1, turn completes.
	echoMeta, _ := json.Marshal(map[string]any{"provider_item_id": "uuid-real-send"})
	if err := router.Handle(provider.ProviderEvent{
		Kind:         provider.EventUserText,
		ThreadID:     "t-phantom",
		ItemID:       "uuid-real-send",
		Content:      "do the follow-up",
		Meta:         echoMeta,
		SessionToken: "tok-1",
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind:         provider.EventTextDelta,
		ThreadID:     "t-phantom",
		ItemID:       "asst-1",
		Content:      "All done.",
		SessionToken: "tok-1",
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("text delta: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind:         provider.EventTurnComplete,
		ThreadID:     "t-phantom",
		SessionToken: "tok-1",
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"},
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("real complete: %v", err)
	}

	turnRow, found, err = st.GetTurnByThreadIndex("t-phantom", 1)
	if err != nil || !found || turnRow.CompletedAt == nil || turnRow.StopReason != "end_turn" {
		t.Fatalf("settled turn 1 = %+v found=%v err=%v, want completed end_turn", turnRow, found, err)
	}
	if router.IsTurnOpenOrAwaitingReopen("t-phantom", 1) {
		t.Fatal("IsTurnOpenOrAwaitingReopen(1) must be false once the real turn settled")
	}
}

// TestEmptyStopReasonTurnWithPersistedOutputDoesNotUnclaim ensures that a turn
// which produced real assistant output (even with StopReason=="" and no echo)
// is never misclassified as an empty phantom turn.
func TestEmptyStopReasonTurnWithPersistedOutputDoesNotUnclaim(t *testing.T) {
	t.Parallel()
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t-has-out")
	router.MarkThreadActive("t-has-out", "tok-1")

	now := time.Now().UnixMilli()
	if _, err := st.UpsertItem(store.Item{
		ID: "user:1", ThreadID: "t-has-out", TurnIndex: 1,
		Kind: "user_text", Role: "user", Status: statusCompleted,
		Summary: "hello", CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("insert user row: %v", err)
	}
	router.RegisterPendingSendWithExpectation("t-has-out", "user:1", 1, PendingSendExpectation{
		ProviderItemID: "uuid-real",
		Members:        []string{"thread-request:tok-out"},
	})
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventInit, ThreadID: "t-has-out", SessionToken: "tok-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("init: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTextDelta, ThreadID: "t-has-out", ItemID: "asst-1",
		Content: "Real reply", SessionToken: "tok-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("text delta: %v", err)
	}
	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnComplete, ThreadID: "t-has-out", SessionToken: "tok-1",
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: ""}, Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, state := router.PendingSendTurn("t-has-out", "user:1"); state == PendingSendWaiting {
		t.Fatal("turn that persisted assistant text must not unclaim its pending send")
	}
}
