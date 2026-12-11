package triage

import (
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// The tests in this file pin how a Claude soft round close (the parent
// message's stop reason, before the CLI turn's `result`) settles an ordinary
// thread's turn, and the turn-end paths beside it: the queue flush at that
// boundary, a plain `result` with no soft close before it and a session
// end after the soft close (docs/architecture/turn-lifecycle.md §Rounds and
// turns). TestDeferredFlushEcho_SecondEchoSettlesPredecessorTurn pins a
// queued echo after a soft close.

// softCloseEvent is a soft round close for thread t1 carrying amid.
func softCloseEvent(amid string, at time.Time) provider.ProviderEvent {
	return provider.ProviderEvent{
		Kind: provider.EventTurnComplete, ThreadID: "t1",
		TurnComplete: &provider.SoftRoundCloseMeta{StopReason: "end_turn", AssistantMessageID: amid},
		Timestamp:    at,
	}
}

func handleEvents(t *testing.T, router *Router, events ...provider.ProviderEvent) {
	t.Helper()
	for _, evt := range events {
		if err := router.Handle(evt); err != nil {
			t.Fatalf("%s: %v", evt.Kind, err)
		}
	}
}

// completedAt is the turn's completion time, 0 while it is open.
func completedAt(turn store.Turn) int64 {
	if turn.CompletedAt == nil {
		return 0
	}
	return *turn.CompletedAt
}

func turnZeroRow(t *testing.T, st *store.Store) store.Turn {
	t.Helper()
	turn, found, err := st.GetTurn("t1:0")
	if err != nil || !found {
		t.Fatalf("turns row t1:0: found=%v err=%v", found, err)
	}
	return turn
}

// A soft close is the boundary the queue flushes at. It flushes after the
// round's provider:turn_completed and the settled turns row, so the next
// turn cannot start inside the one that ended. A running foreground tool of
// the closing turn is force-closed first and does not hold the queue; a live
// background launch does, until its terminal.
func TestSoftCloseFlushesTheQueueAtItsBoundary(t *testing.T) {
	t.Parallel()
	bgMeta := json.RawMessage(`{"toolName":"Bash","is_background":true,"task_id":"task-1"}`)
	for _, tc := range []struct {
		name string
		// work runs during the turn, before the soft close.
		work []provider.ProviderEvent
		// heldBy is the event that releases a queue the soft close kept;
		// zero when the soft close flushes it.
		heldBy provider.ProviderEvent
		// forceClosed names a tool row the soft close must have errored.
		forceClosed string
	}{
		{name: "nothing running"},
		{
			name:        "a running foreground tool of the closing turn",
			work:        []provider.ProviderEvent{makeToolStartEvent("t1", "tool-fg")},
			forceClosed: "tool-fg",
		},
		{
			name: "a live background launch",
			work: []provider.ProviderEvent{
				withMeta(makeToolStartEvent("t1", "bg-tool"), bgMeta),
				withMeta(makeToolCompleteEvent("t1", "bg-tool"), bgMeta),
			},
			heldBy: provider.ProviderEvent{
				Kind: provider.EventBackgroundTaskTerminal, ThreadID: "t1", ItemID: "bg-tool",
				Meta:      json.RawMessage(`{"task_id":"task-1","tool_use_id":"bg-tool","status":"completed","source":"task_updated"}`),
				Timestamp: time.Now(),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			router, st, emissions := newTestRouter(t)
			createTestThread(t, st, "t1")
			type seen struct {
				completed     int
				turnCompleted bool
				// toolStatus is the forceClosed tool row's status.
				toolStatus string
			}
			var dispatched []seen
			router.SetFlushDispatcher(func(threadID string, items []QueuedFlushItem) {
				if len(items) != 1 || items[0].ID != "queue:0" {
					t.Errorf("dispatched %+v, want queue:0", items)
				}
				turn, _, err := st.GetTurn("t1:0")
				if err != nil {
					t.Errorf("turns row at dispatch: %v", err)
				}
				at := seen{
					completed:     len(filterEmissions(emissions.snapshot(), "provider:turn_completed")),
					turnCompleted: turn.CompletedAt != nil,
				}
				if tc.forceClosed != "" {
					tool, found, err := st.GetThreadItem("t1", tc.forceClosed)
					if err != nil || !found {
						t.Errorf("tool %s at dispatch: found=%v err=%v", tc.forceClosed, found, err)
					}
					at.toolStatus = tool.Status
				}
				dispatched = append(dispatched, at)
			})

			handleEvents(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 0, Timestamp: time.Now()})
			handleEvents(t, router, tc.work...)
			router.RegisterQueueItem("t1", makeQueueItem("queue:0", "next question"))
			handleEvents(t, router, softCloseEvent("msg_soft", time.Now()))

			if tc.heldBy.Kind != "" {
				if len(dispatched) != 0 {
					t.Fatalf("the soft close flushed while background work was live: %+v", dispatched)
				}
				if !router.HasQueuedFlushItems("t1") {
					t.Fatal("the soft close dropped the queue it refused to flush")
				}
				handleEvents(t, router, tc.heldBy)
			}
			if len(dispatched) != 1 {
				t.Fatalf("dispatches = %d, want the queued message sent once", len(dispatched))
			}
			if dispatched[0].completed != 1 || !dispatched[0].turnCompleted {
				t.Fatalf("at dispatch: turn_completed emissions = %d, turns row completed = %v; want the round announced and the row settled first",
					dispatched[0].completed, dispatched[0].turnCompleted)
			}
			if tc.forceClosed != "" && dispatched[0].toolStatus != statusErrored {
				t.Fatalf("tool %s at dispatch = %q, want errored before the queue flushed", tc.forceClosed, dispatched[0].toolStatus)
			}
		})
	}
}

