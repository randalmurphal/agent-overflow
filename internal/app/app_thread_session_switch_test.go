package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/sessionswitch"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"

	"github.com/google/uuid"
)

// Sessions in sequence (docs/specs/thread-sessions.md): a switch ends the
// thread's live session, commits the boundary, keeps what the thread owns
// and opens the next session's first message with the block. Every test
// runs the real send, queue, teardown and store paths on mock providers.

// switchFixture is a chat thread in a git workspace on a mock Claude that
// records what it is written and ends each turn, with a mock Codex
// app-server and the fake agy installed beside it, each recording what it
// is sent.
type switchFixture struct {
	*requestFixture
	claudeLog string
	codexLog  string
	agyState  string
	// resets counts the context meter resets the app emitted for the
	// thread.
	resets atomic.Int32
	// atReset, when set, runs on the switch's own goroutine as it emits
	// the meter reset: after the closed session is retired, before the
	// switch sends the queue on.
	atReset atomic.Pointer[func()]
}

func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	f := newRequestFixtureIn(t, initGitRepo(t))
	attachFileAccountStoresForTest(t, f.app)
	resumeFlushDispatch(f.app)
	claudeLog := f.mockClaudeRecordingEchoes(t, "done")
	codexLog := filepath.Join(t.TempDir(), "codex.log")
	codex := writeSwitchCodex(t, codexLog)
	agy, agyState := writeFakeAgyMemoryBinary(t)
	if _, err := f.app.settings.Update(map[string]any{"codexBinaryPath": codex, "agyBinaryPath": agy}); err != nil {
		t.Fatalf("set the binaries: %v", err)
	}
	t.Cleanup(func() {
		f.app.codexThreadService().Close()
		stopSessionChecked(t, f.app, f.caller.ID)
	})
	sf := &switchFixture{requestFixture: f, claudeLog: claudeLog, codexLog: codexLog, agyState: agyState}
	f.app.setTestEmitHook(func(name string, data any) {
		if usage, ok := data.(provider.UsageEvent); ok && usage.Action == "reset" && usage.ThreadID == f.caller.ID {
			sf.resets.Add(1)
			if fn := sf.atReset.Load(); fn != nil {
				(*fn)()
			}
		}
	})
	return sf
}

// writeSwitchCodex is a mock Codex app-server that appends every request
// line to logPath and runs each turn/start to its end: the turn starts,
// the message's echo names its client id, one agent message, completed.
// Each thread/start gets a new provider thread id.
func writeSwitchCodex(t *testing.T, logPath string) string {
	t.Helper()
	return writeSwitchCodexAnswering(t, logPath, "")
}

// writeSwitchCodexAnswering is writeSwitchCodex with answers, ahead of its
// own, to the requests extra handles: shell lines that print the answer
// for "$line" with "$id" and continue.
func writeSwitchCodexAnswering(t *testing.T, logPath, extra string) string {
	t.Helper()
	script := `#!/bin/bash
n=0
thread=''
turn=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> ` + stringsx.ShellQuote(logPath) + `
  id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
  if [ -z "$id" ]; then continue; fi
` + extra + `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/start"'; then
    n=$((n+1)); thread="codex-switch-$n"
    printf '{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"%s"}}}\n' "$id" "$thread"
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/start"'; then
    turn=$((turn+1))
    client=$(printf '%s' "$line" | sed -n 's/.*"clientUserMessageId":"\([^"]*\)".*/\1/p')
    printf '{"jsonrpc":"2.0","id":%s,"result":{"turn":{"id":"turn-%s"}}}\n' "$id" "$turn"
    printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"%s","turn":{"id":"turn-%s"}}}\n' "$thread" "$turn"
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-%s","item":{"id":"user-%s","type":"userMessage","clientId":"%s","content":[{"type":"text","text":"echo"}]}}}\n' "$thread" "$turn" "$turn" "$client"
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-%s","item":{"id":"msg-%s","type":"agentMessage","text":"done"}}}\n' "$thread" "$turn" "$turn"
    printf '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"%s","turn":{"id":"turn-%s","status":"completed"}}}\n' "$thread" "$turn"
    continue
  fi
` + testutil.MockCodexUnsubscribeShell + `  printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
done
`
	return mockexec.Write(t, filepath.Join(t.TempDir(), "codex-switch.sh"), script)
}

// send sends text to the thread and waits for the turn it opens to end
// with nothing left pending.
func (f *switchFixture) send(t *testing.T, text string) {
	t.Helper()
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, text, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
	f.awaitTurnEnd(t, next)
}

// awaitTurnEnd waits until turn index has ended and the thread has nothing
// running or pending.
func (f *switchFixture) awaitTurnEnd(t *testing.T, index int) {
	t.Helper()
	awaitThreadTurnEnd(t, f.app, f.caller.ID, index)
}

// awaitThreadTurnEnd waits until threadID's turn index has ended and the
// thread has nothing running or pending.
func awaitThreadTurnEnd(t *testing.T, a *App, threadID string, index int) {
	t.Helper()
	awaitRoundEnd(t, a, threadID, index)
	waitfor.Until(t, "the thread to have nothing running or pending", func() bool {
		return threadToolsLiveState(a.triageRouter().LiveStateSnapshotForThread(threadID)) == threadtools.LiveState{}
	})
}

// awaitRoundEnd waits until threadID's turn index has ended as the switch
// reads it: its row's end is written and the router no longer reports its
// round, which it clears only after the settle writes, right before it
// announces the end (triage.Router.endRound). A queued or unconfirmed
// message may still be pending.
func awaitRoundEnd(t *testing.T, a *App, threadID string, index int) {
	t.Helper()
	waitfor.Until(t, "a turn to end", func() bool {
		turn, ok, err := a.store.GetTurnByThreadIndex(threadID, index)
		return err == nil && ok && turn.CompletedAt != nil &&
			a.triageRouter().LiveStateSnapshotForThread(threadID).ActiveTurn == nil
	})
}

// switchTo switches the thread's session and fails the test on an error.
func (f *switchFixture) switchTo(t *testing.T, providerName, model string) store.Thread {
	t.Helper()
	thread, err := f.app.startNextThreadSession(context.Background(), f.caller.ID, nextThreadSession{Provider: providerName, Model: model})
	if err != nil {
		t.Fatalf("switch to %s %s: %v", providerName, model, err)
	}
	return thread
}

// codexTurnInputs is the text of each turn/start the mock Codex was sent,
// in order.
func codexTurnInputs(t *testing.T, logPath string) []string {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		var request struct {
			Method string `json:"method"`
			Params struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &request) != nil || request.Method != "turn/start" {
			continue
		}
		var text []string
		for _, input := range request.Params.Input {
			text = append(text, input.Text)
		}
		out = append(out, strings.Join(text, "\n"))
	}
	return out
}

// codexMethods counts the requests of each method the mock Codex was sent.
func codexMethods(t *testing.T, logPath string) map[string]int {
	t.Helper()
	raw, _ := os.ReadFile(logPath)
	out := map[string]int{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		var request struct {
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &request) == nil && request.Method != "" {
			out[request.Method]++
		}
	}
	return out
}

// agyPrompts is the text of each prompt the fake agy was sent, in order.
func (f *switchFixture) agyPrompts(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, call := range readFakeAgyLines[fakeAgyCall](t, f.agyState, "calls.jsonl") {
		out = append(out, call.Prompt)
	}
	return out
}

// claudeSent is the text of each user message the mock Claude was written.
func (f *switchFixture) claudeSent(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, envelope := range recordedUserEnvelopes(t, f.claudeLog) {
		text, _ := envelopeText(t, envelope)
		out = append(out, text)
	}
	return out
}

// closedSession is the closed session that holds turn.
func (f *switchFixture) closedSession(t *testing.T, turn int) store.ClosedSession {
	t.Helper()
	return closedSessionOf(t, f.app, f.caller.ID, turn)
}

// closedSessionOf is the closed session of threadID that holds turn.
func closedSessionOf(t *testing.T, a *App, threadID string, turn int) store.ClosedSession {
	t.Helper()
	owner, err := a.store.SessionForTurn(threadID, turn)
	if err != nil {
		t.Fatal(err)
	}
	closed, ok := owner.Closed()
	if !ok {
		t.Fatalf("turn %d is in no closed session", turn)
	}
	return closed
}

// longTask is a task longer than a fact's bound.
var longTask = strings.Repeat("t", 2*sessionswitch.MaxTextBytes)

// The opening line of the block, which names both sides of a switch.
const switchBlockOpening = "This thread started a new session: "

