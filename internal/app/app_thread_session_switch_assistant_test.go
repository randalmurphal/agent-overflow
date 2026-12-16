package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/agenthome"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"

	"github.com/google/uuid"
)

// A standing agent's thread across a session switch: the next session's
// start delivers the agent's block, its instructions and its memory on the
// next provider, the thread stays a posts session whose new session's
// post is taken, and a request still queued for the thread is answered
// from the new session.

// The next session's start reads the agent's block and memory from the
// thread as it is now (app_session.go: readStandingAgentSession and
// readSessionMemory at every start), so each provider a switch moves the
// thread to starts with the agent's block and the hook that delivers its
// instructions and memory.
func TestASwitchedAgentsNextSessionStartsWithItsHome(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	attachFileAccountStoresForTest(t, app)
	t.Cleanup(func() { _ = app.threadMCPServer().Close(); _ = app.workflowMCPServer().Close() })
	thread, err := createTestThread(t, app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatal(err)
	}
	argv, codexLog := filepath.Join(t.TempDir(), "argv.txt"), filepath.Join(t.TempDir(), "codex.log")
	agy, agyState := writeFakeAgyMemoryBinary(t)
	if _, err := app.settings.Update(map[string]any{
		"agentGuideEnabled": false, "claudeBinaryPath": writeArgvRecordingClaude(t, argv),
		"codexBinaryPath": writeRecordingCodex(t, codexLog), "agyBinaryPath": agy,
	}); err != nil {
		t.Fatal(err)
	}
	codexWritesTheWorkspace(t, app, thread)
	row := testAssistant(t, app, thread.ID)
	writeHomeFile(t, row.Home, agenthome.InstructionsFile, homeContentsRole+"\nGrants: none.\n")
	writeHomeFile(t, row.Home, "memory/a.md", homeFact("Deploys go through CI."))
	want := homeContentsWant(thread.Title, row, true)
	instructions := "### Your standing instructions (" + filepath.Join(row.Home, "instructions.md") + ")\n" + homeContentsRole + "\nGrants: none."
	checkStart := func(name string, started startedSession) {
		t.Helper()
		if !strings.HasPrefix(started.block, want) {
			t.Fatalf("%s: the session's block:\n%s\nwant it to open with:\n%s", name, started.block, want)
		}
		delivered := runMemoryHook(t, started.hooks)
		if got := memoryBlock(t, delivered, "### Your standing instructions"); got != instructions {
			t.Fatalf("%s: instructions block:\n%s\nwant:\n%s", name, got, instructions)
		}
		if got := memoryBlock(t, delivered, "### Your memory"); !strings.Contains(got, "- Deploys go through CI. (a.md)") {
			t.Fatalf("%s: memory block:\n%s", name, got)
		}
	}
	// A turn the session ran, so it can be closed.
	ran := func(turn int) {
		t.Helper()
		if _, err := app.store.UpsertItem(store.Item{ID: uuid.NewString(), ThreadID: thread.ID, TurnIndex: turn, Kind: "user_text",
			Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	switchTo := func(providerName, model string) {
		t.Helper()
		if _, err := app.startNextThreadSession(t.Context(), thread.ID, nextThreadSession{Provider: providerName, Model: model}); err != nil {
			t.Fatalf("switch to %s: %v", providerName, err)
		}
	}

	checkStart("claude", claudeStarted(app, thread.ID, argv)(t))
	ran(0)
	switchTo(string(provider.Codex), "gpt-5.4")
	checkStart("codex", codexStarted(app, thread.ID, codexLog)(t))
	switchTo(string(provider.Claude), "claude-sonnet-4-6")
	checkStart("claude again", claudeStarted(app, thread.ID, argv)(t))
	live, err := app.store.LiveSession(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	ran(live.FirstTurn())
	switchTo(string(provider.Agy), "gemini-3.1-pro-high")
	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "on agy", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	var opened fakeAgyOpen
	var call fakeAgyCall
	waitfor.Until(t, "agy to open a session and run the hooks", func() bool {
		opens := readFakeAgyLines[fakeAgyOpen](t, agyState, "opens.jsonl")
		calls := readFakeAgyLines[fakeAgyCall](t, agyState, "calls.jsonl")
		if len(opens) == 0 || len(calls) == 0 {
			return false
		}
		opened, call = opens[len(opens)-1], calls[len(calls)-1]
		return true
	})
	if opened.Method != "session/new" || !strings.HasPrefix(opened.Append, want) {
		t.Fatalf("agy opened %s with:\n%s\nwant a new session opening with:\n%s", opened.Method, opened.Append, want)
	}
	if !strings.Contains(strings.Join(call.Messages, "\n"), instructions) {
		t.Fatalf("agy's hooks delivered %q; want the instructions", call.Messages)
	}
}

// postCall is a thread_post output call the main agent opens and the turn
// holds until gate exists, as a mock Claude turn's lines.
func postCall(gate string) []string {
	return []string{
		`{"type":"assistant","message":{"id":"msg-post","role":"assistant","content":[{"type":"tool_use","id":"toolu_main","name":"mcp__ao-thread-tools__thread_post","input":{"text":"shipped"}}]}}`,
		testutil.MockWaitForFile(gate),
		mockClaudeResultLine,
	}
}

// awaitOutputCall waits until the turn's thread_post call is stored.
func (f *switchFixture) awaitOutputCall(t *testing.T) {
	t.Helper()
	waitfor.Until(t, "the thread_post call to open", func() bool {
		items, err := f.app.store.ListItems(f.caller.ID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Kind == "tool_call" && strings.Contains(item.Meta, "thread_post") {
				return true
			}
		}
		return false
	})
}

// A standing agent's thread is a posts session again after a switch: the
// next session's start admits it (app_session.go, AdmitPostsSession), and
// a post from that session is taken. The closed session's posts state went
// with its process (triage EndSession drops processBound), so a call that
// names the closed session is refused.
func TestASwitchedAgentsNextSessionPosts(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	testAssistant(t, f.app, f.caller.ID)
	f.send(t, "first")
	closed, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok {
		t.Fatal("no session before the switch")
	}
	gate := filepath.Join(t.TempDir(), "release")
	f.claudeTurns(t, postCall(gate))
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "post it", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	f.awaitOutputCall(t)
	live, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok || live.Token == closed.Token {
		t.Fatal("the next session is not live")
	}
	meta, err := json.Marshal(claudeCallMeta("toolu_main"))
	if err != nil {
		t.Fatal(err)
	}
	post := func(session string) error {
		return f.adapter().Post(t.Context(), threadtools.Caller{ThreadID: f.caller.ID, Session: session, Posts: true, Meta: meta}, threadtools.PostCall{Text: "shipped"})
	}
	if err := post(closed.Token); err == nil || !strings.Contains(err.Error(), "No open turn") {
		t.Fatalf("a post naming the closed session = %v; want it refused", err)
	}
	if err := post(live.Token); err != nil {
		t.Fatalf("the next session's post: %v", err)
	}
	if posts := postsOf(t, f.app, f.caller.ID); len(posts) != 1 || posts[0].TurnIndex != next {
		t.Fatalf("posts %+v; want the one post in turn %d", posts, next)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.awaitTurnEnd(t, next)
}

// A request to the thread still waiting in its queue at the switch goes to
// the next session, and that session's thread_reply answers it.
func TestTheNextSessionAnswersARequestQueuedAcrossTheSwitch(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	testAssistant(t, f.app, f.caller.ID)
	// The request comes while a turn runs, so it queues; the queue is held
	// when the turn ends, so it is still queued at the switch.
	first := filepath.Join(t.TempDir(), "first")
	f.claudeTurns(t, []string{testutil.MockWaitForFile(first), mockClaudeResultLine})
	if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "first", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the first turn to run", func() bool {
		_, active, err := f.app.store.GetActiveTurn(f.caller.ID)
		return err == nil && active
	})
	sender, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatal(err)
	}
	holdFlushQueue(f.app)
	ack, err := f.adapter().Send(t.Context(), threadtools.Caller{ThreadID: sender.ID, Title: sender.Title, ComputerID: "local-computer"},
		threadtools.SendCall{ThreadID: f.caller.ID, Message: "review this"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := os.WriteFile(first, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the first turn to end", func() bool {
		turn, ok, err := f.app.store.GetTurnByThreadIndex(f.caller.ID, 0)
		return err == nil && ok && turn.CompletedAt != nil
	})
	if !f.app.triageRouter().HasQueuedFlushItems(f.caller.ID) {
		t.Fatal("the request's message is not queued")
	}
	gate := filepath.Join(t.TempDir(), "release")
	f.claudeTurns(t, []string{testutil.MockWaitForFile(gate), mockClaudeResultLine})
	// The dispatcher comes back once the closed session is retired, so
	// that session's own turn-end flush, early or late, sends nothing: the
	// switch sends the queue to the next session itself.
	resume := func() { resumeFlushDispatch(f.app) }
	f.atReset.Store(&resume)
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	waitfor.Until(t, "the request's turn to read it", func() bool {
		receipt, found, err := f.app.store.GetThreadRequestReceipt(ack.Token)
		return err == nil && found && receipt.State == store.ThreadReceiptRunning && receipt.TurnID != ""
	})
	live, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok {
		t.Fatal("the next session is not live")
	}
	if _, err := f.adapter().Reply(t.Context(), threadtools.Caller{ThreadID: f.caller.ID, Title: f.caller.Title, ComputerID: "local-computer", Session: live.Token},
		threadtools.ReplyCall{Token: ack.Token, Text: "looks good"}); err != nil {
		t.Fatalf("Reply from the next session: %v", err)
	}
	if row := f.request(t, ack.Token); string(row.Answer) != "looks good" {
		t.Fatalf("request after the reply %+v; want the next session's answer", row)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.awaitTurnEnd(t, 2)
	// The sender's Claude, which the reply reaches, writes to the same log
	// after these two.
	sent := f.claudeSent(t)
	if len(sent) < 2 || !strings.HasPrefix(sent[1], appMessageOpening+switchBlockOpening) || !strings.Contains(sent[1], "\n- Requests to you still open: token "+ack.Token) ||
		!strings.Contains(sent[1], "review this") {
		t.Fatalf("claude was written %q; want the request after the block that lists it", sent)
	}
}