func withMeta(evt provider.ProviderEvent, meta json.RawMessage) provider.ProviderEvent {
	evt.Meta = meta
	return evt
}

// A message queued after the soft close is sent at the trailing result's
// late fold: the result is a boundary of its own though it settles nothing.
func TestResultAfterSoftCloseFlushesAMessageQueuedSince(t *testing.T) {
	t.Parallel()
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	rec := &recordingDispatcher{}
	router.SetFlushDispatcher(rec.dispatch)

	handleEvents(t, router,
		provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 0, Timestamp: time.Now()},
		softCloseEvent("msg_soft", time.Now()),
	)
	router.RegisterQueueItem("t1", makeQueueItem("queue:0", "asked after the soft close"))
	handleEvents(t, router, provider.ProviderEvent{
		Kind: provider.EventTurnComplete, ThreadID: "t1", TurnComplete: normalTurnCompleteMeta(), Timestamp: time.Now(),
	})

	if calls := rec.snapshot(); len(calls) != 1 || len(calls[0].Items) != 1 || calls[0].Items[0].ID != "queue:0" {
		t.Fatalf("dispatcher calls = %+v, want queue:0 sent at the result", calls)
	}
	if completed := filterEmissions(emissions.snapshot(), "provider:turn_completed"); len(completed) != 1 {
		t.Fatalf("turn_completed emissions = %d, want only the soft close's", len(completed))
	}
}

// A result with no soft close before it ends the CLI turn: parent content
// after it does not reopen the settled turn, which stays completed. It opens
// the next turn as a provider-started one. Contrast
// TestParentContentResumeReArmsAfterSoftClose, where the soft-closed turn
// reopens.
func TestParentContentAfterAPlainResultDoesNotReopenTheTurn(t *testing.T) {
	t.Parallel()
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	resultAt := time.UnixMilli(1_700_000_001_000)
	handleEvents(t, router,
		provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 0, Timestamp: resultAt.Add(-time.Second)},
		provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", TurnComplete: normalTurnCompleteMeta(), Timestamp: resultAt},
	)
	emissions.reset()

	handleEvents(t, router, parentContentBlockStart("t1", "thinking"))

	for _, e := range filterEmissions(emissions.snapshot(), "provider:turn_started") {
		if e.data.(TurnStartedEvent).TurnIndex == 0 {
			t.Fatalf("parent content after the result reopened turn 0: %+v", e.data)
		}
	}
	if turn := turnZeroRow(t, st); completedAt(turn) != resultAt.UnixMilli() {
		t.Fatalf("turn 0 completed_at = %d, want the result's %d", completedAt(turn), resultAt.UnixMilli())
	}
	if open, ok := router.openTurnIndex("t1"); !ok || open != 1 {
		t.Fatalf("open turn = %d/%v, want a provider-started turn 1", open, ok)
	}
}