// A switch from Claude to Codex ends the Claude process, writes the closed
// session and its boundary row in one commit, resets the context meter,
// and keeps the thread's queued message, loop, reminder and task list. The
// queued message goes to a fresh Codex session with the block ahead of it;
// the block lists the thread's facts at the switch. The next message, after
// the opening turn ended, carries no block.
func TestASessionSwitchFromClaudeToCodexKeepsWhatTheThreadOwns(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	caller := f.callerIdentity()
	loop, err := f.adapter().Loop(t.Context(), caller, threadtools.LoopCall{Label: "board", Note: "check the board", EverySeconds: 3600})
	if err != nil {
		t.Fatalf("Loop: %v", err)
	}
	reminder, err := f.adapter().Remind(t.Context(), caller, threadtools.RemindCall{DueAtUnixMs: time.Now().Add(time.Hour).UnixMilli(), Note: "check the deploy"})
	if err != nil {
		t.Fatalf("Remind: %v", err)
	}
	if err := f.app.store.SetThreadLiveTodo(f.caller.ID, store.ThreadLiveTodo{Steps: []store.ThreadLiveTodoStep{
		{Step: "write the parser", Status: "completed"}, {Step: "wire the parser", Status: "in_progress"},
		{Step: longTask, Status: "pending"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.store.UpdateLastTokenUsage(f.caller.ID, `{"inputTokens":10}`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.caller.WorkspacePath, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	holdFlushQueue(f.app)
	if _, err := f.app.RegisterQueueItem(t.Context(), f.caller.ID, "queued across the switch", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("queue: %v", err)
	}
	claudeSession, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok || claudeSession.Codex != nil {
		t.Fatal("the thread has no live Claude session before the switch")
	}

	thread := f.switchTo(t, string(provider.Codex), "gpt-5.4")

	if thread.Provider != string(provider.Codex) || thread.Model != "gpt-5.4" || thread.SessionRef != "" {
		t.Fatalf("thread after the switch %+v; want codex gpt-5.4 with no session ref", thread)
	}
	if _, ok := f.app.sessionManager().get(f.caller.ID); ok {
		t.Fatal("a session is live right after the switch; the next one starts with the next message")
	}
	closed := f.closedSession(t, 0)
	if closed.Provider != string(provider.Claude) || closed.Model != "claude-opus-4-7" || closed.FirstTurn != 0 || closed.EndTurn != 2 {
		t.Fatalf("closed session %+v; want claude turns 0-0 and the boundary turn 1", closed)
	}
	boundary, found, err := f.app.store.GetThreadItem(f.caller.ID, closed.BoundaryItemID)
	if err != nil || !found || boundary.Kind != store.ItemKindSession || boundary.TurnIndex != 1 || boundary.Role != "system" {
		t.Fatalf("boundary row %+v found=%v err=%v", boundary, found, err)
	}
	if want := "New session: claude claude-opus-4-7 -> codex gpt-5.4"; boundary.Summary != want {
		t.Fatalf("boundary summary %q, want %q", boundary.Summary, want)
	}
	// The facts are in the row's payload, read on demand; the row every
	// window and item event carries names only both sides.
	if boundary.PayloadID != boundary.ID || strings.Contains(boundary.Meta, "notes.txt") || len(boundary.Meta) > 200 {
		t.Fatalf("boundary row carries %q with payload %q; want both sides only, the facts in its payload", boundary.Meta, boundary.PayloadID)
	}
	if live, err := f.app.store.LiveSession(f.caller.ID); err != nil || live.FirstTurn() != 2 || live.Seq() != 1 {
		t.Fatalf("live session %+v, %v; want seq 1 from turn 2", live, err)
	}
	if f.resets.Load() != 1 {
		t.Fatal("the switch emitted no context meter reset")
	}
	if thread.LastTokenUsage != "" {
		t.Fatalf("last token usage after the switch %q; want none", thread.LastTokenUsage)
	}
	if wakes, err := f.app.store.ListAgentWakes(f.caller.ID); err != nil || len(wakes) != 1 || wakes[0].Label != loop.Label {
		t.Fatalf("wakes after the switch %+v, %v; want the loop", wakes, err)
	}
	if row := f.request(t, reminder.Token); row.State != "accepted" && row.State != "running" {
		t.Fatalf("reminder after the switch %+v; want it still open", row)
	}
	if _, found, err := f.app.store.ThreadLiveTodo(f.caller.ID); err != nil || found {
		t.Fatalf("task list after the switch found=%v err=%v; want it cleared", found, err)
	}
	if !f.app.triageRouter().HasQueuedFlushItems(f.caller.ID) {
		t.Fatal("the queued message did not survive the switch")
	}

	resumeFlushDispatch(f.app)
	f.app.triageRouter().FlushQueuedItems(f.caller.ID)
	var opening string
	waitfor.Until(t, "the queued message to reach Codex", func() bool {
		inputs := codexTurnInputs(t, f.codexLog)
		if len(inputs) == 0 {
			return false
		}
		opening = inputs[0]
		return true
	})
	for _, want := range []string{
		appMessageOpening + switchBlockOpening + "claude claude-opus-4-7 -> codex gpt-5.4.",
		"Loops and watches: ", "board",
		"Reminders: ", reminder.Token,
		"Open tasks of the previous session: ", "wire the parser",
		"Changed files in the workspace:\n  \"?? notes.txt\"",
		"(id " + f.caller.ID + ", turns 0-0)",
		appMessageClosing + "\n\n---\n\nqueued across the switch",
	} {
		if !strings.Contains(opening, want) {
			t.Fatalf("the opening message lacks %q:\n%s", want, opening)
		}
	}
	if strings.Contains(opening, "write the parser") {
		t.Fatalf("the block lists a completed task:\n%s", opening)
	}
	// Each fact is bound (sessionswitch.Facts.Bound).
	if !strings.Contains(opening, `"`+longTask[:sessionswitch.MaxTextBytes]+`"`) {
		t.Fatalf("the block lacks the long task clipped to %d bytes:\n%s", sessionswitch.MaxTextBytes, opening)
	}
	if methods := codexMethods(t, f.codexLog); methods["thread/start"] != 1 || methods["thread/resume"] != 0 {
		t.Fatalf("codex requests %v; want one fresh thread/start", methods)
	}
	f.awaitTurnEnd(t, 2)
	if owner, err := f.app.store.SessionForTurn(f.caller.ID, 2); err != nil {
		t.Fatal(err)
	} else if live, ok := owner.Live(); !ok || live.Provider() != string(provider.Codex) {
		t.Fatalf("turn 2 belongs to %+v; want the live Codex session", owner)
	}

	f.send(t, "second on codex")
	inputs := codexTurnInputs(t, f.codexLog)
	if len(inputs) != 2 || inputs[1] != "second on codex" {
		t.Fatalf("codex turn inputs %q; want the second message alone", inputs)
	}
	// A thread that never switched sends the person's text as it was
	// typed; the only Claude message is the one before the switch.
	if sent := f.claudeSent(t); len(sent) != 1 || sent[0] != "first on claude" {
		t.Fatalf("claude was written %q; want the first message alone, as typed", sent)
	}
}

// Each switch from and to Claude, Codex and agy starts the next provider
// fresh, and its first message carries the block naming both sides and the
// turns before it; the message after it carries none.
func TestASessionSwitchRunsBetweenEveryProvider(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "on claude")
	type leg struct {
		provider, model, from string
		sent                  func() []string
	}
	legs := []leg{
		{provider: string(provider.Agy), model: "gemini-3.1-pro-high", from: "claude claude-opus-4-7", sent: func() []string { return f.agyPrompts(t) }},
		{provider: string(provider.Codex), model: "gpt-5.4", from: "agy gemini-3.1-pro-high", sent: func() []string { return codexTurnInputs(t, f.codexLog) }},
		{provider: string(provider.Claude), model: "claude-sonnet-4-6", from: "codex gpt-5.4", sent: func() []string { return f.claudeSent(t)[1:] }},
	}
	for i, l := range legs {
		f.switchTo(t, l.provider, l.model)
		live, err := f.app.store.LiveSession(f.caller.ID)
		if err != nil || live.Seq() != i+1 || live.Provider() != l.provider {
			t.Fatalf("leg %d: live session %+v, %v", i, live, err)
		}
		opening, after := "opening on "+l.provider, "after on "+l.provider
		f.send(t, opening)
		f.send(t, after)
		sent := l.sent()
		if len(sent) != 2 {
			t.Fatalf("leg %d: %s was sent %q; want two messages", i, l.provider, sent)
		}
		wantHead := appMessageOpening + switchBlockOpening + l.from + " -> " + l.provider + " " + l.model + "."
		lastTurn := live.FirstTurn() - 2
		if !strings.HasPrefix(sent[0], wantHead) || !strings.HasSuffix(sent[0], "\n\n---\n\n"+opening) ||
			!strings.Contains(sent[0], fmt.Sprintf("turns 0-%d)", lastTurn)) {
			t.Fatalf("leg %d: the opening message %q; want the block from %q through turn %d, then the text", i, sent[0], l.from, lastTurn)
		}
		if sent[1] != after {
			t.Fatalf("leg %d: the second message %q; want it as typed", i, sent[1])
		}
	}
}

// claudeTurns gives the fixture's thread a Claude whose n-th user message
// produces the n-th batch, each opened by the echo of the message, as the
// CLI replays it. It records what it is written in the fixture's log.
func (f *switchFixture) claudeTurns(t *testing.T, turns ...[]string) {
	t.Helper()
	for i := range turns {
		turns[i] = append([]string{mockClaudeInitLine, testutil.MockReplayUserMessage()}, turns[i]...)
	}
	inner := testutil.WriteMockClaudeScript(t, t.TempDir(), turns)
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "claude-turns.sh"),
		"#!/bin/bash\nprintf '%s\\n' \"${CLAUDE_CODE_TASK_LIST_ID-}\" >> "+stringsx.ShellQuote(f.claudeLog+".tasks")+
			"\ntee -a "+stringsx.ShellQuote(f.claudeLog)+" | "+stringsx.ShellQuote(inner)+"\n")
	if _, err := f.app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set claude binary: %v", err)
	}
}

// refused switches the thread and requires a refusal naming reason that
// changed nothing: no closed session, and the Claude session still live.
func (f *switchFixture) refused(t *testing.T, next nextThreadSession, reason string) {
	t.Helper()
	before, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok {
		t.Fatal("the thread has no live session to keep")
	}
	threadBefore, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	itemsBefore, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	resetsBefore := f.resets.Load()
	_, err = f.app.startNextThreadSession(context.Background(), f.caller.ID, next)
	if !errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("switch to %+v = %v; want it refused: %s", next, err, reason)
	}
	threadAfter, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if threadAfter.Provider != threadBefore.Provider || threadAfter.Model != threadBefore.Model || threadAfter.SessionRef != threadBefore.SessionRef {
		t.Fatalf("a refused switch changed the thread from %+v to %+v", threadBefore, threadAfter)
	}
	if itemsAfter, err := f.app.store.ListItems(f.caller.ID); err != nil || len(itemsAfter) != len(itemsBefore) {
		t.Fatalf("a refused switch wrote rows: %d before, %d after, %v", len(itemsBefore), len(itemsAfter), err)
	}
	if f.resets.Load() != resetsBefore {
		t.Fatal("a refused switch reset the context meter")
	}
	last, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if owner, err := f.app.store.SessionForTurn(f.caller.ID, last); err != nil {
		t.Fatal(err)
	} else if _, live := owner.Live(); !live {
		t.Fatalf("a refused switch closed the session: %+v", owner)
	}
	if after, ok := f.app.sessionManager().get(f.caller.ID); !ok || after.Token != before.Token {
		t.Fatal("a refused switch ended the session")
	}
}

