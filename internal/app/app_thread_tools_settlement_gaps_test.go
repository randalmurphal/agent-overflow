package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// TestHeldSpawnDoesNotSettleInBackgroundCompletionWakeGap verifies Case A:
// when a worker's background task finishes while no turn is open, the
// completion sibling drops live_background_active before the provider opens
// the wake turn. The bounded background-wake handoff keeps the held request
// open until the wake turn delivers the real final answer (or until the grace
// expires if no wake turn arrives).
func TestHeldSpawnDoesNotSettleInBackgroundCompletionWakeGap(t *testing.T) {
	t.Parallel()

	t.Run("holds across completion-to-wake-turn gap and settles with wake turn answer", func(t *testing.T) {
		f := newRequestFixture(t)
		f.watchAgentRows()
		callerMidTurn(t, f)
		f.app.triageRouter().SetBackgroundWakeHandoffDelayForTest(30 * time.Second)

		h := newIdleClaudeRequestTarget(t, f)
		ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{
			ThreadID: h.thread.ID, Message: "run build and report", WaitSeconds: 0, Notify: true,
		})
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		// Mark this target as spawned by caller so its send awaits rest.
		now := time.Now().UnixMilli()
		if _, err := f.app.store.AcceptLocalThreadRequest(
			store.ThreadRequest{
				Token: "spawn-link-" + ack.Token, CallerThreadID: f.caller.ID,
				Kind: store.ThreadRequestSpawn, TargetThreadID: h.thread.ID,
				State: store.ThreadRequestAccepted, CreatedAt: now - 10, UpdatedAt: now - 10,
			},
			store.ThreadRequestReceipt{
				Token: "spawn-link-" + ack.Token, OwnerDeviceID: threadReceiptLocalOwner,
				SourceThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn,
				TargetThreadID: h.thread.ID, State: store.ThreadReceiptAccepted,
				CreatedAt: now - 10, UpdatedAt: now - 10,
			},
		); err != nil {
			t.Fatalf("insert spawn link: %v", err)
		}

		head, ok := f.app.triageRouter().PeekPendingSendHeadForTest(h.thread.ID)
		if !ok || head.ExpectedProviderItemID == "" {
			t.Fatalf("missing pending send: %+v", head)
		}
		// Turn 0: echo, start a top-level background Bash, emit intermediate text, finish turn.
		h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
		h.echo(t, head.ExpectedProviderItemID, "run build and report")
		launchMeta, _ := json.Marshal(map[string]any{"task_id": "task-1", "is_background": true})
		if _, err := f.app.store.UpsertItem(store.Item{
			ID: "toolu-bg-1", ThreadID: h.thread.ID, TurnIndex: 0,
			Kind: "tool_call", Role: "assistant", Status: "running",
			Summary: "Bash: make build", ToolName: "Bash", IsBackground: true,
			Meta: string(launchMeta), CreatedAt: now, UpdatedAt: now,
		}, nil); err != nil {
			t.Fatalf("insert bg launch: %v", err)
		}
		if err := f.app.store.UpsertPendingBackgroundTerminal(store.PendingBackgroundTaskTerminal{
			ThreadID: h.thread.ID, TaskID: "task-1", ToolUseID: "toolu-bg-1",
			Status: "completed", Source: "task_updated", CreatedAt: now,
		}); err != nil {
			t.Fatalf("stash bg terminal: %v", err)
		}
		h.text(t, "asst-t0", "Started build in background; waiting for completion.")
		h.turnComplete(t)

		if got := f.request(t, ack.Token).State; got != store.ThreadRequestRunning {
			t.Fatalf("after turn 0 with running bg task: state = %q, want running", got)
		}

		// Background task completes while idle (between Turn 0 and Turn 1).
		notifMeta, _ := json.Marshal(map[string]any{
			"task_id": "task-1", "tool_use_id": "toolu-bg-1", "status": "completed",
		})
		h.frame(t, provider.ProviderEvent{
			Kind: provider.EventBackgroundTaskNotification, ItemID: "toolu-bg-1",
			Content: "Background command completed", Meta: notifMeta,
		})
		// Explicitly run a rest pass in the gap before Turn 1 starts.
		f.app.settleRestedReceipts()
		f.app.threadRequestsWG.Wait()

		if got := f.request(t, ack.Token).State; got != store.ThreadRequestRunning {
			t.Fatalf("during completion-to-wake-turn gap: state = %q, want running (must not settle with Turn 0 text)", got)
		}

		// Turn 1 (wake turn) opens and writes the real final answer.
		h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
		h.text(t, "asst-t1", "Build succeeded with zero errors.")
		h.turnComplete(t)

		f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
		if got := string(f.request(t, ack.Token).Answer); got != "Build succeeded with zero errors." {
			t.Fatalf("settled answer = %q, want Turn 1 answer", got)
		}
	})

	t.Run("mid-turn completion holds across turn end to wake turn gap", func(t *testing.T) {
		f := newRequestFixture(t)
		f.watchAgentRows()
		callerMidTurn(t, f)
		f.app.triageRouter().SetBackgroundWakeHandoffDelayForTest(30 * time.Second)

		h := newIdleClaudeRequestTarget(t, f)
		ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{
			ThreadID: h.thread.ID, Message: "run build mid-turn", WaitSeconds: 0, Notify: true,
		})
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		now := time.Now().UnixMilli()
		if _, err := f.app.store.AcceptLocalThreadRequest(
			store.ThreadRequest{
				Token: "spawn-mid-" + ack.Token, CallerThreadID: f.caller.ID,
				Kind: store.ThreadRequestSpawn, TargetThreadID: h.thread.ID,
				State: store.ThreadRequestAccepted, CreatedAt: now - 10, UpdatedAt: now - 10,
			},
			store.ThreadRequestReceipt{
				Token: "spawn-mid-" + ack.Token, OwnerDeviceID: threadReceiptLocalOwner,
				SourceThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn,
				TargetThreadID: h.thread.ID, State: store.ThreadReceiptAccepted,
				CreatedAt: now - 10, UpdatedAt: now - 10,
			},
		); err != nil {
			t.Fatalf("insert spawn link: %v", err)
		}
		head, _ := f.app.triageRouter().PeekPendingSendHeadForTest(h.thread.ID)
		h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
		h.echo(t, head.ExpectedProviderItemID, "run build mid-turn")
		launchMeta, _ := json.Marshal(map[string]any{"task_id": "task-mid", "is_background": true})
		if _, err := f.app.store.UpsertItem(store.Item{
			ID: "toolu-mid", ThreadID: h.thread.ID, TurnIndex: 0,
			Kind: "tool_call", Role: "assistant", Status: "running",
			Summary: "Bash: make test", ToolName: "Bash", IsBackground: true,
			Meta: string(launchMeta), CreatedAt: now, UpdatedAt: now,
		}, nil); err != nil {
			t.Fatalf("insert bg launch: %v", err)
		}
		if err := f.app.store.UpsertPendingBackgroundTerminal(store.PendingBackgroundTaskTerminal{
			ThreadID: h.thread.ID, TaskID: "task-mid", ToolUseID: "toolu-mid",
			Status: "completed", Source: "task_updated", CreatedAt: now,
		}); err != nil {
			t.Fatalf("stash bg terminal: %v", err)
		}
		// Notification lands BEFORE Turn 0 ends (while openTurnSet is true).
		notifMeta, _ := json.Marshal(map[string]any{
			"task_id": "task-mid", "tool_use_id": "toolu-mid", "status": "completed",
		})
		h.frame(t, provider.ProviderEvent{
			Kind: provider.EventBackgroundTaskNotification, ItemID: "toolu-mid",
			Content: "Background command completed", Meta: notifMeta,
		})
		h.text(t, "asst-mid-t0", "Launching tests now.")
		h.turnComplete(t)

		// Rest pass between Turn 0's result and Turn 1's cascade init must still hold.
		f.app.settleRestedReceipts()
		f.app.threadRequestsWG.Wait()
		if got := f.request(t, ack.Token).State; got != store.ThreadRequestRunning {
			t.Fatalf("after mid-turn completion + Turn 0 end: state = %q, want running", got)
		}

		// Cascade wake turn opens and delivers the real answer.
		h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
		h.text(t, "asst-mid-t1", "Tests passed.")
		h.turnComplete(t)
		f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
		if got := string(f.request(t, ack.Token).Answer); got != "Tests passed." {
			t.Fatalf("settled answer = %q, want Turn 1 answer", got)
		}
	})

	t.Run("settles once handoff expires when provider never opens a wake turn", func(t *testing.T) {
		f := newRequestFixture(t)
		f.watchAgentRows()
		callerMidTurn(t, f)
		f.app.triageRouter().SetBackgroundWakeHandoffDelayForTest(40 * time.Millisecond)

		h := newIdleClaudeRequestTarget(t, f)
		ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{
			ThreadID: h.thread.ID, Message: "kick off job", WaitSeconds: 0, Notify: true,
		})
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		now := time.Now().UnixMilli()
		if _, err := f.app.store.AcceptLocalThreadRequest(
			store.ThreadRequest{
				Token: "spawn-link-" + ack.Token, CallerThreadID: f.caller.ID,
				Kind: store.ThreadRequestSpawn, TargetThreadID: h.thread.ID,
				State: store.ThreadRequestAccepted, CreatedAt: now - 10, UpdatedAt: now - 10,
			},
			store.ThreadRequestReceipt{
				Token: "spawn-link-" + ack.Token, OwnerDeviceID: threadReceiptLocalOwner,
				SourceThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn,
				TargetThreadID: h.thread.ID, State: store.ThreadReceiptAccepted,
				CreatedAt: now - 10, UpdatedAt: now - 10,
			},
		); err != nil {
			t.Fatalf("insert spawn link: %v", err)
		}
		head, _ := f.app.triageRouter().PeekPendingSendHeadForTest(h.thread.ID)
		h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
		h.echo(t, head.ExpectedProviderItemID, "kick off job")
		launchMeta, _ := json.Marshal(map[string]any{"task_id": "task-exp", "is_background": true})
		if _, err := f.app.store.UpsertItem(store.Item{
			ID: "toolu-exp", ThreadID: h.thread.ID, TurnIndex: 0,
			Kind: "tool_call", Role: "assistant", Status: "running",
			Summary: "Bash: short job", ToolName: "Bash", IsBackground: true,
			Meta: string(launchMeta), CreatedAt: now, UpdatedAt: now,
		}, nil); err != nil {
			t.Fatalf("insert launch: %v", err)
		}
		if err := f.app.store.UpsertPendingBackgroundTerminal(store.PendingBackgroundTaskTerminal{
			ThreadID: h.thread.ID, TaskID: "task-exp", ToolUseID: "toolu-exp",
			Status: "completed", Source: "task_updated", CreatedAt: now,
		}); err != nil {
			t.Fatalf("stash terminal: %v", err)
		}
		h.text(t, "asst-exp", "Job launched.")
		h.turnComplete(t)

		notifMeta, _ := json.Marshal(map[string]any{
			"task_id": "task-exp", "tool_use_id": "toolu-exp", "status": "completed",
		})
		h.frame(t, provider.ProviderEvent{
			Kind: provider.EventBackgroundTaskNotification, ItemID: "toolu-exp",
			Content: "done", Meta: notifMeta,
		})
		// Without a wake turn, expiry triggers reassessment and settles cleanly.
		f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
	})
}

