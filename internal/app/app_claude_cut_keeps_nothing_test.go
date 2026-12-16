package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"

	"github.com/google/uuid"
)

// failedFirstSendThread is a Claude thread whose first send failed before
// Claude started, leaving that message in turn 0, and whose next send
// ran: that message is the session's first native prompt, in turn 1. The
// session file holds it with its answer. Returns the fixture and the row.
func failedFirstSendThread(t *testing.T) (*requestFixture, store.Item) {
	t.Helper()
	f := newRequestFixture(t)
	f.mockClaudeRecordingEchoes(t, "done")
	ctx := context.Background()
	f.app.setStartSessionFn(func(string) error { return errors.New("claude would not start") })
	if _, err := f.app.SendMessageWithOptions(ctx, f.caller.ID, "the failed first", pageSendOptions(uuid.NewString())); err == nil {
		t.Fatal("the send whose start failed was accepted")
	}
	f.app.setStartSessionFn(nil)
	if _, err := f.app.SendMessageWithOptions(ctx, f.caller.ID, "second", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("send after the failed start: %v", err)
	}
	awaitThreadTurnEnd(t, f.app, f.caller.ID, 1)
	items, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	var second store.Item
	for _, item := range items {
		if item.Kind == "user_text" && item.Summary == "second" {
			second = item
		}
	}
	prompt := usermessage.ReadProviderItemID(second.Meta)
	if second.TurnIndex != 1 || prompt == "" {
		t.Fatalf("the second message is in turn %d with provider id %q; want turn 1, echoed", second.TurnIndex, prompt)
	}
	thread, err := f.app.store.GetThread(f.caller.ID)
	if err != nil || thread.SessionRef == "" {
		t.Fatalf("the thread's session ref %q, %v; want the session the second send started", thread.SessionRef, err)
	}
	if first := mustLiveSession(t, f.app.store, f.caller.ID).FirstTurn(); first != 0 {
		t.Fatalf("the live session starts at turn %d, want 0", first)
	}
	ref := thread.SessionRef
	writeClaudeProjectSession(t, testProviderHome(t, f.app), thread.WorkspacePath, ref,
		`{"type":"user","uuid":"`+prompt+`","parentUuid":null,"sessionId":"`+ref+`","message":{"role":"user","content":"second"}}
{"type":"assistant","uuid":"a1","parentUuid":"`+prompt+`","sessionId":"`+ref+`","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
`)
	return f, second
}

// A first send that failed before Claude started leaves its message in
// turn 0, so the next message, the session's first native prompt, is in
// turn 1. A revert to it, a fork from it, and a fork through turn 0 keep
// no message of the session, which the session file reports: each starts
// the next Claude session fresh.
func TestACutBeforeTheFirstPromptAfterAFailedStartStartsFresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cut  func(*App, string, store.Item) (sessionRef, pendingForkRef string, err error)
	}{
		{"revert", func(app *App, threadID string, second store.Item) (string, string, error) {
			if err := rollbackToMessage(app, threadID, second.ID); err != nil {
				return "", "", err
			}
			got, err := app.store.GetThread(threadID)
			return got.SessionRef, got.PendingForkRef, err
		}},
		{"fork-from-message", func(app *App, threadID string, second store.Item) (string, string, error) {
			fork, err := app.ForkThreadFromMessage(ctx, threadID, second.ID)
			return fork.SessionRef, fork.PendingForkRef, err
		}},
		{"fork-by-turn", func(app *App, threadID string, _ store.Item) (string, string, error) {
			failed := 0
			fork, err := app.ForkThread(ctx, threadID, &failed)
			return fork.SessionRef, fork.PendingForkRef, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, second := failedFirstSendThread(t)
			sessionRef, pending, err := tc.cut(f.app, f.caller.ID, second)
			if err != nil || sessionRef != "" || pending != "" {
				t.Fatalf("%s = (%q, %q, %v); want a fresh session", tc.name, sessionRef, pending, err)
			}
		})
	}
}