// A switch refuses, before it stops anything, Claude terminal mode as the
// next session and a turn still running.
func TestASessionSwitchRefusesBeforeItStopsAnything(t *testing.T) {
	t.Parallel()
	t.Run("to claude terminal mode", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		f.send(t, "first")
		f.refused(t, nextThreadSession{Provider: string(provider.ClaudeTUI), Model: "claude-opus-4-7"}, "Claude terminal mode cannot switch sessions")
	})
	t.Run("message on its way", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		// A Claude that never replays the message leaves its send
		// unconfirmed after the turn.
		f.mockClaudeRecording(t, "done")
		next, err := f.app.store.NextTurnIndex(f.caller.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "unconfirmed", pageSendOptions(uuid.NewString())); err != nil {
			t.Fatal(err)
		}
		awaitRoundEnd(t, f.app, f.caller.ID, next)
		f.refused(t, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}, "a message is on its way to the provider")
	})
	t.Run("turn running", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		gate := filepath.Join(t.TempDir(), "release")
		f.claudeTurns(t, []string{testutil.MockWaitForFile(gate), mockClaudeResultLine})
		next, err := f.app.store.NextTurnIndex(f.caller.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "hold", pageSendOptions(uuid.NewString())); err != nil {
			t.Fatal(err)
		}
		waitfor.Until(t, "the turn to run", func() bool {
			_, active, err := f.app.store.GetActiveTurn(f.caller.ID)
			return err == nil && active
		})
		f.refused(t, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}, "a turn is running")
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.awaitTurnEnd(t, next)
	})
}

// A check or read that fails refuses the switch with nothing changed: the
// facts that cannot be read, the store's own refusal, and a Codex
// session's final cost read.
func TestASwitchWhoseReadFailsChangesNothing(t *testing.T) {
	t.Parallel()
	t.Run("the facts", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		f.send(t, "first")
		if err := os.WriteFile(filepath.Join(f.caller.WorkspacePath, ".git", "index"), []byte("not an index"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.refused(t, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}, "read the workspace's changes")
	})
	t.Run("the store", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		// A live session on a thread that ran no turn: the store refuses
		// to close it, since its boundary turn would follow nothing.
		if err := f.app.startSessionTakingLock(t.Context(), f.caller.ID); err != nil {
			t.Fatal(err)
		}
		f.refused(t, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}, "ran no turn")
	})
	t.Run("the final cost read", func(t *testing.T) {
		t.Parallel()
		f := newSwitchFixture(t)
		// A Codex that states a version whose usage read takes a thread,
		// and fails that read.
		codex := writeSwitchCodexAnswering(t, f.codexLog, `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"userAgent":"codex_cli_rs/0.149.0 (Ubuntu 24.04; x86_64) app_server"}}\n' "$id"
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"account/usage/read"'; then
    printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"internal error"}}\n' "$id"
    continue
  fi
`)
		if _, err := f.app.settings.Update(map[string]any{"codexBinaryPath": codex}); err != nil {
			t.Fatal(err)
		}
		f.send(t, "first")
		f.switchTo(t, string(provider.Codex), "gpt-5.4")
		f.send(t, "on codex")
		f.refused(t, nextThreadSession{Provider: string(provider.Claude), Model: "claude-opus-4-7"}, "the final cost read")
		if methods := codexMethods(t, f.codexLog); methods["account/usage/read"] == 0 {
			t.Fatalf("codex was sent %v; want the final usage read", methods)
		}
	})
}