// TestIdleDirectSendSurvivesPhantomEmptyResumeTurn verifies Case B:
// sending to an idle Claude thread must NOT settle on a 1-3 ms empty synthetic
// turn (such as Claude --resume draining a dead-session <task-notification>
// ahead of stdin). The real turn that follows settles the request with its
// actual reply.
func TestIdleDirectSendSurvivesPhantomEmptyResumeTurn(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	callerMidTurn(t, f)
	h := newIdleClaudeRequestTarget(t, f)

	ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{
		ThreadID: h.thread.ID, Message: "check the branch", WaitSeconds: 0, Notify: true,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	head, ok := f.app.triageRouter().PeekPendingSendHeadForTest(h.thread.ID)
	if !ok || head.ExpectedProviderItemID == "" {
		t.Fatalf("missing pending send: %+v", head)
	}

	// Phantom empty turn on resume: init + empty result with no stop_reason, no started, no echo.
	h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
	h.frame(t, provider.ProviderEvent{
		Kind:         provider.EventTurnComplete,
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: ""},
	})

	if req := f.request(t, ack.Token); req.State != store.ThreadRequestRunning {
		t.Fatalf("after phantom empty turn: request = %+v, want still running", req)
	}
	if wakes := f.wakes(t, ack.Token); len(wakes) != 0 {
		t.Fatalf("phantom empty turn queued %d wakes, want 0", len(wakes))
	}

	// Real turn starts, echoes our message, streams real answer, and completes.
	h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
	h.echo(t, head.ExpectedProviderItemID, "check the branch")
	h.text(t, "asst-real", "Branch is clean.")
	h.turnComplete(t)

	f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
	if got := string(f.request(t, ack.Token).Answer); got != "Branch is clean." {
		t.Fatalf("answer = %q, want %q", got, "Branch is clean.")
	}
}

