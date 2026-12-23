package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// An assistant's current thread alone decides that its session is a posts
// session: the thread tools' switches change neither that nor the session's
// instructions, and it never turns the tools on. Any other thread, a past
// thread of the assistant's included, is ordinary, and no row of its turn is
// marked.
func TestEveryCurrentAssistantsSessionIsAPostsSession(t *testing.T) {
	t.Parallel()
	switchOff := func(t *testing.T, a *App, _ store.Thread) {
		if _, err := a.settings.Update(map[string]any{"threadToolsEnabled": false}); err != nil {
			t.Fatalf("switch thread tools off: %v", err)
		}
	}
	cases := []struct {
		name      string
		assistant bool
		setup     func(*testing.T, *App, store.Thread)
		want      bool
		toolsOff  bool
	}{
		{name: "an assistant", assistant: true, want: true},
		{name: "an ordinary thread"},
		{name: "thread tools switched off", assistant: true, setup: switchOff, want: true, toolsOff: true},
		{name: "thread tools off for the thread", assistant: true, setup: func(_ *testing.T, a *App, thread store.Thread) {
			a.threadMCPServer().SetThreadEnabled(thread.ID, false)
		}, want: true, toolsOff: true},
		{name: "a past thread", assistant: true, setup: func(t *testing.T, a *App, thread store.Thread) {
			next, err := createTestThread(t, a, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
			if err != nil {
				t.Fatal(err)
			}
			placeInAssistantHome(t, a, next.ID, thread.ID)
			if _, err := a.store.HandOffAssistant(thread.ID, next.ID, time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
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
			if tc.toolsOff && f.app.threadMCPServerOn(thread.ID, f.app.threadToolsSwitchOn()) {
				t.Fatal("the posts session turned the thread tools on")
			}
		})
	}
}

// An assistant's session is told how to post whether or not it has the
// thread tools, and no other session is.
func TestOnlyAnAssistantsSessionIsToldToPost(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ assistant, tools bool }{
		"an assistant":                      {assistant: true, tools: true},
		"an assistant without thread tools": {assistant: true},
		"an ordinary thread":                {tools: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			target := f.caller
			if tc.assistant {
				target, _ = f.assistantTarget(t, "Helper.")
			}
			record := filepath.Join(t.TempDir(), "argv.txt")
			if _, err := f.app.settings.Update(map[string]any{"claudeBinaryPath": writeArgvRecordingClaude(t, record), "threadToolsEnabled": tc.tools}); err != nil {
				t.Fatalf("settings: %v", err)
			}
			started := claudeStarted(f.app, target.ID, record)(t)
			if got := strings.Count(started.block, agenthome.BaseInstructions); got != map[bool]int{true: 1}[tc.assistant] {
				t.Fatalf("the prompt carries the assistant instructions %d times:\n%s", got, started.block)
			}
			if got := strings.Contains(started.block, "<ao:post>"); got != tc.assistant {
				t.Fatalf("the prompt names the post tag = %v, want %v:\n%s", got, tc.assistant, started.block)
			}
		})
	}
}