// A switch that ends after its final cost read without committing leaves
// the session's cost poll running: here the Codex terminal clean fails,
// the session stays live, and the poll the read fenced reads again.
func TestASwitchThatDoesNotCommitLeavesTheCostPollRunning(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	codex := writeSwitchCodexAnswering(t, f.codexLog, `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"userAgent":"codex_cli_rs/0.149.0 (Ubuntu 24.04; x86_64) app_server"}}\n' "$id"
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"account/usage/read"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"threadUsage":{"threadId":"%s","estimatedUsageCreditsMicros":0,"estimatedUsageUsdMicros":1000,"groups":[]}}}\n' "$id" "$thread"
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/backgroundTerminals/clean"'; then
    printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"clean refused"}}\n' "$id"
    continue
  fi
`)
	if _, err := f.app.settings.Update(map[string]any{"codexBinaryPath": codex}); err != nil {
		t.Fatal(err)
	}
	f.send(t, "first")
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	f.send(t, "on codex")
	// The turn's poll stored a figure, so it waits for billing to settle.
	waitfor.Until(t, "the turn's cost read to store its figure", func() bool {
		_, found, err := f.app.store.GetProviderThreadCost(f.caller.ID)
		return err == nil && found
	})
	if reads := codexMethods(t, f.codexLog)["account/usage/read"]; reads != 1 {
		t.Fatalf("usage reads before the switch %d, want 1", reads)
	}
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.store.AppendItem(store.Item{
		ID: "codex-bg-1", ThreadID: f.caller.ID, TurnIndex: next - 1, Kind: "tool_call", Role: "assistant",
		Status: "running", IsBackground: true, Summary: "Bash: serve", ToolName: "Bash",
		CreatedAt: time.Now().UnixMilli(), UpdatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.startNextThreadSession(t.Context(), f.caller.ID, nextThreadSession{Provider: string(provider.Claude), Model: "claude-opus-4-7", KillRunningBackgroundTasks: true}); err == nil || !strings.Contains(err.Error(), "clean refused") {
		t.Fatalf("switch = %v; want the clean's failure", err)
	}
	waitfor.Until(t, "the poll to read again", func() bool { return codexMethods(t, f.codexLog)["account/usage/read"] >= 3 })
}

// A commit that fails leaves the thread on its old session: the provider
// and its session ref are kept, the queued message goes to the old
// provider, the request the session read stays open, and the killed
// background work stays ended. The next switch succeeds.
func TestASwitchWhoseCommitFailsKeepsTheOldSession(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	gate := filepath.Join(t.TempDir(), "turn")
	f.claudeTurns(t,
		append(restShellLaunch("bg-1", "task-1", "Watching.")[1:], testutil.MockWaitForFile(gate), mockClaudeResultLine),
		[]string{`{"type":"assistant","message":{"id":"msg-2","role":"assistant","content":[{"type":"text","text":"ok"}]}}`, mockClaudeResultLine},
	)
	ack, err := f.adapter().Spawn(t.Context(), f.callerIdentity(), threadtools.SpawnCall{Prompt: "watch the deploy"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	worker := ack.ThreadID
	f.awaitTurnRunning(t, ack.Token)
	f.armLoop(t, worker, "deploy")
	release(t, gate)
	awaitThreadTurnEnd(t, f.app, worker, 0)
	f.awaitRestHold(t, ack)
	before, err := f.app.store.GetThread(worker)
	if err != nil {
		t.Fatal(err)
	}
	holdFlushQueue(f.app)
	if _, err := f.app.RegisterQueueItem(t.Context(), worker, "queued before the failed switch", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("queue: %v", err)
	}
	resumeFlushDispatch(f.app)
	execOnStore(t, f.dbPath, `CREATE TRIGGER refuse_session_close BEFORE INSERT ON thread_sessions BEGIN SELECT RAISE(ABORT, 'injected close failure'); END`)

	_, err = f.app.startNextThreadSession(t.Context(), worker, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4", KillRunningBackgroundTasks: true})
	if err == nil || errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), "injected close failure") {
		t.Fatalf("switch = %v; want the commit's failure", err)
	}
	after, err := f.app.store.GetThread(worker)
	if err != nil {
		t.Fatal(err)
	}
	if after.Provider != string(provider.Claude) || after.Model != before.Model || after.SessionRef != before.SessionRef {
		t.Fatalf("thread after the failed commit %+v; want %s %s on ref %q", after, before.Provider, before.Model, before.SessionRef)
	}
	if live, err := f.app.store.LiveSession(worker); err != nil || live.Seq() != 0 {
		t.Fatalf("live session after the failed commit %+v, %v; want the first", live, err)
	}
	if running, err := f.app.countRunningBackgroundTasks(worker); err != nil || running != 0 {
		t.Fatalf("running background tasks after the failed commit %d, %v; want none", running, err)
	}
	if receipt := f.receipt(t, ack.Token); receipt.State != store.ThreadReceiptRunning {
		t.Fatalf("receipt after the failed commit %+v; want it still open", receipt)
	}
	awaitThreadTurnEnd(t, f.app, worker, 1)
	if sent := f.claudeSent(t); !slices.Contains(sent, "queued before the failed switch") {
		t.Fatalf("claude was written %q; want the queued message on the old provider", sent)
	}

	execOnStore(t, f.dbPath, `DROP TRIGGER refuse_session_close`)
	if _, err := f.app.startNextThreadSession(t.Context(), worker, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}); err != nil {
		t.Fatalf("the switch after the failed one: %v", err)
	}
	if live, err := f.app.store.LiveSession(worker); err != nil || live.Seq() != 1 || live.Provider() != string(provider.Codex) {
		t.Fatalf("live session after the second switch %+v, %v; want seq 1 on codex", live, err)
	}
}

// The requests the session read settle in the switch's commit: a settle
// that fails fails the commit, so no boundary row says a request settled
// that is still open.
func TestASwitchWhoseRequestSettleFailsDoesNotCommit(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	gate := filepath.Join(t.TempDir(), "turn")
	f.claudeTurns(t, gatedTurn(gate, "Looping on the deploy.")[1:])
	ack, err := f.adapter().Spawn(t.Context(), f.callerIdentity(), threadtools.SpawnCall{Prompt: "watch the deploy"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	worker := ack.ThreadID
	f.awaitTurnRunning(t, ack.Token)
	f.armLoop(t, worker, "deploy")
	release(t, gate)
	awaitThreadTurnEnd(t, f.app, worker, 0)
	f.awaitRestHold(t, ack)
	execOnStore(t, f.dbPath, `CREATE TRIGGER refuse_receipt_settle BEFORE UPDATE OF state ON thread_request_receipts WHEN NEW.state = 'interrupted' BEGIN SELECT RAISE(ABORT, 'injected settle failure'); END`)

	_, err = f.app.startNextThreadSession(t.Context(), worker, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
	if err == nil || !strings.Contains(err.Error(), "injected settle failure") {
		t.Fatalf("switch = %v; want the settle's failure", err)
	}
	if live, err := f.app.store.LiveSession(worker); err != nil || live.Seq() != 0 {
		t.Fatalf("live session %+v, %v; want the first, the commit failed", live, err)
	}
	if receipt := f.receipt(t, ack.Token); receipt.State != store.ThreadReceiptRunning {
		t.Fatalf("receipt %+v; want it open after the failed commit", receipt)
	}
	if facts, found := switchFacts(t, f.app, worker); found {
		t.Fatalf("the failed commit wrote a boundary row with %+v", facts)
	}
}

// A request the session read that is answered while the switch waits for
// the thread mutation lock is not settled again, and the boundary row's
// facts do not list it as settled unanswered: the facts are built from the
// receipts the commit changed.
func TestARequestAnsweredDuringASwitchIsNotListedSettled(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	gate := filepath.Join(t.TempDir(), "turn")
	f.claudeTurns(t, gatedTurn(gate, "Looping on the deploy.")[1:])
	ack, err := f.adapter().Spawn(t.Context(), f.callerIdentity(), threadtools.SpawnCall{Prompt: "watch the deploy"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	worker := ack.ThreadID
	f.awaitTurnRunning(t, ack.Token)
	f.armLoop(t, worker, "deploy")
	release(t, gate)
	awaitThreadTurnEnd(t, f.app, worker, 0)
	f.awaitRestHold(t, ack)

	unlockMutable, err := f.app.threadApplication().LockMutable(t.Context(), worker)
	if err != nil {
		t.Fatal(err)
	}
	switched := make(chan error, 1)
	go func() {
		_, err := f.app.startNextThreadSession(t.Context(), worker, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
		switched <- err
	}()
	waitfor.Until(t, "the switch to wait on the mutation lock", func() bool { return f.app.threadApplication().MutationRefs(worker) == 2 })
	if _, err := f.adapter().Reply(t.Context(), f.targetIdentity(t, worker), threadtools.ReplyCall{Token: ack.Token, Text: "deployed"}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	unlockMutable()
	if err := <-switched; err != nil {
		t.Fatalf("switch: %v", err)
	}
	if receipt := f.receipt(t, ack.Token); receipt.State == store.ThreadReceiptInterrupted || string(receipt.Answer) != "deployed" {
		t.Fatalf("receipt after the switch %+v; want the reply", receipt)
	}
	facts, found := switchFacts(t, f.app, worker)
	if !found {
		t.Fatal("no boundary row")
	}
	if len(facts.SettledUnanswered) != 0 {
		t.Fatalf("facts list %+v as settled unanswered; the request was answered", facts.SettledUnanswered)
	}
}

// switchFacts reads the facts of threadID's last boundary row.
func switchFacts(t *testing.T, a *App, threadID string) (sessionswitch.Facts, bool) {
	t.Helper()
	items, err := a.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Kind != store.ItemKindSession {
			continue
		}
		data, err := a.store.GetPayloadData(threadID, items[i].PayloadID)
		if err != nil {
			t.Fatal(err)
		}
		var facts sessionswitch.Facts
		if err := json.Unmarshal(data, &facts); err != nil {
			t.Fatal(err)
		}
		return facts, true
	}
	return sessionswitch.Facts{}, false
}

// A thread bound to a dedicated account refuses a switch to another
// provider, with the reason; a switch on its provider keeps the binding.
func TestABoundThreadSwitchesOnlyOnItsProvider(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	ref, _, err := f.app.store.ThreadAccount(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.store.BindThreadAccount(ref, "claude-work"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.store.UpsertItem(store.Item{ID: "ran", ThreadID: f.caller.ID, TurnIndex: 0, Kind: "user_text",
		Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	_, err = f.app.startNextThreadSession(t.Context(), f.caller.ID, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
	if !errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), "dedicated account of claude") {
		t.Fatalf("cross-provider switch of a bound thread = %v; want it refused", err)
	}
	if live, err := f.app.store.LiveSession(f.caller.ID); err != nil || live.Seq() != 0 {
		t.Fatalf("live session after the refusal %+v, %v; want the first", live, err)
	}
	if _, err := f.app.startNextThreadSession(t.Context(), f.caller.ID, nextThreadSession{Provider: string(provider.Claude), Model: "claude-sonnet-4-6"}); err != nil {
		t.Fatalf("same-provider switch of a bound thread: %v", err)
	}
	if _, account, err := f.app.store.ThreadAccount(f.caller.ID); err != nil || account != "claude-work" {
		t.Fatalf("account after a same-provider switch %q, %v; want the binding kept", account, err)
	}
}

// A Claude terminal mode thread refuses a switch, with the reason.
func TestAClaudeTerminalModeThreadRefusesASessionSwitch(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	thread, err := createTestThread(t, f.app, string(provider.ClaudeTUI), t.TempDir(), "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.store.UpsertItem(store.Item{ID: "ran", ThreadID: thread.ID, TurnIndex: 0, Kind: "user_text",
		Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	_, err = f.app.startNextThreadSession(t.Context(), thread.ID, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
	if !errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), "Claude terminal mode cannot switch sessions") {
		t.Fatalf("switch of a terminal mode thread = %v; want it refused", err)
	}
}

// Running background work refuses a switch without the person's consent;
// with it, the switch kills the work and the block says how much ended.
func TestASessionSwitchKillsBackgroundWorkOnlyWithConsent(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.claudeTurns(t, append(restShellLaunch("bg-1", "task-1", "Watching."), mockClaudeResultLine))
	f.send(t, "watch the deploy")
	if running, err := f.app.countRunningBackgroundTasks(f.caller.ID); err != nil || running != 1 {
		t.Fatalf("running background tasks %d, %v; want 1", running, err)
	}
	f.refused(t, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}, "running background tasks must be killed first")

	if _, err := f.app.startNextThreadSession(t.Context(), f.caller.ID, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4", KillRunningBackgroundTasks: true}); err != nil {
		t.Fatalf("switch with consent: %v", err)
	}
	if running, err := f.app.countRunningBackgroundTasks(f.caller.ID); err != nil || running != 0 {
		t.Fatalf("running background tasks after the switch %d, %v; want none", running, err)
	}
	// The session's close ended the task, and its completion says so.
	items, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	var completions []store.Item
	for _, item := range items {
		if item.CompletionOf != "" {
			completions = append(completions, item)
		}
	}
	if len(completions) != 1 || completions[0].CompletionOf != "bg-1" {
		t.Fatalf("completions after the switch %+v; want the close's one for bg-1", completions)
	}
	f.send(t, "next")
	if inputs := codexTurnInputs(t, f.codexLog); len(inputs) != 1 || !strings.Contains(inputs[0], "- Background tasks ended with the previous session: 1\n") {
		t.Fatalf("codex inputs %q; want the block to say one background task ended", inputs)
	}
}

// A Codex session's background terminals belong to its app-server, which
// outlives the session: with consent, a switch from Codex has them
// cleaned while the session is still open, before it ends the session,
// and the task no longer counts as running. The kill's own clean of each
// agent thread is TestRevertAndDeleteCleanEachCodexThreadThatRunsACommand's.
func TestASessionSwitchFromCodexCleansItsTerminalsBeforeTheSessionEnds(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first on claude")
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	f.send(t, "on codex")
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.store.AppendItem(store.Item{
		ID: "codex-bg-1", ThreadID: f.caller.ID, TurnIndex: next - 1, Kind: "tool_call", Role: "assistant",
		Status: "running", IsBackground: true, Summary: "Bash: serve", ToolName: "Bash",
		CreatedAt: time.Now().UnixMilli(), UpdatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	f.refused(t, nextThreadSession{Provider: string(provider.Claude), Model: "claude-opus-4-7"}, "running background tasks must be killed first")
	if methods := codexMethods(t, f.codexLog); methods["thread/backgroundTerminals/clean"] != 0 {
		t.Fatalf("codex was sent %v before consent; want no clean", methods)
	}

	if _, err := f.app.startNextThreadSession(t.Context(), f.caller.ID, nextThreadSession{Provider: string(provider.Claude), Model: "claude-opus-4-7", KillRunningBackgroundTasks: true}); err != nil {
		t.Fatalf("switch with consent: %v", err)
	}
	var order []string
	raw, err := os.ReadFile(f.codexLog)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		var request struct {
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &request) == nil && (request.Method == "thread/backgroundTerminals/clean" || request.Method == "thread/unsubscribe") {
			order = append(order, request.Method)
		}
	}
	if len(order) < 2 || order[0] != "thread/backgroundTerminals/clean" || !slices.Contains(order, "thread/unsubscribe") {
		t.Fatalf("codex was sent %q; want the clean before the session's unsubscribe", order)
	}
	if running, err := f.app.countRunningBackgroundTasks(f.caller.ID); err != nil || running != 0 {
		t.Fatalf("running background tasks after the switch %d, %v; want none", running, err)
	}
}

// The block rides each message of the new session until a turn that
// carried it ends without an error: a first turn that failed leaves the
// next message carrying the same block, byte for byte, and the message
// after a turn that took it carries none.
func TestTheBlockRidesUntilATurnTakesIt(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.claudeTurns(t,
		[]string{`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["the build broke"]}`},
		[]string{`{"type":"assistant","message":{"id":"msg-2","role":"assistant","content":[{"type":"text","text":"ok"}]}}`, mockClaudeResultLine},
		[]string{`{"type":"assistant","message":{"id":"msg-3","role":"assistant","content":[{"type":"text","text":"ok"}]}}`, mockClaudeResultLine},
	)
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	f.send(t, "fails")
	if turn, ok, err := f.app.store.GetTurnByThreadIndex(f.caller.ID, 2); err != nil || !ok || turn.ErrorMessage == "" {
		t.Fatalf("turn 2 %+v found=%v err=%v; want it failed", turn, ok, err)
	}
	f.send(t, "retries")
	f.send(t, "after")
	sent := f.claudeSent(t)
	if len(sent) != 4 {
		t.Fatalf("claude was written %q; want four messages", sent)
	}
	failedBlock, ok := strings.CutSuffix(sent[1], "fails")
	retriedBlock, ok2 := strings.CutSuffix(sent[2], "retries")
	if !ok || !ok2 || !strings.HasPrefix(failedBlock, appMessageOpening+switchBlockOpening) || failedBlock != retriedBlock {
		t.Fatalf("the failed turn's message %q and the retry %q; want the same block ahead of each", sent[1], sent[2])
	}
	if sent[3] != "after" {
		t.Fatalf("the message after the block was taken %q; want it as typed", sent[3])
	}
	// The next Claude session keeps a task list of its own, so the closed
	// session's tasks do not seed it.
	tasks, err := os.ReadFile(f.claudeLog + ".tasks")
	if err != nil {
		t.Fatal(err)
	}
	if want := f.caller.ID + "-session-1\n"; string(tasks) != want {
		t.Fatalf("the next session's Claude task lists %q; want %q", tasks, want)
	}
}

// A switch of a session that ran no turn closes it like any other: the
// closed session holds only its boundary turn, the first switch's boundary
// row keeps its facts, the one-time facts of the opening no turn took ride
// on to the next session's block (the open tasks, the background tasks
// ended, and a request the first switch settled), and the next Claude
// session keeps a task list of its own.
func TestASwitchOfASessionThatRanNoTurnClosesIt(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	gate := filepath.Join(t.TempDir(), "turn")
	f.claudeTurns(t,
		append(restShellLaunch("bg-1", "task-1", "Watching.")[1:], testutil.MockWaitForFile(gate), mockClaudeResultLine),
		[]string{`{"type":"assistant","message":{"id":"msg-2","role":"assistant","content":[{"type":"text","text":"ok"}]}}`, mockClaudeResultLine},
	)
	ack, err := f.adapter().Spawn(t.Context(), f.callerIdentity(), threadtools.SpawnCall{Prompt: "watch the deploy"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	worker := ack.ThreadID
	f.awaitTurnRunning(t, ack.Token)
	f.armLoop(t, worker, "deploy")
	release(t, gate)
	awaitThreadTurnEnd(t, f.app, worker, 0)
	f.awaitRestHold(t, ack)
	if err := f.app.store.SetThreadLiveTodo(worker, store.ThreadLiveTodo{Steps: []store.ThreadLiveTodoStep{
		{Step: "wire the parser", Status: "in_progress"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.startNextThreadSession(t.Context(), worker, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4", KillRunningBackgroundTasks: true}); err != nil {
		t.Fatalf("switch to codex: %v", err)
	}
	if receipt := f.receipt(t, ack.Token); receipt.State != store.ThreadReceiptInterrupted {
		t.Fatalf("receipt after the first switch %+v; want it settled unanswered", receipt)
	}
	first := closedSessionOf(t, f.app, worker, 0)
	firstFacts, err := f.app.store.GetPayloadData(worker, first.BoundaryItemID)
	if err != nil || len(firstFacts) == 0 {
		t.Fatalf("the first boundary row's facts %q, %v", firstFacts, err)
	}

	if _, err := f.app.startNextThreadSession(t.Context(), worker, nextThreadSession{Provider: string(provider.Claude), Model: "claude-sonnet-4-6"}); err != nil {
		t.Fatalf("switch to claude: %v", err)
	}

	live, err := f.app.store.LiveSession(worker)
	if err != nil || live.Seq() != 2 || live.FirstTurn() != 3 || live.Provider() != string(provider.Claude) {
		t.Fatalf("live session %+v, %v; want seq 2 on claude from turn 3", live, err)
	}
	second := closedSessionOf(t, f.app, worker, 2)
	if second.Seq != 1 || second.FirstTurn != 2 || second.EndTurn != 3 || second.Provider != string(provider.Codex) {
		t.Fatalf("second closed session %+v; want seq 1 on codex holding only its boundary turn 2", second)
	}
	boundary, found, err := f.app.store.GetThreadItem(worker, second.BoundaryItemID)
	if err != nil || !found || boundary.TurnIndex != 2 || boundary.Summary != "New session: codex gpt-5.4 -> claude claude-sonnet-4-6" {
		t.Fatalf("second boundary row %+v found=%v err=%v", boundary, found, err)
	}
	if after, err := f.app.store.GetPayloadData(worker, first.BoundaryItemID); err != nil || string(after) != string(firstFacts) {
		t.Fatalf("the first boundary row's facts became %q, %v; want %q unchanged", after, err, firstFacts)
	}

	if _, err := f.app.SendMessageWithOptions(t.Context(), worker, "back on claude", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	awaitThreadTurnEnd(t, f.app, worker, 3)
	sent := f.claudeSent(t)
	if len(sent) != 2 || !strings.HasPrefix(sent[1], appMessageOpening+switchBlockOpening+"codex gpt-5.4 -> claude claude-sonnet-4-6.") {
		t.Fatalf("claude was written %q; want the block of the second switch", sent)
	}
	settled := `- Requests you had read, now settled unanswered: token ` + ack.Token + ` from "` + f.caller.Title + `" (` + f.caller.ID + `)` + "\n"
	for _, carried := range []string{"- Background tasks ended with the previous session: 1\n", "wire the parser", settled} {
		if !strings.Contains(sent[1], carried) {
			t.Fatalf("claude was written %q; want the carried fact %q", sent[1], carried)
		}
	}
	if inputs := codexTurnInputs(t, f.codexLog); len(inputs) != 0 {
		t.Fatalf("codex was sent %q; its session ran no turn", inputs)
	}
	tasks, err := os.ReadFile(f.claudeLog + ".tasks")
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(tasks)), "\n"); lines[len(lines)-1] != worker+"-session-2" {
		t.Fatalf("the Claude task lists %q; want the last on session 2", lines)
	}
}

// A fork of a thread that just switched inherits the closed session and
// its boundary turn, and switches in its turn.
func TestAForkOfASwitchedThreadSwitches(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	fork, err := f.app.ForkThread(t.Context(), f.caller.ID, nil)
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	t.Cleanup(func() { stopSessionChecked(t, f.app, fork.ID) })
	if _, err := f.app.startNextThreadSession(t.Context(), fork.ID, nextThreadSession{Provider: string(provider.Agy), Model: "gemini-3.1-pro-high"}); err != nil {
		t.Fatalf("switch of the fork: %v", err)
	}
	if live, err := f.app.store.LiveSession(fork.ID); err != nil || live.Seq() != 2 || live.FirstTurn() != 3 || live.Provider() != string(provider.Agy) {
		t.Fatalf("the fork's live session %+v, %v; want seq 2 on agy from turn 3", live, err)
	}
	if live, err := f.app.store.LiveSession(f.caller.ID); err != nil || live.Seq() != 1 || live.Provider() != string(provider.Codex) {
		t.Fatalf("the source's live session %+v, %v; want it unchanged", live, err)
	}
}

// A switch keeps the thread's runtime mode; the picked model's profile
// gives the rest of the settings.
func TestASwitchKeepsTheThreadsRuntimeMode(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	if err := f.app.store.UpdateRuntimeMode(f.caller.ID, string(provider.RuntimeReadOnly)); err != nil {
		t.Fatal(err)
	}
	if err := f.app.store.UpsertChatModelProfile(store.ChatModelProfile{Provider: string(provider.Codex), Model: "gpt-5.4",
		RuntimeMode: string(provider.RuntimeFullAccess), ReasoningEffort: "high"}); err != nil {
		t.Fatal(err)
	}
	thread := f.switchTo(t, string(provider.Codex), "gpt-5.4")
	if thread.RuntimeMode != string(provider.RuntimeReadOnly) || thread.ReasoningEffort != "high" {
		t.Fatalf("thread after the switch has mode %q effort %q; want read-only from the thread, high from the profile", thread.RuntimeMode, thread.ReasoningEffort)
	}
}

// A runtime-mode change that lands while the switch waits for the thread's
// mutation lock, as a Claude permission report writes it, stays: the
// switch does not write the thread's runtime mode.
func TestARuntimeModeChangeDuringASwitchStays(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	id := f.caller.ID
	if err := f.app.store.UpdateRuntimeMode(id, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	unlockMutable, err := f.app.threadApplication().LockMutable(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	switched := make(chan error, 1)
	go func() {
		_, err := f.app.startNextThreadSession(context.Background(), id, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
		switched <- err
	}()
	waitfor.Until(t, "the switch to wait on the mutation lock", func() bool { return f.app.threadApplication().MutationRefs(id) == 2 })
	if changed, err := f.app.store.SwapRuntimeMode(id, string(provider.RuntimeFullAccess), string(provider.RuntimeApprovalRequired)); err != nil || !changed {
		t.Fatalf("swap the runtime mode: changed %v, %v", changed, err)
	}
	unlockMutable()
	if err := <-switched; err != nil {
		t.Fatalf("switch: %v", err)
	}
	thread, err := f.app.store.GetThread(id)
	if err != nil {
		t.Fatal(err)
	}
	if thread.RuntimeMode != string(provider.RuntimeApprovalRequired) {
		t.Fatalf("runtime mode after the switch = %q, want the %q that landed during it", thread.RuntimeMode, provider.RuntimeApprovalRequired)
	}
}

// A caller without threads:autonomy whose thread widens to full access
// while the switch waits for the mutation lock is refused before the
// session ends: the switch authorizes against the mode read under its
// locks.
func TestASwitchAuthorizesTheModeReadUnderItsLocks(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	id := f.caller.ID
	if err := f.app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	limited := pairSessionWithScopes(t, f.app, "thumb-limited", []identity.Scope{identity.ScopeThreadsRead, identity.ScopeThreadsOperate})
	if err := f.app.store.UpdateRuntimeMode(id, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatal(err)
	}
	before, ok := f.app.sessionManager().get(id)
	if !ok {
		t.Fatal("the thread has no live session")
	}
	unlockMutable, err := f.app.threadApplication().LockMutable(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	switched := make(chan error, 1)
	go func() {
		_, err := f.app.startNextThreadSession(callFrom(limited.ID, false), id, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
		switched <- err
	}()
	waitfor.Until(t, "the switch to wait on the mutation lock", func() bool { return f.app.threadApplication().MutationRefs(id) == 2 })
	if changed, err := f.app.store.SwapRuntimeMode(id, string(provider.RuntimeApprovalRequired), string(provider.RuntimeFullAccess)); err != nil || !changed {
		t.Fatalf("swap the runtime mode: changed %v, %v", changed, err)
	}
	unlockMutable()
	wantScopeRefusal(t, <-switched, transport.ScopeThreadsAutonomy)
	if after, ok := f.app.sessionManager().get(id); !ok || after.Token != before.Token {
		t.Fatal("the refused switch ended the session")
	}
	if thread, err := f.app.store.GetThread(id); err != nil || thread.Provider != string(provider.Claude) {
		t.Fatalf("the refused switch moved the thread to %q (%v)", thread.Provider, err)
	}
}

// A frame of the closed session that arrives after the switch files
// nothing: not before the next session starts, and not into its turns
// after it did.
func TestALateFrameOfTheClosedSessionFilesNothing(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	closed, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok {
		t.Fatal("no live session before the switch")
	}
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	late := func(stage string) {
		t.Helper()
		before, err := f.app.store.ListItems(f.caller.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, evt := range []provider.ProviderEvent{
			{Kind: provider.EventTurnStart, ThreadID: f.caller.ID, SessionToken: closed.Token},
			{Kind: provider.EventTextDelta, ThreadID: f.caller.ID, SessionToken: closed.Token, Content: "late text"},
		} {
			if err := f.app.triageRouter().Handle(evt); err != nil {
				t.Fatalf("%s: handle %s: %v", stage, evt.Kind, err)
			}
		}
		after, err := f.app.store.ListItems(f.caller.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before) {
			t.Fatalf("%s: the closed session's frames wrote %d rows", stage, len(after)-len(before))
		}
		if _, active, err := f.app.store.GetActiveTurn(f.caller.ID); err != nil || active {
			t.Fatalf("%s: a turn is open after the closed session's frames (err %v)", stage, err)
		}
	}
	late("before the next session")
	f.send(t, "on codex")
	late("after the next session started")
}

// A request the session had read and not answered when the switch came
// settles unanswered once the switch commits, as at any session end, and
// the block names it with its sender. The worker arms a loop during the
// turn that read the request, which keeps the request open past the turn
// and through the switch, which keeps the loop.
func TestASwitchSettlesTheRequestsTheSessionReadUnanswered(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	gate := filepath.Join(t.TempDir(), "turn")
	f.claudeTurns(t, gatedTurn(gate, "Looping on the deploy.")[1:])
	ack, err := f.adapter().Spawn(t.Context(), f.callerIdentity(), threadtools.SpawnCall{Prompt: "watch the deploy", Notify: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	worker := ack.ThreadID
	f.awaitTurnRunning(t, ack.Token)
	f.armLoop(t, worker, "deploy")
	release(t, gate)
	awaitThreadTurnEnd(t, f.app, worker, 0)
	f.awaitRestHold(t, ack)
	if receipt := f.receipt(t, ack.Token); receipt.State != store.ThreadReceiptRunning || receipt.TurnID == "" {
		t.Fatalf("receipt after the turn that read it %+v; want it read and open", receipt)
	}

	if _, err := f.app.startNextThreadSession(t.Context(), worker, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}); err != nil {
		t.Fatalf("switch: %v", err)
	}
	if receipt := f.receipt(t, ack.Token); receipt.State != store.ThreadReceiptInterrupted || receipt.Cause != threadtools.CauseSessionEndedUnanswered {
		t.Fatalf("receipt after the switch %+v; want it settled unanswered", receipt)
	}
	// The caller is told after the commit.
	waitfor.Until(t, "the caller to be told", func() bool {
		_, found, err := f.app.findRecordedSend(f.caller.ID, threadWakeSendID(ack.Token))
		return err == nil && found
	})
	if _, err := f.app.SendMessageWithOptions(t.Context(), worker, "on codex", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	awaitThreadTurnEnd(t, f.app, worker, 2)
	want := `- Requests you had read, now settled unanswered: token ` + ack.Token + ` from "` + f.caller.Title + `" (` + f.caller.ID + `)` + "\n"
	if inputs := codexTurnInputs(t, f.codexLog); len(inputs) != 1 || !strings.Contains(inputs[0], want) {
		t.Fatalf("codex inputs %q; want the line %q", inputs, want)
	}
}

// A boundary turn holds only a switch's rows, so a tail or head of n turns
// does not count it: one inside the window, or at its edge, comes with it.
func TestATranscriptWindowDoesNotCountABoundaryTurn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name              string
		edge, turns, want int
		boundaries        []int
		head              bool
	}{
		{name: "tail, never switched", edge: 9, turns: 3, want: 7},
		{name: "tail of one, live session empty", edge: 1, turns: 1, want: 0, boundaries: []int{1}},
		{name: "tail, boundary right before", edge: 5, turns: 3, want: 2, boundaries: []int{2}},
		{name: "tail, boundary inside", edge: 5, turns: 3, want: 2, boundaries: []int{4}},
		{name: "tail, two boundaries", edge: 4, turns: 2, want: 1, boundaries: []int{1, 3}},
		{name: "tail, boundary far before", edge: 9, turns: 3, want: 7, boundaries: []int{2}},
		{name: "tail of one, switched twice with no send between", edge: 3, turns: 1, want: 1, boundaries: []int{2, 3}},
		{name: "head, never switched", edge: 0, turns: 3, want: 2, head: true},
		{name: "head of one, boundary right after", edge: 0, turns: 1, want: 1, boundaries: []int{1}, head: true},
		{name: "head, two boundaries", edge: 0, turns: 2, want: 3, boundaries: []int{1, 3}, head: true},
		{name: "head, boundary far after", edge: 0, turns: 2, want: 1, boundaries: []int{5}, head: true},
		{name: "head, switched twice with no send between", edge: 0, turns: 2, want: 3, boundaries: []int{2, 3}, head: true},
	} {
		got := tailStart(c.edge, c.turns, c.boundaries)
		if c.head {
			got = headEnd(c.edge, c.turns, c.boundaries)
		}
		if got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

// thread_show's tail of one turn right after a switch shows the closed
// session's last turn and the switch; once the next session ran a turn, it
// shows the switch and that turn.
func TestThreadShowsTailOfOneAfterASwitch(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.send(t, "second")
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	tail := func() threadtools.WindowBounds {
		t.Helper()
		bounds, err := f.adapter().ResolveWindow(t.Context(), threadtools.WindowQuery{ThreadID: f.caller.ID, Kind: threadtools.WindowTail, Turns: 1})
		if err != nil {
			t.Fatal(err)
		}
		return bounds
	}
	if bounds := tail(); bounds.From != turnFloor(1) || bounds.To < turnFloor(2) || bounds.To > turnCeil(2) {
		t.Fatalf("tail 1 right after the switch %+v; want turn 1 through the boundary turn 2", bounds)
	}
	f.send(t, "on codex")
	if bounds := tail(); bounds.From != turnFloor(2) || bounds.To < turnFloor(3) || bounds.To > turnCeil(3) {
		t.Fatalf("tail 1 after the next session's turn %+v; want the boundary turn 2 through turn 3", bounds)
	}
}

// The block points at thread_show and thread_search only when the next
// session has them.
func TestTheBlockNamesThreadToolsOnlyWhenTheSessionHasThem(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		on   bool
		want string
	}{
		"tools on":  {on: true, want: "read them with thread_show"},
		"tools off": {on: false, want: "Earlier turns are in this thread (turns 0-0)."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSwitchFixture(t)
			f.send(t, "first")
			if _, err := f.app.settings.Update(map[string]any{"threadToolsEnabled": c.on}); err != nil {
				t.Fatal(err)
			}
			f.switchTo(t, string(provider.Codex), "gpt-5.4")
			f.send(t, "on codex")
			inputs := codexTurnInputs(t, f.codexLog)
			if len(inputs) != 1 || !strings.Contains(inputs[0], c.want) || (!c.on && strings.Contains(inputs[0], "thread_show")) {
				t.Fatalf("codex inputs %q; want the block to say %q", inputs, c.want)
			}
		})
	}
}

// A session row reads as its summary in a transcript that asks for every
// body and in a read of the item; its facts are the app's.
func TestThreadToolsReadASessionRowAsItsSummary(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	boundary := f.closedSession(t, 0).BoundaryItemID
	const summary = "New session: claude claude-opus-4-7 -> codex gpt-5.4"
	slice, err := f.adapter().Transcript(t.Context(), threadtools.TranscriptQuery{ThreadID: f.caller.ID,
		From: turnFloor(0), To: turnCeil(1), Limit: 50, Include: []string{threadtools.IncludeAll}})
	if err != nil {
		t.Fatal(err)
	}
	var row *threadtools.Item
	for i := range slice.Items {
		if slice.Items[i].ID == boundary {
			row = &slice.Items[i]
		}
	}
	if row == nil || row.Text != summary || row.Size != int64(len(summary)) {
		t.Fatalf("the session row in the transcript %+v; want its summary %q", row, summary)
	}
	payload, err := f.adapter().ItemPayload(t.Context(), threadtools.PayloadQuery{ThreadID: f.caller.ID, ItemID: boundary, MaxBytes: 4096})
	if err != nil || string(payload.Bytes) != summary {
		t.Fatalf("the session row's item read %q, %v; want its summary %q", payload.Bytes, err, summary)
	}
}

// A client's read of a session row's payload is the opening block the
// session's first message carried, never the facts it was built from: in
// one read, and in a preview and chunks that join to the same text.
func TestASessionRowsPayloadReadsAsItsOpeningBlock(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	f.send(t, "next")
	row, found, err := f.app.store.GetThreadItem(f.caller.ID, f.closedSession(t, 0).BoundaryItemID)
	if err != nil || !found {
		t.Fatalf("the session row: found=%v err=%v", found, err)
	}
	content, err := f.app.GetPayloadData(f.caller.ID, row.PayloadID)
	if err != nil {
		t.Fatal(err)
	}
	sent := f.claudeSent(t)
	if len(sent) != 2 || !strings.HasPrefix(content.Data, switchBlockOpening) || !strings.Contains(sent[1], content.Data) {
		t.Fatalf("the session row's payload read %q; want the block the next session was sent in %q", content.Data, sent)
	}
	if json.Valid([]byte(content.Data)) {
		t.Fatalf("the session row's payload read the facts %q", content.Data)
	}
	preview, err := f.app.GetPayloadPreview(f.caller.ID, row.PayloadID, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Data) > 16 || preview.IsComplete {
		t.Fatalf("a preview of 16 bytes read %q, complete=%v; want the block's first 16 bytes", preview.Data, preview.IsComplete)
	}
	joined, chunks := readPayloadChunks(t, f.app, f.caller.ID, row.PayloadID, preview, len(content.Data))
	if joined != content.Data || preview.TotalSize != len(content.Data) || chunks < 2 {
		t.Fatalf("the preview and %d chunks read %q of %d bytes; want %q in more than one chunk", chunks, joined, preview.TotalSize, content.Data)
	}
}

// readPayloadChunks is preview's text followed by the chunks of 64 bytes
// that complete it, and the number of chunks read. A read that never
// completes stops once it has read more than size bytes.
func readPayloadChunks(t *testing.T, a *App, threadID, payloadID string, preview PayloadPreview, size int) (string, int) {
	t.Helper()
	joined, chunks := preview.Data, 0
	for next, complete := preview.NextOffset, preview.IsComplete; !complete && len(joined) <= size; chunks++ {
		chunk, err := a.GetPayloadChunk(threadID, payloadID, next, 64)
		if err != nil {
			t.Fatal(err)
		}
		joined += chunk.Data
		next, complete = chunk.NextOffset, chunk.IsComplete
	}
	return joined, chunks
}

// What a session row shows is what the store holds for it: a read before
// and after the thread tools are turned off returns the same bytes, and a
// preview read before and its chunks read after join to them.
func TestASessionRowReadsTheSameBytesWhateverTheToolSetting(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	row, found, err := f.app.store.GetThreadItem(f.caller.ID, f.closedSession(t, 0).BoundaryItemID)
	if err != nil || !found {
		t.Fatalf("the session row: found=%v err=%v", found, err)
	}
	before, err := f.app.GetPayloadData(f.caller.ID, row.PayloadID)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := f.app.GetPayloadPreview(f.caller.ID, row.PayloadID, 16)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.settings.Update(map[string]any{"threadToolsEnabled": false}); err != nil {
		t.Fatal(err)
	}
	after, err := f.app.GetPayloadData(f.caller.ID, row.PayloadID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Data != before.Data {
		t.Fatalf("the session row read %q with the thread tools on and %q with them off; want the same bytes", before.Data, after.Data)
	}
	if joined, _ := readPayloadChunks(t, f.app, f.caller.ID, row.PayloadID, preview, len(before.Data)); joined != before.Data {
		t.Fatalf("a preview before the change and its chunks after it read %q; want %q", joined, before.Data)
	}
}

// Each session row reads as the block of its own switch, a row of a
// session that ran no turn of its own included.
func TestEachSessionRowReadsAsItsOwnSwitchesBlock(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	boundaries, err := f.app.store.BoundaryTurns(f.caller.ID)
	if err != nil || len(boundaries) != 2 {
		t.Fatalf("boundary turns %v, %v; want two", boundaries, err)
	}
	for i, want := range []string{"claude claude-opus-4-7 -> claude claude-sonnet-4-6.", "claude claude-sonnet-4-6 -> codex gpt-5.4."} {
		row, found, err := f.app.store.GetThreadItem(f.caller.ID, f.closedSession(t, boundaries[i]).BoundaryItemID)
		if err != nil || !found {
			t.Fatalf("session row %d: found=%v err=%v", i, found, err)
		}
		content, err := f.app.GetPayloadData(f.caller.ID, row.PayloadID)
		if err != nil || !strings.HasPrefix(content.Data, switchBlockOpening+want) {
			t.Fatalf("session row %d read %q, %v; want the block of its switch, %q", i, content.Data, err, want)
		}
	}
}

// A switch refuses a thread whose sessions it does not own: a workflow
// thread's, an archived thread's, and an assistant's while assistants are
// off.
func TestASwitchRefusesAThreadWhoseSessionsItDoesNotOwn(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		mode   string
		setup  func(t *testing.T, f *requestFixture, threadID string)
		reason string
	}{
		"workflow": {mode: threadmode.ModeWorkflow, reason: "a workflow thread's sessions belong to its run"},
		"archived": {mode: threadmode.ModeChat, reason: "the thread is archived", setup: func(t *testing.T, f *requestFixture, threadID string) {
			if _, _, err := f.app.store.ArchiveThread(threadID); err != nil {
				t.Fatal(err)
			}
		}},
		"assistants off": {mode: threadmode.ModeChat, reason: "", setup: func(t *testing.T, f *requestFixture, threadID string) {
			f.app.registerSettingsBroadcast()
			testAssistant(t, f.app, threadID)
			setAssistants(t, f.app, false)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			thread := testThread(uuid.NewString())
			thread.Provider, thread.Model, thread.Mode, thread.WorkspacePath = string(provider.Claude), "claude-opus-4-7", c.mode, t.TempDir()
			if err := f.app.store.CreateThread(thread); err != nil {
				t.Fatal(err)
			}
			if _, err := f.app.store.UpsertItem(store.Item{ID: "ran", ThreadID: thread.ID, TurnIndex: 0, Kind: "user_text",
				Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
				t.Fatal(err)
			}
			if c.setup != nil {
				c.setup(t, f, thread.ID)
			}
			_, err := f.app.startNextThreadSession(t.Context(), thread.ID, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
			if c.reason != "" && (!errors.Is(err, errSwitchRefused) || !strings.Contains(err.Error(), c.reason)) {
				t.Fatalf("switch = %v; want it refused: %s", err, c.reason)
			}
			if c.reason == "" && (err == nil || !errors.Is(err, errAssistantsOff)) {
				t.Fatalf("switch = %v; want it refused while assistants are off", err)
			}
			if live, err := f.app.store.LiveSession(thread.ID); err != nil || live.Seq() != 0 {
				t.Fatalf("live session after the refusal %+v, %v; want the first", live, err)
			}
		})
	}
}

// A command the provider routes goes as typed after a switch, as after a
// handoff: text before it would turn it into prose. Its turn did not take
// the block, so the next message carries it.
func TestACommandAfterASwitchGoesAsTyped(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	next, err := f.app.store.NextTurnIndex(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.SendMessageWithOptions(t.Context(), f.caller.ID, "/release-notes now", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	f.awaitTurnEnd(t, next)
	f.send(t, "after the command")
	sent := f.claudeSent(t)
	if len(sent) != 3 || sent[1] != "/release-notes now" || !strings.HasPrefix(sent[2], appMessageOpening+switchBlockOpening) {
		t.Fatalf("claude was written %q; want the command as typed, then the block", sent)
	}
}

// A direct send Claude cancels before it runs goes back to the composer
// even when a switch holds the thread when the cancellation lands: the
// switch, waiting on the thread first, finds no send pending, and the
// session's end keeps the undelivered send for the restore that waits
// behind it.
func TestAnUndeliveredSendReachesTheComposerAcrossASwitch(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	id := f.caller.ID
	next, err := f.app.store.NextTurnIndex(id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	row := store.Item{ID: "user:unrun", ThreadID: id, TurnIndex: next, Kind: "user_text", Role: "user", Status: "completed", Summary: "never ran", CreatedAt: now, UpdatedAt: now}
	if _, err := f.app.store.AppendItem(row); err != nil {
		t.Fatal(err)
	}
	unlock := f.app.threadLocks().Lock(id)
	f.app.triageRouter().RegisterPendingSendWithExpectation(id, row.ID, next, triage.PendingSendExpectation{ProviderItemID: "u-unrun"})
	// The switch waits on the thread first, the restore behind it: a
	// channel's waiting senders are served in the order they came.
	switched := make(chan error, 1)
	go func() {
		_, err := f.app.startNextThreadSession(context.Background(), id, nextThreadSession{Provider: string(provider.Claude), Model: "claude-sonnet-4-6"})
		switched <- err
	}()
	waitfor.Until(t, "the switch to wait on the thread", func() bool { return f.app.threadLocks().Refs(id) == 2 })
	for _, state := range []provider.CommandLifecycleState{provider.CommandQueued, provider.CommandCancelled} {
		meta, err := json.Marshal(provider.CommandLifecycleMeta{CommandUUID: "u-unrun", State: state})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.app.triageRouter().Handle(provider.ProviderEvent{Kind: provider.EventCommandLifecycle, ThreadID: id, ItemID: "u-unrun", Meta: meta, Timestamp: time.Now()}); err != nil {
			t.Fatalf("lifecycle %s: %v", state, err)
		}
	}
	waitfor.Until(t, "the restore to wait behind the switch", func() bool { return f.app.threadLocks().Refs(id) == 3 })
	unlock()
	if err := <-switched; err != nil {
		t.Fatalf("switch: %v", err)
	}
	waitfor.Until(t, "the undelivered send to reach the composer", func() bool {
		draft, _, err := f.app.store.GetThreadDraft(id)
		return err == nil && draft.Content == "never ran"
	})
}

// A death of the closed session whose queue restore waits behind a
// committed switch restores nothing: the queue is the next session's.
// Behind a switch whose commit failed, the thread is still on the session
// that died, and the restore returns the queue to the composer as at any
// death.
func TestADeathRestoreWaitingBehindASwitch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		failCommit bool
	}{{"committed", false}, {"failed", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newSwitchFixture(t)
			f.send(t, "first")
			id := f.caller.ID
			sess, ok := f.app.sessionManager().get(id)
			if !ok {
				t.Fatal("the thread has no live session")
			}
			holdFlushQueue(f.app)
			if _, err := f.app.RegisterQueueItem(t.Context(), id, "queued across the death", pageSendOptions(uuid.NewString())); err != nil {
				t.Fatalf("queue: %v", err)
			}
			if c.failCommit {
				execOnStore(t, f.dbPath, `CREATE TRIGGER refuse_session_close BEFORE INSERT ON thread_sessions BEGIN SELECT RAISE(ABORT, 'injected close failure'); END`)
			}
			unlock := f.app.threadLocks().Lock(id)
			switched := make(chan error, 1)
			go func() {
				_, err := f.app.startNextThreadSession(context.Background(), id, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"})
				switched <- err
			}()
			waitfor.Until(t, "the switch to wait on the thread", func() bool { return f.app.threadLocks().Refs(id) == 2 })
			f.app.sessionEventHandler(id, sess.Token, string(provider.Claude), "")(provider.ProviderEvent{
				Kind: provider.EventSessionStatus, ThreadID: id, Content: "error", Timestamp: time.Now(),
			})
			waitfor.Until(t, "the death restore to wait behind the switch", func() bool { return f.app.threadLocks().Refs(id) == 3 })
			unlock()
			if err := <-switched; (err != nil) != c.failCommit {
				t.Fatalf("switch: %v; want it to fail: %v", err, c.failCommit)
			}
			if c.failCommit {
				waitfor.Until(t, "the death restore to return the queue to the composer", func() bool {
					draft, _, err := f.app.store.GetThreadDraft(id)
					return err == nil && draft.Content == "queued across the death"
				})
				return
			}
			waitfor.Until(t, "the death restore to run", func() bool { return f.app.threadLocks().Refs(id) == 0 })
			if draft, _, err := f.app.store.GetThreadDraft(id); err != nil || draft.Content != "" {
				t.Fatalf("draft %q, %v; want the queued message left for the next session", draft.Content, err)
			}
			resumeFlushDispatch(f.app)
			f.app.triageRouter().FlushQueuedItems(id)
			waitfor.Until(t, "codex to be sent the queued message", func() bool {
				return slices.ContainsFunc(codexTurnInputs(t, f.codexLog), func(input string) bool { return strings.Contains(input, "queued across the death") })
			})
		})
	}
}

// A reconnect after a crash that read the thread before a switch committed,
// and reaches the thread lock after, does nothing: it neither tears down,
// which would return the next session's queue to the composer, nor starts
// a session. The queue goes to the next session.
func TestAReconnectBehindACommittedSwitchDoesNothing(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	id := f.caller.ID
	sess, ok := f.app.sessionManager().get(id)
	if !ok {
		t.Fatal("the thread has no live session")
	}
	parked, proceed := make(chan struct{}), make(chan struct{})
	f.app.autoReconnectLockForTest = func(threadID string) {
		if threadID == id {
			close(parked)
			<-proceed
		}
	}
	proc, err := os.FindProcess(sess.ProviderSession().PID())
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-parked:
	case <-time.After(time.Minute):
		t.Fatal("the reconnect after the crash never reached the thread lock")
	}
	// Queued after the commit, so the death's own restore, which may still
	// be waiting for the thread, finds the switch and leaves it.
	holdFlushQueue(f.app)
	if _, err := f.app.startNextThreadSession(t.Context(), id, nextThreadSession{Provider: string(provider.Codex), Model: "gpt-5.4"}); err != nil {
		t.Fatalf("switch: %v", err)
	}
	if _, err := f.app.RegisterQueueItem(t.Context(), id, "queued after the crash", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("queue: %v", err)
	}
	unlock := f.app.threadLocks().Lock(id)
	close(proceed)
	waitfor.Until(t, "the reconnect to wait on the thread", func() bool { return f.app.threadLocks().Refs(id) == 2 })
	unlock()
	waitfor.Until(t, "the reconnect to run", func() bool { return f.app.threadLocks().Refs(id) == 0 })
	if _, live := f.app.sessionManager().get(id); live {
		t.Fatal("the reconnect started a session after the switch")
	}
	if draft, _, err := f.app.store.GetThreadDraft(id); err != nil || draft.Content != "" {
		t.Fatalf("draft %q, %v; want the queued message left for the next session", draft.Content, err)
	}
	resumeFlushDispatch(f.app)
	f.app.triageRouter().FlushQueuedItems(id)
	waitfor.Until(t, "codex to be sent the queued message", func() bool {
		return slices.ContainsFunc(codexTurnInputs(t, f.codexLog), func(input string) bool { return strings.Contains(input, "queued after the crash") })
	})
}

// A reconnect after a crash that a committed switch made do nothing does
// not take the thread's one reconnect attempt: when the next session
// publishes its resume reference and crashes before it serves a turn, its
// own recovery reconnects.
func TestAReconnectThatDoesNothingLeavesTheAttempt(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	// The first Claude process serves its turn; every later one publishes
	// its resume reference and holds its first turn open.
	gate := filepath.Join(t.TempDir(), "turn")
	t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0o600) })
	serves := testutil.WriteMockClaudeScript(t, t.TempDir(), [][]string{{mockClaudeInitLine, testutil.MockReplayUserMessage(),
		`{"type":"assistant","message":{"id":"msg-1","role":"assistant","content":[{"type":"text","text":"done"}]}}`, mockClaudeResultLine}})
	holds := testutil.WriteMockClaudeScript(t, t.TempDir(), [][]string{{mockClaudeInitLine, testutil.MockReplayUserMessage(),
		testutil.MockWaitForFile(gate), mockClaudeResultLine}})
	first := filepath.Join(t.TempDir(), "first")
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "claude.sh"), "#!/bin/bash\nif mkdir "+stringsx.ShellQuote(first)+
		" 2>/dev/null; then exec "+stringsx.ShellQuote(serves)+"; fi\nexec "+stringsx.ShellQuote(holds)+"\n")
	if _, err := f.app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	f.send(t, "first")
	id := f.caller.ID
	crashed, ok := f.app.sessionManager().get(id)
	if !ok {
		t.Fatal("the thread has no live session")
	}
	parked, proceed := make(chan struct{}), make(chan struct{})
	var reconnects atomic.Int32
	f.app.autoReconnectLockForTest = func(threadID string) {
		if threadID == id && reconnects.Add(1) == 1 {
			close(parked)
			<-proceed
		}
	}
	kill := func(sess session) {
		t.Helper()
		proc, err := os.FindProcess(sess.ProviderSession().PID())
		if err != nil {
			t.Fatal(err)
		}
		if err := proc.Kill(); err != nil {
			t.Fatal(err)
		}
	}
	kill(crashed)
	select {
	case <-parked:
	case <-time.After(time.Minute):
		t.Fatal("the reconnect after the crash never reached the thread lock")
	}
	if _, err := f.app.startNextThreadSession(t.Context(), id, nextThreadSession{Provider: string(provider.Claude), Model: "claude-sonnet-4-6"}); err != nil {
		t.Fatalf("switch: %v", err)
	}
	unlock := f.app.threadLocks().Lock(id)
	close(proceed)
	waitfor.Until(t, "the stale reconnect to wait on the thread", func() bool { return f.app.threadLocks().Refs(id) == 2 })
	unlock()
	waitfor.Until(t, "the stale reconnect to run", func() bool { return f.app.threadLocks().Refs(id) == 0 })
	if _, live := f.app.sessionManager().get(id); live {
		t.Fatal("the stale reconnect started a session")
	}

	if _, err := f.app.SendMessageWithOptions(t.Context(), id, "on the next session", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	var next session
	waitfor.Until(t, "the next session to publish its resume reference", func() bool {
		thread, err := f.app.store.GetThread(id)
		var live bool
		next, live = f.app.sessionManager().get(id)
		return err == nil && thread.SessionRef != "" && live
	})
	kill(next)
	waitfor.Within(t, 30*time.Second, "the next session's recovery to reconnect", func() bool {
		sess, live := f.app.sessionManager().get(id)
		return live && sess.Token != next.Token
	})
}

// A reconnect after a crash that reaches the thread lock after the next
// session published its resume reference and the person stopped it does
// nothing: the reference it would resume is the next session's, which
// nobody asked to restart. Only the death's guard tells it apart; the
// locked read finds a reference and no live session.
func TestAStaleReconnectLeavesAStoppedNextSessionStopped(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	id := f.caller.ID
	crashed, ok := f.app.sessionManager().get(id)
	if !ok {
		t.Fatal("the thread has no live session")
	}
	parked, proceed := make(chan struct{}), make(chan struct{})
	var reconnects atomic.Int32
	f.app.autoReconnectLockForTest = func(threadID string) {
		if threadID == id && reconnects.Add(1) == 1 {
			close(parked)
			<-proceed
		}
	}
	proc, err := os.FindProcess(crashed.ProviderSession().PID())
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-parked:
	case <-time.After(time.Minute):
		t.Fatal("the reconnect after the crash never reached the thread lock")
	}
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	f.send(t, "on the next session")
	if thread, err := f.app.store.GetThread(id); err != nil || thread.SessionRef == "" {
		t.Fatalf("the next session published no resume reference: %+v, %v", thread, err)
	}
	stopSessionChecked(t, f.app, id)

	unlock := f.app.threadLocks().Lock(id)
	close(proceed)
	waitfor.Until(t, "the stale reconnect to wait on the thread", func() bool { return f.app.threadLocks().Refs(id) == 2 })
	unlock()
	waitfor.Until(t, "the stale reconnect to run", func() bool { return f.app.threadLocks().Refs(id) == 0 })
	if _, live := f.app.sessionManager().get(id); live {
		t.Fatal("the stale reconnect restarted the next session the person stopped")
	}
}

// A queued message that was to join the first turn of a session a switch
// started, which ended before the steer reached it, opens a fresh turn
// instead; that turn carries the opening block, on the wire and in the
// row's metadata.
func TestAQueuedJoinThatOpensATurnCarriesTheOpeningBlock(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: func(eventchan.Event) {}})))
	thread := testThread("flush-codex-opening")
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if err := app.store.InsertTurn(store.Turn{TurnID: "turn-0", ThreadID: thread.ID, TurnIndex: 0, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := app.store.UpdateTurnCompleted("turn-0", now, "end_turn", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := app.store.UpsertItem(store.Item{ID: "ran", ThreadID: thread.ID, TurnIndex: 0, Kind: "user_text",
		Role: "user", Status: "completed", Summary: "hi", CreatedAt: now, UpdatedAt: now}, nil); err != nil {
		t.Fatal(err)
	}
	live, err := app.store.LiveSession(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := app.store.StartNextSession(live, store.ThreadModelSettings{Provider: string(provider.Codex), Model: "gpt-5.5"},
		store.SessionBoundary{ItemID: "session-1", Facts: func([]string) (json.RawMessage, error) { return []byte(`{}`), nil }}); err != nil {
		t.Fatal(err)
	}
	// The session's first turn, which the app still records as running.
	if err := app.store.InsertTurn(store.Turn{TurnID: "turn-2", ThreadID: thread.ID, TurnIndex: 2, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	thread, err = app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	starts := filepath.Join(t.TempDir(), "turn-start.log")
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "codex-no-active-turn.sh"), `#!/bin/sh
while IFS= read -r line; do
    id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
    if [ -z "$id" ]; then continue; fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/start"'; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"codex-opening"}}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/steer"'; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"NoActiveTurn"}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/start"'; then
        printf '%s\n' "$line" >> `+stringsx.ShellQuote(starts)+`
        printf '{"jsonrpc":"2.0","id":%s,"result":{"turnId":"start-turn"}}\n' "$id"
        continue
    fi
`+testutil.MockCodexUnsubscribeShell+`    printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
done
`)
	sess := installCodexTestSessionWithEvents(t, app, thread, binary, func(provider.ProviderEvent) {})
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Codex), Token: "opening-token", Codex: sess})

	dispatchThroughWorker(t, app, thread.ID, []triage.QueuedFlushItem{{ID: "queue:opening", Message: "joined late"}})

	flushed := app.triageRouter().LiveStateSnapshotForThread(thread.ID).FlushedItems
	if len(flushed) != 1 || !strings.HasPrefix(flushed[0].UserItemID, "user:3:flush:") {
		t.Fatalf("pending flushed items %+v; want one, opening turn 3", flushed)
	}
	meta, err := usermessage.FromItem(store.Item{Kind: "user_text", Meta: flushed[0].UserMeta})
	if err != nil || !strings.HasPrefix(meta.HandOffBlock, switchBlockOpening) {
		t.Fatalf("the row's opening block %q, %v; want the switch's", meta.HandOffBlock, err)
	}
	raw, err := os.ReadFile(starts)
	if err != nil {
		t.Fatal(err)
	}
	var start struct {
		Params struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &start); err != nil || len(start.Params.Input) == 0 {
		t.Fatalf("turn/start %s: %v", raw, err)
	}
	if text := start.Params.Input[0].Text; !strings.HasPrefix(text, appMessageOpening+switchBlockOpening) || !strings.Contains(text, "joined late") {
		t.Fatalf("the fresh turn's text %q; want the opening block ahead of the message", text)
	}
}