// TestLateDeliveryBindingStillRespectsRestGate verifies Case B-3:
// bindRequestDelivery -> settleIfTurnAlreadyEnded must route through
// restSettlement so a late delivery binding for a spawn whose turn ended with
// background work running holds the receipt instead of settling early.
func TestLateDeliveryBindingStillRespectsRestGate(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.watchAgentRows()
	callerMidTurn(t, f)
	h := newIdleClaudeRequestTarget(t, f)

	now := time.Now().UnixMilli()
	token := "late-bind-spawn"
	if _, err := f.app.store.AcceptLocalThreadRequest(
		store.ThreadRequest{
			Token: token, CallerThreadID: f.caller.ID,
			Kind: store.ThreadRequestSpawn, TargetThreadID: h.thread.ID,
			Notify: true, State: store.ThreadRequestAccepted,
			CreatedAt: now, UpdatedAt: now,
		},
		store.ThreadRequestReceipt{
			Token: token, OwnerDeviceID: threadReceiptLocalOwner,
			SourceThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn,
			TargetThreadID: h.thread.ID, State: store.ThreadReceiptAccepted,
			CreatedAt: now, UpdatedAt: now,
		},
	); err != nil {
		t.Fatalf("AcceptLocalThreadRequest: %v", err)
	}
	// Turn 0 already completed while a background task is still running.
	if err := f.app.store.InsertTurn(store.Turn{
		TurnID: h.thread.ID + ":0", ThreadID: h.thread.ID, TurnIndex: 0,
		StartedAt: now,
	}); err != nil {
		t.Fatalf("InsertTurn: %v", err)
	}
	if err := f.app.store.UpdateTurnCompleted(h.thread.ID+":0", now+10, "end_turn", "", "", ""); err != nil {
		t.Fatalf("UpdateTurnCompleted: %v", err)
	}
	if _, err := f.app.store.UpsertItem(store.Item{
		ID: "asst-0", ThreadID: h.thread.ID, TurnIndex: 0,
		Kind: "assistant_text", Role: "assistant", Status: "completed",
		Summary: "Running background task...", CreatedAt: now + 5, UpdatedAt: now + 5,
	}, nil); err != nil {
		t.Fatalf("insert assistant text: %v", err)
	}
	launchMeta, _ := json.Marshal(map[string]any{"task_id": "bg-late", "is_background": true})
	if _, err := f.app.store.UpsertItem(store.Item{
		ID: "toolu-late", ThreadID: h.thread.ID, TurnIndex: 0,
		Kind: "tool_call", Role: "assistant", Status: "running",
		Summary: "Bash: long task", ToolName: "Bash", IsBackground: true,
		Meta: string(launchMeta), CreatedAt: now + 4, UpdatedAt: now + 4,
	}, nil); err != nil {
		t.Fatalf("insert bg task: %v", err)
	}

	// Late delivery binds after Turn 0 already ended: must hold for rest, not settle.
	f.app.bindRequestDelivery(token, h.thread.ID, "idle-tok", "user:0", 0, true)
	f.app.threadRequestsWG.Wait()

	if req := f.request(t, token); req.State != store.ThreadRequestRunning {
		t.Fatalf("after late delivery binding with running bg task: state = %q, want running (held for rest)", req.State)
	}
	if !f.app.restHeld(h.thread.ID, token) {
		t.Fatal("expected receipt gate to be held for rest after late binding")
	}
}