// mergedFirstMessageThread is a Claude thread that never switched whose
// first two queued messages went out at separate drains before Claude
// picked up the first, and Claude merged them into one transcript entry
// under the second message's uuid. The fold leaves one row, in the second
// message's turn; the first message's turn holds nothing, and the session
// file's merged entry has no parent. Returns the thread and the row.
func mergedFirstMessageThread(t *testing.T, app *App) (store.Thread, store.Item) {
	t.Helper()
	home := testProviderHome(t, app)
	workspace := initGitRepo(t)
	thread := testThread("claude-merged-first")
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = workspace
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	stdinLog := filepath.Join(t.TempDir(), "claude-stdin.jsonl")
	sess, err := claude.NewSession(
		context.Background(), thread.ID,
		claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Cleanup: claude.CleanupDays(0), Binary: writeClaudeStdinRecorderBinary(t, stdinLog), WorkDir: workspace},
		func(provider.ProviderEvent) {},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: "tok", Claude: sess, Liveness: newSessionLiveness(time.Now())})

	messages := []string{"first queued", "second queued"}
	for i, message := range messages {
		dispatchThroughWorker(t, app, thread.ID, []triage.QueuedFlushItem{{ID: fmt.Sprintf("queue:%d", i), Message: message}})
	}
	envelopes := waitForRecordedUserEnvelopes(t, stdinLog, 2)
	uuids := make([]string, 0, 2)
	for _, envelope := range envelopes {
		id, _ := envelope["uuid"].(string)
		uuids = append(uuids, id)
	}
	if err := app.triageRouter().Handle(claudeMergeEchoEvent(t, thread.ID, uuids[0], messages[:1], false)); err != nil {
		t.Fatal(err)
	}
	if err := app.triageRouter().Handle(claudeMergeEchoEvent(t, thread.ID, uuids[1], messages, true)); err != nil {
		t.Fatal(err)
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Summary != strings.Join(messages, agentmeta.JoinSeparator) {
		t.Fatalf("rows after the fold %+v; want the one merged message", items)
	}
	survivor := items[0]
	live := mustLiveSession(t, app.store, thread.ID)
	if survivor.TurnIndex <= live.FirstTurn() {
		t.Fatalf("the merged message is in turn %d, the session's first turn %d; want it past the turn the fold emptied", survivor.TurnIndex, live.FirstTurn())
	}

	const sessionID = "claude-merged-first-session"
	var jsonl strings.Builder
	for _, entry := range []map[string]any{
		{"type": "user", "uuid": uuids[1], "parentUuid": nil, "sessionId": sessionID, "message": map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": messages[0]}, {"type": "text", "text": messages[1]}}}},
		{"type": "assistant", "uuid": "a1", "parentUuid": uuids[1], "sessionId": sessionID, "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "answer to both"}}}},
	} {
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		jsonl.Write(append(line, '\n'))
	}
	writeClaudeProjectSession(t, home, workspace, sessionID, jsonl.String())
	if _, err := app.store.UpdateSessionRef(thread.ID, sessionID); err != nil {
		t.Fatal(err)
	}
	thread.SessionRef = sessionID
	return thread, survivor
}

// A revert to a merged first message, a fork from it, and a fork through
// the turn the merge emptied keep no message of the session, which the
// session file reports: each starts the next Claude session fresh.
func TestACutBeforeAMergedFirstMessageStartsFresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cut  func(*App, store.Thread, store.Item) (sessionRef, pendingForkRef string, err error)
	}{
		{"revert", func(app *App, thread store.Thread, survivor store.Item) (string, string, error) {
			if err := rollbackToMessage(app, thread.ID, survivor.ID); err != nil {
				return "", "", err
			}
			got, err := app.store.GetThread(thread.ID)
			return got.SessionRef, got.PendingForkRef, err
		}},
		{"fork-from-message", func(app *App, thread store.Thread, survivor store.Item) (string, string, error) {
			fork, err := app.ForkThreadFromMessage(ctx, thread.ID, survivor.ID)
			return fork.SessionRef, fork.PendingForkRef, err
		}},
		{"fork-by-turn", func(app *App, thread store.Thread, survivor store.Item) (string, string, error) {
			emptied := survivor.TurnIndex - 1
			fork, err := app.ForkThread(ctx, thread.ID, &emptied)
			return fork.SessionRef, fork.PendingForkRef, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, _ := newAppForFlushQueueRPC(t)
			thread, survivor := mergedFirstMessageThread(t, app)
			sessionRef, pending, err := tc.cut(app, thread, survivor)
			if err != nil || sessionRef != "" || pending != "" {
				t.Fatalf("%s = (%q, %q, %v); want a fresh session", tc.name, sessionRef, pending, err)
			}
		})
	}
}