// A session that ends after a soft close has no turn open to end: whether
// it died, was cleaned up or was replaced, nothing is synthesized, no round
// is announced, and the turns row keeps what the soft close wrote. A death
// still records its row, on the soft-closed turn, and announces itself.
func TestSessionEndAfterASoftCloseLeavesTheSettledTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, router *Router)
		died bool
	}{
		{"session died", func(t *testing.T, router *Router) {
			handleEvents(t, router, provider.ProviderEvent{
				Kind: provider.EventSessionStatus, ThreadID: "t1", Content: "error",
				Meta: json.RawMessage(`{"reason":"provider process exited unexpectedly","exitCode":1}`), Timestamp: time.Now(),
			})
		}, true},
		{"cleanup", func(t *testing.T, router *Router) { router.CleanupThread("t1") }, false},
		{"replaced session", func(t *testing.T, router *Router) { router.EndReplacedSessionTurn("t1") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			router, st, emissions := newTestRouter(t)
			createTestThread(t, st, "t1")
			softAt := time.UnixMilli(1_700_000_001_000)
			handleEvents(t, router,
				provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 0, Timestamp: softAt.Add(-time.Second)},
				softCloseEvent("msg_soft", softAt),
			)
			emissions.reset()

			tc.end(t, router)

			if completed := filterEmissions(emissions.snapshot(), "provider:turn_completed"); len(completed) != 0 {
				t.Fatalf("turn_completed emissions = %d, want none", len(completed))
			}
			turn := turnZeroRow(t, st)
			if completedAt(turn) != softAt.UnixMilli() || turn.StopReason != "end_turn" ||
				turn.AssistantMessageID != "msg_soft" || turn.ErrorMessage != "" {
				t.Fatalf("turn 0 = completed_at %d stop %q amid %q error %q, want the soft close's %d end_turn msg_soft",
					completedAt(turn), turn.StopReason, turn.AssistantMessageID, turn.ErrorMessage, softAt.UnixMilli())
			}
			if !tc.died {
				return
			}
			if died := filterEmissions(emissions.snapshot(), "provider:session_died"); len(died) != 1 {
				t.Fatalf("session_died emissions = %d, want 1", len(died))
			}
			row, found, err := st.GetThreadItem("t1", sessionDiedNotificationID(0))
			if err != nil || !found || row.TurnIndex != 0 || row.Kind != "notification" {
				t.Fatalf("session_died row = (%+v, %v, %v), want a notification on turn 0", row, found, err)
			}
		})
	}
}

// A replaced session's open turn is ended as truncated: one round
// announcement, and the row closes interrupted.
func TestEndReplacedSessionTurnTruncatesAnOpenTurn(t *testing.T) {
	t.Parallel()
	router, st, emissions := newTestRouter(t)
	createTestThread(t, st, "t1")
	handleEvents(t, router, provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: "t1", TurnIndex: 0, Timestamp: time.Now()})
	emissions.reset()

	router.EndReplacedSessionTurn("t1")

	completed := filterEmissions(emissions.snapshot(), "provider:turn_completed")
	if len(completed) != 1 || completed[0].data.(TurnCompletedEvent).TurnIndex != 0 {
		t.Fatalf("turn_completed emissions = %+v, want one for turn 0", completed)
	}
	if turn := turnZeroRow(t, st); completedAt(turn) == 0 || turn.StopReason != "interrupted" {
		t.Fatalf("turn 0 = completed_at %d stop %q, want completed interrupted", completedAt(turn), turn.StopReason)
	}
	if router.HasInFlightTurnOrRound("t1") {
		t.Fatal("the replaced session's turn is still open")
	}
}