// TestSettleDispatchedIfClaimedTurnEndedForEcholessFastTurn proves that when an
// echo-less provider opens and finishes the send's turn before
// markRequestDispatched installs the running gate, settleDispatchedIfClaimedTurnEnded
// binds and settles the receipt cleanly.
func TestSettleDispatchedIfClaimedTurnEndedForEcholessFastTurn(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.watchAgentRows()
	callerMidTurn(t, f)
	h := newIdleClaudeRequestTarget(t, f)

	now := time.Now().UnixMilli()
	token := "echoless-fast-send"
	if _, err := f.app.store.AcceptLocalThreadRequest(
		store.ThreadRequest{
			Token: token, CallerThreadID: f.caller.ID,
			Kind: store.ThreadRequestSend, TargetThreadID: h.thread.ID,
			Notify: true, State: store.ThreadRequestAccepted,
			CreatedAt: now, UpdatedAt: now,
		},
		store.ThreadRequestReceipt{
			Token: token, OwnerDeviceID: threadReceiptLocalOwner,
			SourceThreadID: f.caller.ID, Kind: store.ThreadRequestSend,
			TargetThreadID: h.thread.ID, State: store.ThreadReceiptAccepted,
			CreatedAt: now, UpdatedAt: now,
		},
	); err != nil {
		t.Fatalf("AcceptLocalThreadRequest: %v", err)
	}
	if _, err := f.app.store.UpsertItem(store.Item{
		ID: "user:0", ThreadID: h.thread.ID, TurnIndex: 0,
		Kind: "user_text", Role: "user", Status: "completed",
		Summary: "quick echo-less task", CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("insert user item: %v", err)
	}
	// Register an echo-less pending send (no ExpectedProviderItemID) and complete its
	// turn BEFORE markRequestDispatched runs, mirroring a fast turn racing dispatchRequest.
	f.app.triageRouter().RegisterPendingSendWithExpectation(h.thread.ID, "user:0", 0, triage.PendingSendExpectation{
		Members: []string{threadRequestSendID(token)},
	})
	h.frame(t, provider.ProviderEvent{Kind: provider.EventInit})
	h.text(t, "asst-fast", "Fast echo-less reply.")
	h.turnComplete(t)

	f.app.threadTools().markRequestDispatched(token, h.thread.ID, "idle-tok", "user:0")
	f.app.settleDispatchedIfClaimedTurnEnded(token, h.thread.ID, "idle-tok", "user:0")
	f.app.threadRequestsWG.Wait()

	f.awaitRequestState(t, token, store.ThreadRequestFinished)
	if got := string(f.request(t, token).Answer); got != "Fast echo-less reply." {
		t.Fatalf("settled answer = %q, want %q", got, "Fast echo-less reply.")
	}
}

func newIdleClaudeRequestTarget(t *testing.T, f *requestFixture) *heldRequestTarget {
	t.Helper()
	f.mockClaude(t, "read the wake")
	workspace := initGitRepo(t)
	thread, err := createTestThread(t, f.app, string(provider.Claude), workspace, "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	stdinLog := filepath.Join(t.TempDir(), "claude-stdin.jsonl")
	sessionEvents := &atomic.Pointer[func(provider.ProviderEvent)]{}
	sess, err := claude.NewSession(context.Background(), thread.ID,
		claude.Config{Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeClaudeStdinRecorderBinary(t, stdinLog), WorkDir: workspace},
		forwardTo(sessionEvents))
	if err != nil {
		t.Fatalf("claude.NewSession: %v", err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	f.app.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude), Token: "idle-tok", Claude: sess,
		Liveness: newSessionLiveness(time.Now()),
	})
	f.app.triageRouter().MarkThreadActive(thread.ID, "idle-tok")
	return &heldRequestTarget{
		f: f, thread: thread,
		handle:        startedSessionEventHandler(f.app, thread.ID, "idle-tok", string(provider.Claude)),
		stdinLog:      stdinLog,
		sessionEvents: sessionEvents,
	}
}