// A prompt Claude wrote that the app lost (a crash before its echo
// persisted left its turn with no row) is still the session's history: a
// cut after it keeps it, whatever the app's rows show.
func TestACutAfterAPromptTheAppLostKeepsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cut  func(*App, store.Thread) (sessionRef string, err error)
	}{
		{"revert", func(app *App, thread store.Thread) (string, error) {
			if err := rollbackToMessage(app, thread.ID, "user:1"); err != nil {
				return "", err
			}
			got, err := app.store.GetThread(thread.ID)
			return got.SessionRef, err
		}},
		{"fork-from-message", func(app *App, thread store.Thread) (string, error) {
			fork, err := app.ForkThreadFromMessage(ctx, thread.ID, "user:1")
			return fork.SessionRef, err
		}},
		{"fork-by-turn", func(app *App, thread store.Thread) (string, error) {
			first := 0
			fork, err := app.ForkThread(ctx, thread.ID, &first)
			return fork.SessionRef, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp(t)
			home := testProviderHome(t, app)
			workspace := filepath.Join(home, "workspace")
			if err := os.MkdirAll(workspace, 0o700); err != nil {
				t.Fatal(err)
			}
			const sessionID = "lost-prompt-session"
			writeClaudeProjectSession(t, home, workspace, sessionID, `{"type":"user","uuid":"uA","parentUuid":null,"sessionId":"lost-prompt-session","message":{"role":"user","content":"the lost prompt"}}
{"type":"assistant","uuid":"a0","parentUuid":"uA","sessionId":"lost-prompt-session","message":{"role":"assistant","content":[{"type":"text","text":"reply to the lost prompt"}]}}
{"type":"user","uuid":"uB","parentUuid":"a0","sessionId":"lost-prompt-session","message":{"role":"user","content":"second"}}
{"type":"assistant","uuid":"a1","parentUuid":"uB","sessionId":"lost-prompt-session","message":{"role":"assistant","content":[{"type":"text","text":"reply 1"}]}}
`)
			thread := createAppTestThread(t, app, "claude-lost-prompt", "claude", workspace)
			if _, err := app.store.UpdateSessionRef(thread.ID, sessionID); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UnixMilli()
			for turn := range 2 {
				if err := app.store.InsertTurn(store.Turn{TurnID: fmt.Sprintf("turn-%d", turn), ThreadID: thread.ID, TurnIndex: turn, StartedAt: now, CompletedAt: &now}); err != nil {
					t.Fatal(err)
				}
			}
			insertUserItemWithMeta(t, app.store, thread.ID, "user:1", 1, "second", `{"provider_item_id":"uB"}`)
			seedMessageAnchor(t, app.store, thread.ID, "user:1", 1, "uB", "a0")

			sessionRef, err := tc.cut(app, thread)
			if err != nil || sessionRef == "" || sessionRef == sessionID {
				t.Fatalf("%s = (%q, %v); want a slice of the session", tc.name, sessionRef, err)
			}
			assertClaudeSessionText(t, app, workspace, sessionRef, []string{"the lost prompt", "reply to the lost prompt"}, []string{"second"})
		})
	}
}

// A revert that keeps nothing clears the session reference in the
// truncation's transaction. A revert whose provider half ran and whose
// truncation never committed leaves the reference, and its retry finds
// the session and completes.
func TestAnInterruptedRevertThatKeepsNothingCompletesOnRetry(t *testing.T) {
	t.Parallel()
	f, second := failedFirstSendThread(t)
	before, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	stopSessionChecked(t, f.app, f.caller.ID)
	anchor := f.app.resolveMessageAnchor("test", f.caller.ID, second)
	startFresh, err := f.app.rollbackClaudeThreadToMessage(before, mustLiveSession(t, f.app.store, f.caller.ID), testHome(t, f.app), anchor, second)
	if err != nil || !startFresh {
		t.Fatalf("the provider half = (%v, %v); want a fresh start", startFresh, err)
	}
	if got, err := f.app.store.GetThread(f.caller.ID); err != nil || got.SessionRef != before.SessionRef {
		t.Fatalf("the provider half left session ref %q (%v); want %q until the truncation commits", got.SessionRef, err, before.SessionRef)
	}
	if err := rollbackToMessage(f.app, f.caller.ID, second.ID); err != nil {
		t.Fatalf("the retried revert: %v", err)
	}
	got, err := f.app.store.GetThread(f.caller.ID)
	if err != nil || got.SessionRef != "" || got.PendingForkRef != "" {
		t.Fatalf("after the retry: session ref %q, pending %q, %v; want a fresh session", got.SessionRef, got.PendingForkRef, err)
	}
	if _, found, err := f.app.store.GetThreadItem(f.caller.ID, second.ID); err != nil || found {
		t.Fatalf("the reverted message is still there (found=%v, %v)", found, err)
	}
}
