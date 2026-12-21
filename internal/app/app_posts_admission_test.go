package app

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/agenthome"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"

	"github.com/google/uuid"
)

// postsMarks maps each top-level row of threadID to whether it carries
// the posts marker, once the thread holds an answer.
func postsMarks(t *testing.T, a *App, threadID string) map[string]bool {
	t.Helper()
	var rows []store.Item
	waitfor.Until(t, "the thread to hold the answer", func() bool {
		var err error
		if rows, err = a.store.ListItems(threadID); err != nil {
			t.Fatalf("list items: %v", err)
		}
		for _, row := range rows {
			if row.Kind == "assistant_text" {
				return true
			}
		}
		return false
	})
	marks := map[string]bool{}
	for _, row := range rows {
		if row.ParentID == "" {
			marks[row.Kind] = marks[row.Kind] || row.Posts == store.PostsTurn
		}
	}
	return marks
}

// A message another thread sends to an assistant with no session starts
// the assistant's session, a posts session, and the turn the message
// opens is a posts turn: the message's row, which the send persisted
// before the session existed, ends marked, as does the answer.
func TestAColdSendFromAnotherThreadOpensAPostsTurn(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.mockClaude(t, "on it")
	target, _ := f.assistantTarget(t, "Reviewer.")

	ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{ThreadID: target.ID, Message: "look", WaitSeconds: 20})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)

	marks := postsMarks(t, f.app, target.ID)
	if !marks["user_text"] || !marks["assistant_text"] {
		t.Fatalf("rows of the posts turn marked by kind = %v, want the message and the answer marked", marks)
	}
}

// Admission is one answer at the session's registration: an assistant's
// current thread given the thread tools, with the tools switched on. Each
// input that is missing leaves the session ordinary, and no row of its
// turn is marked.
func TestPostsAdmissionNeedsEveryInput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		assistant bool
		setup     func(*testing.T, *App, store.Thread)
		want      bool
	}{
		{name: "admitted", assistant: true, want: true},
		{name: "not an assistant's thread", assistant: false},
		{name: "thread tools switched off", assistant: true, setup: func(t *testing.T, a *App, _ store.Thread) {
			if _, err := a.settings.Update(map[string]any{"threadToolsEnabled": false}); err != nil {
				t.Fatalf("switch thread tools off: %v", err)
			}
		}},
		{name: "thread tools off for the thread", assistant: true, setup: func(_ *testing.T, a *App, thread store.Thread) {
			a.threadMCPServer().SetThreadEnabled(thread.ID, false)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			f.mockClaudeRecordingEchoes(t, "on it")
			thread := f.caller
			if tc.assistant {
				thread, _ = f.assistantTarget(t, "Helper.")
			}
			if tc.setup != nil {
				tc.setup(t, f.app, thread)
			}
			if _, err := f.app.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
				t.Fatalf("SendMessage: %v", err)
			}
			marks := postsMarks(t, f.app, thread.ID)
			if marks["user_text"] != tc.want || marks["assistant_text"] != tc.want {
				t.Fatalf("rows marked by kind = %v, want marked %v", marks, tc.want)
			}
		})
	}
}

// An assistant's session block ends with the posts bullet exactly when the
// session is a posts session: the admission the start decided, not the
// thread's record alone.
func TestOnlyAPostsSessionsBlockCarriesThePostsBullet(t *testing.T) {
	t.Parallel()
	for _, posts := range []bool{true, false} {
		t.Run(map[bool]string{true: "posts session", false: "thread tools switched off"}[posts], func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			target, _ := f.assistantTarget(t, "Helper.")
			record := filepath.Join(t.TempDir(), "argv.txt")
			if _, err := f.app.settings.Update(map[string]any{"claudeBinaryPath": writeArgvRecordingClaude(t, record), "threadToolsEnabled": posts}); err != nil {
				t.Fatalf("settings: %v", err)
			}
			started := claudeStarted(f.app, target.ID, record)(t)
			if !strings.Contains(started.block, "## How you work") {
				t.Fatalf("the session carries no home block: %q", started.block)
			}
			if got := strings.Contains(started.block, agenthome.PostsInstructions); got != posts {
				t.Fatalf("the block carries the posts bullet = %v, want %v:\n%s", got, posts, started.block)
			}
			if strings.Contains(started.block, "thread_attention") {
				t.Fatalf("the block names the retired flag tool:\n%s", started.block)
			}
		})
	}
}

// unattendedSentence is in the last sentence of a posts session's
// Scheduling paragraph: "Loop and watch turns run unattended.", or "Loop
// turns run unattended." with assistants off.
const unattendedSentence = "turns run unattended"

// Claude reads the thread tools' guide from the MCP handshake: a posts
// registration's initialize answer tells it that loop and watch turns run
// unattended, and an ordinary registration's does not.
func TestOnlyAPostsRegistrationsHandshakeSaysLoopTurnsRunUnattended(t *testing.T) {
	t.Parallel()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	instructions := func(posts bool) string {
		thread, token := remoteMCPThread(t, app, string(provider.Claude))
		servers, err := app.threadMCPServer().RegisterThread(thread.ID, token, threadMCPAccess{ThreadID: thread.ID, SessionToken: token, Posts: posts})
		if err != nil {
			t.Fatal(err)
		}
		endpoint := servers[threadMCPName].(map[string]any)["url"].(string)
		status, reply := remoteMCPRequest(t, endpoint, "initialize", map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "claude-code", "version": "test"},
		})
		var result struct {
			Instructions string `json:"instructions"`
		}
		if status != http.StatusOK || json.Unmarshal(reply["result"], &result) != nil || !strings.Contains(result.Instructions, "Scheduling.") {
			t.Fatalf("initialize: %d %s", status, reply)
		}
		return result.Instructions
	}
	if got := instructions(true); !strings.Contains(got, unattendedSentence) {
		t.Fatalf("a posts registration's handshake does not say its loop turns run unattended:\n%s", got)
	}
	if got := instructions(false); strings.Contains(got, unattendedSentence) {
		t.Fatalf("an ordinary registration's handshake says its loop turns run unattended:\n%s", got)
	}
}

// Codex hides a server's instructions, so the app composes the thread
// tools' guide into the session's developer instructions: an assistant's
// posts session reads that its loop and watch turns run unattended, and an
// ordinary session does not.
func TestOnlyAPostsSessionsComposedGuideSaysLoopTurnsRunUnattended(t *testing.T) {
	t.Parallel()
	for _, posts := range []bool{true, false} {
		t.Run(map[bool]string{true: "posts session", false: "ordinary session"}[posts], func(t *testing.T) {
			t.Parallel()
			app, _ := setupE2EApp(t)
			t.Cleanup(func() { _ = app.threadMCPServer().Close(); _ = app.workflowMCPServer().Close() })
			thread, err := createTestThread(t, app, string(provider.Codex), t.TempDir(), "gpt-5.4", "chat")
			if err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(t.TempDir(), "record.txt")
			if _, err := app.settings.Update(map[string]any{"codexBinaryPath": writeRecordingCodex(t, record)}); err != nil {
				t.Fatal(err)
			}
			codexWritesTheWorkspace(t, app, thread)
			if posts {
				testAssistant(t, app, thread.ID)
			}
			started := codexStarted(app, thread.ID, record)(t)
			if !strings.Contains(started.block, "Scheduling.") {
				t.Fatalf("the developer instructions carry no thread tools guide:\n%s", started.block)
			}
			if got := strings.Contains(started.block, unattendedSentence); got != posts {
				t.Fatalf("the guide says loop turns run unattended = %v, want %v:\n%s", got, posts, started.block)
			}
		})
	}
}
