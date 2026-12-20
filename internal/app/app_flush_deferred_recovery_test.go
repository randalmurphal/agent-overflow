package app

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
)

func TestDeferredWriteAtRestart(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"ok", "interrupt", "timeout", "no-active-turn+start-timeout", "not-steerable"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			kind := outcome
			if kind == "interrupt" {
				kind = "ok"
			}
			q := newCodexQueueSteering(t, kind)
			thread := q.thread.ID
			sess, _ := q.app.sessionManager().get(thread)
			codex.SetRequestTimeoutForTest(sess.Codex, 500*time.Millisecond)
			id, sendID := queueHeldPersonMessage(t, q.app, thread, "keep this")
			q.flush(t)
			if outcome == "interrupt" {
				token := q.app.triageRouter().MarkFlushSendsInterrupted(thread, 3)
				q.app.continueAfterInterrupt(thread, sess, token, false)
			}
			written := outcome != "not-steerable"
			if q.sent(id) != written {
				t.Fatalf("pending echo = %t, want %t", q.sent(id), written)
			}
			path := filepath.Join(t.TempDir(), "restart.db")
			if err := q.app.store.SnapshotTo(path); err != nil {
				t.Fatal(err)
			}
			after, _ := setupE2EAppOn(t, path, t.TempDir())
			if _, found, err := after.findRecordedSend(thread, sendID); err != nil || !found {
				t.Errorf("lost send identity: %v", err)
			}
			after.settlePriorInstance()
			after.restoreDurableFlushQueueAtBoot()
			after.restoreDurableFlushQueueAtBoot()
			requireDraft(t, after, thread, "keep this")
			draft, err := after.GetDraft(thread)
			if err != nil || draft.UnconfirmedSend != written {
				t.Errorf("uncertain=%t, want %t: %v", draft.UnconfirmedSend, written, err)
			}
		})
	}
}

func TestDeferredEchoClearsRecovery(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"ok", "no-active-turn"} {
		t.Run(outcome, func(t *testing.T) {
			q := newCodexQueueSteering(t, outcome)
			thread := q.thread.ID
			var sendID string
			if outcome == "ok" {
				_, sendID = queueHeldPersonMessage(t, q.app, thread, "hello")
			} else if _, err := q.app.registerQueueItem(thread, "hello", SendMessageOptions{}, injectedQueueOptions{preserveDraft: true, held: true}); err != nil {
				t.Fatal(err)
			}
			q.flush(t)
			rows, err := q.app.store.ListFlushRecoveryItems(thread)
			if err != nil || len(rows) != 1 || rows[0].DispatchItemID == "" {
				t.Fatalf("before echo: %+v %v", rows, err)
			}
			if sendID != "" {
				if result, err := q.withdraw(t, sendID); err != nil || result != queueRemovalDispatched {
					t.Fatalf("withdraw: %v %v", result, err)
				}
			}
			pending := q.app.triageRouter().UnconfirmedFlushSends(thread)
			if len(pending) != 1 || pending[0].UserItemID != rows[0].DispatchItemID {
				t.Fatalf("binding: %+v, pending: %+v", rows, pending)
			}
			codexUserEcho(t, q.app, thread, "wire", rows[0].DispatchItemID, "hello")
			if rows, err := q.app.store.ListFlushRecoveryItems(thread); err != nil || len(rows) != 0 {
				t.Fatalf("after echo: %+v %v", rows, err)
			}
		})
	}
}

