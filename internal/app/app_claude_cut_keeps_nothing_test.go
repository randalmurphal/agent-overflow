package app

import (
	"context"
	"encoding/json"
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
)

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
