package app

import (
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"

	"context"

	"github.com/google/uuid"
)

// writeStdinCapturingClaudeBinary mints a fake `claude` that appends every
// stdin line to capturePath before answering. The outbound user envelope is
// the only place the slash guard is observable — the guard rewrites the
// content on its way to the CLI, so nothing in the store or on the event bus
// can tell a guarded send from an unguarded one.
func writeStdinCapturingClaudeBinary(t *testing.T, capturePath string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude-capture.sh")
	script := `#!/bin/sh
set -eu
while IFS= read -r line; do
    printf '%s\n' "$line" >> ` + capturePath + `
    case "$line" in
        *'"type":"control_request"'*)
            reqid=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
            printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{}}}\n' "$reqid"
            ;;
    esac
done
`
	mockexec.Write(t, path, script)
	return path
}

// capturedUserMessageTexts returns the concatenated text blocks of every
// outbound `user` envelope the fake CLI has seen so far, in order.
func capturedUserMessageTexts(t *testing.T, capturePath string) []string {
	t.Helper()
	raw, err := os.ReadFile(capturePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read capture: %v", err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var envelope struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			continue
		}
		if envelope.Type != "user" {
			continue
		}
		var text strings.Builder
		for _, block := range envelope.Message.Content {
			if block.Type == "text" {
				text.WriteString(block.Text)
			}
		}
		out = append(out, text.String())
	}
	return out
}

func waitForCapturedUserMessages(t *testing.T, capturePath string, want int) []string {
	t.Helper()
	var texts []string
	waitfor.Until(t, fmt.Sprintf("%d outbound user messages", want), func() bool {
		texts = capturedUserMessageTexts(t, capturePath)
		return len(texts) >= want
	})
	return texts
}

// installCapturingClaudeSession registers a live Claude session on the App
// whose subprocess records everything written to its stdin.
func installCapturingClaudeSession(t *testing.T, app *App, thread store.Thread, capturePath string) {
	t.Helper()
	sess, err := claude.NewSession(
		context.Background(),
		thread.ID,
		claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Retention: claude.UserHomeRetention(0), Binary: writeStdinCapturingClaudeBinary(t, capturePath), WorkDir: thread.WorkspacePath},
		func(provider.ProviderEvent) {},
	)
	if err != nil {
		t.Fatalf("claude.NewSession: %v", err)
	}
	t.Cleanup(func() { closeSessionChecked(t, sess) })
	// The mode a session started from the row runs in.
	app.sessionManager().put(thread.ID, session{
		Provider:      string(provider.Claude),
		Token:         "provider-command-token",
		Claude:        sess,
		LaunchOptions: provider.SessionOptions{RuntimeMode: provider.NormalizeRuntimeMode(thread.RuntimeMode)},
	})
}

func newClaudeThreadForProviderCommandTest(t *testing.T, app *App, id string) store.Thread {
	t.Helper()
	thread := testThread(id)
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	return thread
}

// A command-shaped opener always belongs to Claude's native command router.
// Command discovery is asynchronous and must not decide whether Enter sends
// the same text as a command or model prose.
func TestSendMessageWithOptions_CommandRoutingDoesNotDependOnDiscovery(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}}))

	thread := newClaudeThreadForProviderCommandTest(t, app, "thread-provider-command")
	capturePath := filepath.Join(t.TempDir(), "stdin.ndjson")
	installCapturingClaudeSession(t, app, thread, capturePath)

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "/usage", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("SendMessageWithOptions: %v", err)
	}
	texts := waitForCapturedUserMessages(t, capturePath, 1)
	if texts[0] != "/usage" {
		t.Fatalf("known command reached the CLI as %q, want %q", texts[0], "/usage")
	}

	acknowledgeMockClaudeSend(t, app, thread.ID)
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "/not-discovered argument", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("unknown SendMessageWithOptions: %v", err)
	}
	texts = waitForCapturedUserMessages(t, capturePath, 2)
	if texts[1] != "/not-discovered argument" {
		t.Fatalf("undiscovered command reached the CLI as %q, want native routing", texts[1])
	}
}

// Native command routing is a property of user-authored text, so a queued
// command keeps the same behavior without a discovered-command classification
// crossing the queue boundary.
func TestRegisterQueueItem_CommandRoutingSurvivesFlushBoundary(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)

	thread := newClaudeThreadForProviderCommandTest(t, app, "thread-queued-provider-command")
	capturePath := filepath.Join(t.TempDir(), "stdin.ndjson")
	installCapturingClaudeSession(t, app, thread, capturePath)

	// An open turn is what makes the message queue rather than send
	// directly, and on Claude it is also the eager-persist branch.
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind:      provider.EventTurnStart,
		ThreadID:  thread.ID,
		TurnIndex: 0,
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("EventTurnStart: %v", err)
	}

	_, err := app.RegisterQueueItem(context.Background(), thread.ID, "/usage", SendMessageOptions{})
	if err != nil {
		t.Fatalf("RegisterQueueItem: %v", err)
	}
	texts := waitForCapturedUserMessages(t, capturePath, 1)
	if texts[0] != "/usage" {
		t.Fatalf("queued command reached the CLI as %q, want %q", texts[0], "/usage")
	}
}

func TestInjectedQueueTextKeepsSlashGuardAcrossFlushBoundary(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := newClaudeThreadForProviderCommandTest(t, app, "thread-queued-injected-prose")
	capturePath := filepath.Join(t.TempDir(), "stdin.ndjson")
	installCapturingClaudeSession(t, app, thread, capturePath)

	if _, err := app.registerQueueItem(
		thread.ID,
		"/workflow was mentioned by a wake",
		SendMessageOptions{},
		injectedQueueOptions{preserveDraft: true},
	); err != nil {
		t.Fatalf("registerQueueItem: %v", err)
	}
	texts := waitForCapturedUserMessages(t, capturePath, 1)
	if texts[0] != "\n/workflow was mentioned by a wake" {
		t.Fatalf("injected queue text reached the CLI as %q, want guarded prose", texts[0])
	}
}