func TestDeferredClaudeEchoBeforeWriteReturns(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := newClaudeThreadForProviderCommandTest(t, app, "joined-early")
	installCapturingClaudeSession(t, app, thread, filepath.Join(t.TempDir(), "wire"))
	app.flushSteerForTest = func(threadID string) {
		rows, err := app.store.ListFlushRecoveryItems(threadID)
		if err != nil || len(rows) != 2 || rows[0].DispatchItemID == "" || rows[0].DispatchItemID != rows[1].DispatchItemID {
			t.Errorf("before echo: %+v %v", rows, err)
		}
		head, ok := app.triageRouter().PeekPendingSendHeadForTest(threadID)
		if !ok || head.ExpectedProviderItemID == "" {
			t.Error("missing Claude correlation")
			return
		}
		if err := app.triageRouter().Handle(provider.ProviderEvent{Kind: provider.EventUserText, ThreadID: threadID, Content: "first" + joinedFlushSeparator + "second", Meta: json.RawMessage(fmt.Sprintf(`{"provider_item_id":%q}`, head.ExpectedProviderItemID)), Timestamp: time.Now()}); err != nil {
			t.Error(err)
		}
	}
	_, a := queueHeldPersonMessage(t, app, thread.ID, "first")
	_, b := queueHeldPersonMessage(t, app, thread.ID, "second")
	if !app.triageRouter().FlushQueuedItems(thread.ID) {
		t.Fatal("no dispatch")
	}
	app.flushDispatch.wg.Wait()
	if rows, err := app.store.ListFlushRecoveryItems(thread.ID); err != nil || len(rows) != 0 {
		t.Fatalf("after echo: %+v %v", rows, err)
	}
	for _, id := range []string{a, b} {
		row, found, err := app.store.FindUserTextItemBySendID(thread.ID, id)
		if err != nil || !found || row.Summary != "first"+joinedFlushSeparator+"second" {
			t.Fatalf("joined row: %+v %v", row, err)
		}
	}
}

func TestDeferredInterruptResend(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"ok", "start-eof", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			wire := outcome
			if outcome == "cancel" {
				wire = "ok"
			}
			q := newCodexQueueSteering(t, wire)
			id := q.thread.ID
			queueHeldPersonMessage(t, q.app, id, "one")
			queueHeldPersonMessage(t, q.app, id, "two")
			q.flush(t)
			sess, _ := q.app.sessionManager().get(id)
			token := q.app.triageRouter().MarkFlushSendsInterrupted(id, 3)
			q.app.continueAfterInterrupt(id, sess, token, false)
			if wire == "ok" {
				rows, err := q.app.store.ListFlushRecoveryItems(id)
				if err != nil || len(rows) != 2 || rows[0].DispatchItemID == "" || rows[0].DispatchItemID != rows[1].DispatchItemID {
					t.Fatalf("resend bindings: %+v %v", rows, err)
				}
				if _, found, err := q.app.store.GetThreadItem(id, rows[0].DispatchItemID); err != nil || found {
					t.Errorf("resend in history before consumption: found=%v err=%v", found, err)
				}
				if pending := q.app.triageRouter().UnconfirmedFlushSends(id); len(pending) != 1 || len(pending[0].QueueMembers) != 2 || len(pending[0].JoinedParts) != 2 {
					t.Errorf("pending resend = %+v", pending)
				}
				if outcome == "cancel" {
					// ACP can cancel the new prompt before it confirms. The
					// transfer back must retire every member of the group.
					stamp := q.app.triageRouter().MarkFlushSendsInterrupted(id, 4)
					_, cancelled := q.app.triageRouter().TakeInterruptedFlushSends(id, stamp, true)
					q.app.restoreInterruptedFlushesForReason(id, cancelled, queueRestoredReasonSessionDied)
				} else {
					codexUserEcho(t, q.app, id, "merged", rows[0].DispatchItemID, "one\n\ntwo")
					if item, found, err := q.app.store.GetThreadItem(id, rows[0].DispatchItemID); err != nil || !found || item.Summary != "one"+agentmeta.JoinSeparator+"two" {
						t.Fatalf("confirmed resend = %+v err=%v", item, err)
					}
				}
			}
			if outcome != "ok" {
				draft, err := q.app.GetDraft(id)
				if err != nil || !draft.UnconfirmedSend || draft.Content != "one\n\ntwo" {
					t.Fatalf("uncertain resend: %+v %v", draft, err)
				}
			}
			if rows, err := q.app.store.ListFlushRecoveryItems(id); err != nil || len(rows) != 0 {
				t.Fatalf("after resend: %+v %v", rows, err)
			}
			if q.app.triageRouter().HasPendingSendForThread(id) {
				t.Error("resend still pending")
			}
		})
	}
}
