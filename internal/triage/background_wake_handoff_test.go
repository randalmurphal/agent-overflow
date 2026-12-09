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
		router.SetBackgroundWakeHandoffDelayForTest(2 * time.Second)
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

	t.Run("clear process schedule cancels handoff lease", func(t *testing.T) {
		router, st, _ := newTestRouter(t)
		createTestThread(t, st, "t-clear")
		router.SetBackgroundWakeHandoffDelayForTest(2 * time.Second)
		router.MarkThreadActive("t-clear", "tok-clear")
		router.armBackgroundWakeHandoff("t-clear", "tok-clear", "Bash: sleep 1")
		if !router.HasPendingBackgroundWake("t-clear") {
			t.Fatal("expected handoff armed")
		}
		router.ClearProcessSchedule("t-clear")
		if router.HasPendingBackgroundWake("t-clear") {
			t.Fatal("ClearProcessSchedule must clear handoff lease")
		}
	})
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

	// Real turn arrives: system/init reclaims TurnIndex 1 and reopens the turns row.
	if err := router.Handle(provider.ProviderEvent{
		Kind:         provider.EventInit,
		ThreadID:     "t-phantom",
		SessionToken: "tok-1",
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("real init: %v", err)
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
}
