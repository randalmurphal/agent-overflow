package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/triage"
)

// writeCodexSteerBinary mints a fake codex app-server that knows how to
// answer the JSON-RPC methods the SteerMessageWithOptions path drives:
// initialize, thread/start, and turn/steer. The steer reply path is
// parameterized so individual tests can simulate the wire returning
// success or NoActiveTurn.
func writeCodexSteerBinary(t *testing.T, threadID, steerOutcome string) string {
	t.Helper()

	// steerBranch / startBranch are embedded into the outer fmt.Sprintf
	// template via %s verbs, so their own printf format specs need ONE
	// % (not %%) — the outer Sprintf is the only layer that strips a
	// percent here.
	silent := `: # simulate an accepted write whose JSON-RPC ack never arrives`
	steerBranch := `printf '{"jsonrpc":"2.0","id":%s,"result":{"turnId":"steer-turn"}}\n' "$id"`
	startBranch := `printf '{"jsonrpc":"2.0","id":%s,"result":{"turnId":"start-turn"}}\n' "$id"`
	switch steerOutcome {
	case "ok":
	case "no-active-turn":
		steerBranch = `printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"NoActiveTurn"}}\n' "$id"`
	case "refused":
		steerBranch = `printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"steer refused"}}\n' "$id"`
	case "not-steerable":
		steerBranch = `printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32600,"message":"a review is running","data":{"codexErrorInfo":{"activeTurnNotSteerable":{"turnKind":"review"}}}}}\n' "$id"`
	case "timeout":
		steerBranch = silent
	case "start-timeout":
		startBranch = silent
	case "started-timeout", "started-eof", "echo-timeout", "echo-eof":
		startBranch = fmt.Sprintf(`printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"%s","turn":{"id":"turn-1"}}}\n'`, threadID)
		if strings.HasPrefix(steerOutcome, "echo-") {
			startBranch += fmt.Sprintf(`
        client=$(printf '%%s' "$line" | sed -n 's/.*"clientUserMessageId":"\([^"]*\)".*/\1/p')
        printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-1","item":{"id":"wire-user-1","type":"userMessage","clientId":"%%s","content":[{"type":"text","text":"start me"}]}}}\n' "$client"`, threadID)
		}
		if strings.HasSuffix(steerOutcome, "-eof") {
			startBranch += "\n        exit 0"
		}
	case "start-eof":
		startBranch = "exit 0"
	case "no-active-turn+start-timeout":
		steerBranch = `printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"NoActiveTurn"}}\n' "$id"`
		startBranch = silent
	default:
		t.Fatalf("writeCodexSteerBinary: unknown steerOutcome %q", steerOutcome)
	}

	script := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line; do
    id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
    if [ -z "$id" ]; then
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/start"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"%s"}}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/steer"'; then
        %s
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/start"'; then
        %s
        continue
    fi
%s    printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
done
`, threadID, steerBranch, startBranch, testutil.MockCodexUnsubscribeShell)

	path := filepath.Join(t.TempDir(), "codex-steer.sh")
	mockexec.Write(t, path, script)
	return path
}

// installSteerTestSession registers an active codex Session on the App
// and pre-seeds activeTurnID so Steer doesn't short-circuit on the
// "no local active turn" branch (that branch is already covered at the
// codex.Session unit level). Returns the constructed session so the
// caller can Close() it via t.Cleanup.
func installSteerTestSession(t *testing.T, app *App, thread store.Thread, steerOutcome string) *codex.Session {
	t.Helper()
	return installSteerTestSessionWithEvents(t, app, thread, steerOutcome, func(provider.ProviderEvent) {})
}

// installSteerTestSessionWithEvents is installSteerTestSession with the
// session's own events, such as its disconnect at Close, handed to onEvent.
func installSteerTestSessionWithEvents(t *testing.T, app *App, thread store.Thread, steerOutcome string, onEvent func(provider.ProviderEvent)) *codex.Session {
	t.Helper()
	return installCodexTestSessionWithEvents(t, app, thread, writeCodexSteerBinary(t, thread.ID+"-codex", steerOutcome), onEvent)
}

// installCodexTestSessionWithEvents is installSteerTestSession over a fake
// app-server of the caller's own, with the session's own events handed to
// onEvent.
func installCodexTestSessionWithEvents(t *testing.T, app *App, thread store.Thread, binary string, onEvent func(provider.ProviderEvent)) *codex.Session {
	t.Helper()
	sess, err := codex.NewSession(
		context.Background(),
		thread.ID,
		codex.Config{
			Home:    providertest.Home(),
			Reaper:  procutiltest.Reaper(),
			Binary:  binary,
			WorkDir: thread.WorkspacePath,
		},
		onEvent,
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })

	// Pre-seed an active turn id so Steer doesn't trip the
	// no-active-turn-yet guard. The triage / store layers are
	// independent of this session-local id; the test exercises the
	// wire dispatch + persistence wiring, not turn discovery.
	codex.SetActiveTurnIDForTest(sess, "active-turn")
	return sess
}

func TestDirectStartMissingReply(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"start-timeout", "started-timeout", "echo-timeout", "start-eof", "started-eof", "echo-eof"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			app, _ := setupE2EApp(t)
			thread, err := createTestThread(t, app, string(provider.Codex), t.TempDir(), "gpt-5.4", "chat")
			if err != nil {
				t.Fatal(err)
			}
			bin := writeCodexSteerBinary(t, thread.ID+"-codex", outcome)
			if _, err := app.settings.Update(map[string]any{"codexBinaryPath": bin}); err != nil {
				t.Fatal(err)
			}
			// An automatic reconnect would clear the dead session's pending sends.
			app.autoReconnectLockForTest = func(id string) { app.markAutoReconnectAttempted(id) }
			if err := app.startSessionTakingLock(t.Context(), thread.ID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stopSessionChecked(t, app, thread.ID) })
			sess, _ := app.sessionManager().get(thread.ID)
			codex.SetRequestTimeoutForTest(sess.Codex, 500*time.Millisecond)
			sendID := uuid.NewString()
			send := func() error {
				_, err := app.SendMessageWithOptions(t.Context(), thread.ID, "start me", pageSendOptions(sendID))
				return err
			}
			var sendErr error
			if outcome == "echo-eof" {
				// Hold the echo behind the worker until the sender waits for it.
				if err := app.providerEvents.stall(thread.ID); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- send() }()
				q := app.providerEvents.lookup(thread.ID)
				waitUntil(t, 3*time.Second, func() bool {
					q.mu.Lock()
					defer q.mu.Unlock()
					return q.changed != nil || len(done) != 0
				})
				if err := app.providerEvents.releaseStall(thread.ID); err != nil {
					t.Fatal(err)
				}
				sendErr = <-done
			} else {
				sendErr = send()
			}
			waitProviderEvents(t, app, thread.ID)
			echoed := strings.HasPrefix(outcome, "echo-")
			if echoed {
				if sendErr != nil {
					t.Errorf("confirmed send returned %v", sendErr)
				}
			} else if code, msg, _ := errorsx.PublicDetails(sendErr); code != "send_unconfirmed" || !strings.Contains(msg, "may already have been sent") {
				t.Errorf("missing uncertainty warning: %v", sendErr)
			}
			timeout := strings.HasSuffix(outcome, "-timeout")
			if got := app.triageRouter().HasPendingSendForThread(thread.ID); got != (timeout && !echoed) {
				t.Errorf("pending = %t after %s", got, outcome)
			}
			if timeout {
				_, found, err := app.store.FindUserTextItemBySendID(thread.ID, sendID)
				if err != nil || found != echoed {
					t.Fatalf("user row present = %t, echoed = %t: %v", found, echoed, err)
				}
				turn, found, err := app.store.GetTurnByThreadIndex(thread.ID, 0)
				if err != nil || found != (outcome != "start-timeout") || turn.CompletedAt != nil {
					t.Errorf("provider turn changed: %+v found=%t err=%v", turn, found, err)
				}
			}
			items, err := app.store.ListItems(thread.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range items {
				if strings.Contains(it.Summary, "Failed to send") {
					t.Errorf("false failure: %s", it.Summary)
				}
			}
		})
	}
}

func TestUnconfirmedReplacement(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread := e2eThread("resend-no-reply", string(provider.Codex), t.TempDir())
	thread.SessionRef = "codex-source"
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	insertUserItemWithMeta(t, app.store, thread.ID, "user:0", 0, "original", `{"provider_item_id":"provider-user-0"}`)
	insertAssistantTextItem(t, app.store, thread.ID, "assistant:0", 0, "response")
	insertCodexTurn(t, app.store, thread.ID, 0, "turn-a")
	seedMessageAnchor(t, app.store, thread.ID, "user:0", 0, "", "")
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": writeCodexSteerBinary(t, thread.ID+"-codex", "start-eof")}); err != nil {
		t.Fatal(err)
	}
	sendID := uuid.NewString()
	result, err := app.RevertConversationAndResendMessage(t.Context(), thread.ID, "user:0", RevertAndResendOptions{Content: "edited", SendID: sendID})
	if err != nil || result.Cut == nil || result.Failure == "" || !strings.Contains(result.Warning, "may already have been sent") {
		t.Fatalf("resend result=%+v err=%v", result, err)
	}
	if draft, found, err := app.store.GetThreadDraft(thread.ID); err != nil || !found || draft.Content != "edited" {
		t.Fatalf("draft=%+v err=%v", draft, err)
	}
	if item, found, err := app.store.FindUserTextItemBySendID(thread.ID, sendID); err != nil || !found || item.Summary != "edited" {
		t.Fatalf("replacement=%+v err=%v", item, err)
	}
}

func TestUnconfirmedACPPromptWithClientUUID(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	thread := e2eThread("unconfirmed-acp", string(provider.Agy), t.TempDir())
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	insertUserItemWithMeta(t, app.store, thread.ID, "user:0", 0, "start me", `{"provider_item_id":"client-uuid"}`)
	item, found, err := app.store.GetThreadItem(thread.ID, "user:0")
	if err != nil || !found {
		t.Fatal("missing pending prompt", err)
	}
	app.triageRouter().RegisterPendingSendWithExpectation(thread.ID, item.ID, 0, triage.PendingSendExpectation{})
	err = app.resolveDirectSendError(item, acp.ErrPromptUnconfirmed)
	if code, _, _ := errorsx.PublicDetails(err); code != "send_unconfirmed" {
		t.Errorf("client UUID counted as delivery: %v", err)
	}
	if app.triageRouter().HasPendingSendForThread(thread.ID) {
		t.Error("closed prompt still pending")
	}
}
