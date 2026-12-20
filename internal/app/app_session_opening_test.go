package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"

	"github.com/google/uuid"
)

// A session's opening is taken when its provider accepts a message that
// carried it (recordOpeningTaken); until then each message that opens a
// turn carries it, unless one that does is still in flight. These tests
// drive each way a message that carried the opening can end, through the
// provider paths that end it.

// claudeScript gives the fixture's thread a Claude whose n-th user message
// produces the n-th batch verbatim, and records what it is written in the
// fixture's log as it reads it. A batch without the replay line takes the
// message in as far as nothing shows.
func (f *switchFixture) claudeScript(t *testing.T, batches ...[]string) {
	t.Helper()
	inner := testutil.WriteMockClaudeScript(t, t.TempDir(), batches)
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "claude-script.sh"),
		"#!/bin/bash\nprintf '%s\\n' \"${CLAUDE_CODE_TASK_LIST_ID-}\" >> "+stringsx.ShellQuote(f.claudeLog+".tasks")+
			"\ntee -a "+stringsx.ShellQuote(f.claudeLog)+" | "+stringsx.ShellQuote(inner)+"\n")
	if _, err := f.app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set claude binary: %v", err)
	}
}

// openingTaken reports whether the store records the live session's
// opening as taken.
func openingTaken(t *testing.T, a *App, threadID string) bool {
	t.Helper()
	live, err := a.store.LiveSession(threadID)
	if err != nil {
		t.Fatal(err)
	}
	return live.Start().OpeningTaken
}

// opens reports whether text, as a provider was written it, starts with a
// switch's opening block.
func opens(text string) bool {
	return strings.HasPrefix(text, appMessageOpening+switchBlockOpening)
}

// hasUserRow reports whether the thread holds a user row whose text is
// summary.
func (f *switchFixture) hasUserRow(t *testing.T, summary string) bool {
	t.Helper()
	items, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == "user_text" && item.Summary == summary {
			return true
		}
	}
	return false
}

// sendNoWait sends text to the fixture's thread and returns once the send
// returns, whatever its turn does.
func (f *switchFixture) sendNoWait(t *testing.T, text string) {
	t.Helper()
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, text, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
}

// The block rides each message of the new session until its provider
// accepts one: a message whose turn ended with no echo of it leaves the
// next message carrying the same block, byte for byte; a message the
// provider echoed takes the opening even when its turn then fails, and
// the message after it carries none.
func TestTheBlockRidesUntilItsProviderAcceptsIt(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	failed := `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["the build broke"]}`
	f.claudeScript(t, []string{failed})
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	f.sendNoWait(t, "fails")
	waitfor.Until(t, "the provider to release its unconfirmed input", func() bool {
		draft, err := f.app.GetDraft(f.caller.ID)
		_, live := f.app.sessionManager().get(f.caller.ID)
		return !live && err == nil && draft.Content == "fails"
	})
	if openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("a message whose turn ended with no echo took the opening")
	}
	f.claudeScript(t,
		[]string{mockClaudeInitLine, testutil.MockReplayUserMessage(), failed},
		[]string{mockClaudeInitLine, testutil.MockReplayUserMessage(), mockClaudeResultLine},
	)
	f.send(t, "retries")
	if !openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("an echoed message whose turn failed did not take the opening")
	}
	f.send(t, "after")
	sent := f.claudeSent(t)
	if len(sent) != 4 {
		t.Fatalf("claude was written %q; want four messages", sent)
	}
	failedBlock, ok := strings.CutSuffix(sent[1], "fails")
	retriedBlock, ok2 := strings.CutSuffix(sent[2], "retries")
	if !ok || !ok2 || !opens(failedBlock) || failedBlock != retriedBlock {
		t.Fatalf("the unechoed message %q and the retry %q; want the same block ahead of each", sent[1], sent[2])
	}
	if sent[3] != "after" {
		t.Fatalf("the message after the opening was taken %q; want it as typed", sent[3])
	}
	// The next Claude session keeps a task list of its own, so the closed
	// session's tasks do not seed it.
	tasks, err := os.ReadFile(f.claudeLog + ".tasks")
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat(f.caller.ID+"-session-1\n", 2); string(tasks) != want {
		t.Fatalf("the next session's Claude task lists %q; want %q", tasks, want)
	}
}

// A crash ends a message that carried the opening wherever it was. After
// the restart, and boot recovery of the turn the crash left open, the next
// message carries the opening unless the provider had accepted the message
// before the crash: a write with no turn, and a turn its provider opened
// without echoing the message, took nothing.
func TestACrashLeavesTheOpeningToWhatTheProviderAccepted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		batch    []string
		accepted bool
	}{
		{"a write and no turn", nil, false},
		{"a turn that did not echo the message", []string{mockClaudeInitLine}, false},
		{"a turn that echoed the message", []string{mockClaudeInitLine, testutil.MockReplayUserMessage()}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSwitchFixture(t)
			f.send(t, "first")
			f.claudeScript(t, tc.batch)
			f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
			liveFirst := mustLiveSession(t, f.app.store, f.caller.ID).FirstTurn()
			const text = "before the crash"
			id := f.caller.ID
			if err := f.app.SaveDraft(context.Background(), id, text, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			opts := pageSendOptions(uuid.NewString())
			opts.ConsumeDraft.Content = text
			// A retried RPC must find the accepted send even before the echo.
			for range 2 {
				if _, err := f.app.SendMessageWithOptions(context.Background(), id, text, opts); err != nil {
					t.Fatal(err)
				}
			}
			waitfor.Until(t, "claude to be written the message", func() bool {
				sent := f.claudeSent(t)
				return len(sent) == 2 && opens(sent[1])
			})
			switch {
			case tc.accepted:
				waitfor.Until(t, "the echo to take the opening", func() bool { return openingTaken(t, f.app, f.caller.ID) })
			case tc.batch != nil:
				waitfor.Until(t, "the message's turn to open", func() bool {
					_, found, err := f.app.store.GetTurnByThreadIndex(f.caller.ID, liveFirst)
					return err == nil && found
				})
			}
			if !tc.accepted && openingTaken(t, f.app, f.caller.ID) {
				t.Fatal("a message its provider never echoed took the opening")
			}

			after := f.restart(t)
			settled, err := after.app.triageRouter().RecoverCrashedTurns()
			if err != nil {
				t.Fatal(err)
			}
			if want := len(tc.batch) > 0; (settled > 0) != want {
				t.Fatalf("boot recovery settled %d turns; want a turn settled = %v", settled, want)
			}
			after.app.restoreDurableFlushQueueAtBoot()
			after.app.restoreDurableFlushQueueAtBoot()
			draft, err := after.app.GetDraft(id)
			wantDraft := text
			if tc.accepted {
				wantDraft = ""
			}
			if err != nil || draft.UnconfirmedSend != !tc.accepted || draft.Content != wantDraft {
				t.Fatalf("accepted=%v, recovered draft=%+v, err=%v", tc.accepted, draft, err)
			}
			if f.hasUserRow(t, text) != tc.accepted {
				t.Fatalf("history disagrees with confirmation, accepted=%v", tc.accepted)
			}
			log := f.mockClaudeRecordingEchoes(t, "done")
			if _, err := after.app.SendMessageWithOptions(context.Background(), f.caller.ID, "after the restart", pageSendOptions(uuid.NewString())); err != nil {
				t.Fatal(err)
			}
			retry := awaitSent(t, log, func(text string) bool { return strings.HasSuffix(text, "after the restart") })
			if opens(retry) == tc.accepted {
				t.Fatalf("the message after the restart %q; want it to carry the opening = %v", retry, !tc.accepted)
			}
		})
	}
}

// A send whose session does not start records the failure,
// and no provider had it: the retry carries the opening.
func TestAFailedStartLeavesTheOpeningToTheRetry(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	f.app.setStartSessionFn(func(string) error { return errors.New("the provider would not start") })
	if _, err := f.app.SendMessageWithOptions(context.Background(), f.caller.ID, "on sonnet", pageSendOptions(uuid.NewString())); err == nil {
		t.Fatal("the send whose start failed was accepted")
	}
	f.app.setStartSessionFn(nil)
	if f.hasUserRow(t, "on sonnet") {
		t.Fatal("the failed send reached history")
	}
	f.send(t, "the retry")
	sent := f.claudeSent(t)
	if last := sent[len(sent)-1]; !opens(last) || !strings.HasSuffix(last, "the retry") {
		t.Fatalf("claude's last message %q; want the retry opened by the block", last)
	}
}

// A queued batch that carries the opening is the only record of it until
// its echo: its row lands with the echo. A second batch dispatched before
// that echo carries none, and the echo takes the opening.
func TestASecondBatchBeforeTheFirstEchoCarriesNoOpening(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	gate := filepath.Join(t.TempDir(), "release")
	f.claudeScript(t,
		[]string{testutil.MockWaitForFile(gate), mockClaudeInitLine, testutil.MockReplayUserMessage(), mockClaudeResultLine},
		[]string{mockClaudeInitLine, testutil.MockReplayUserMessage(), mockClaudeResultLine},
	)
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	dispatchThroughWorker(t, f.app, f.caller.ID, []triage.QueuedFlushItem{{ID: "queue:a", Message: "batch a"}})
	dispatchThroughWorker(t, f.app, f.caller.ID, []triage.QueuedFlushItem{{ID: "queue:b", Message: "batch b"}})
	flushed := f.app.triageRouter().LiveStateSnapshotForThread(f.caller.ID).FlushedItems
	if len(flushed) != 2 {
		t.Fatalf("pending flushed items %+v; want both batches", flushed)
	}
	for i, want := range []bool{true, false} {
		meta, err := usermessage.FromItem(store.Item{Kind: "user_text", Meta: flushed[i].UserMeta})
		if err != nil {
			t.Fatal(err)
		}
		if got := meta.HandOffBlock != "" && meta.OpensSession != 0; got != want {
			t.Fatalf("batch %d carries the opening = %v (%+v); want %v", i, got, meta, want)
		}
	}
	if openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("the opening was taken before any echo")
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "both batches to be answered", func() bool {
		return openingTaken(t, f.app, f.caller.ID) && len(f.claudeSent(t)) == 3 &&
			!f.app.triageRouter().HasPendingSendForThread(f.caller.ID)
	})
	sent := f.claudeSent(t)
	if !opens(sent[1]) || !strings.HasSuffix(sent[1], "batch a") || sent[2] != "batch b" {
		t.Fatalf("claude was written %q; want the first batch opened by the block, the second as typed", sent)
	}
}

// writeOpeningAgy is an ACP agy that records each line it reads to logPath.
// A prompt holding "please hang" waits for a session/cancel, which ends it
// cancelled; one holding "please reject" waits for the next prompt, which
// fails it with an error before that prompt replies; every other prompt
// replies and ends its turn.
func writeOpeningAgy(t *testing.T, logPath string) string {
	t.Helper()
	script := `#!/bin/bash
n=0
held=""
reject=""
while IFS= read -r line; do
  printf '%s\n' "$line" >> ` + stringsx.ShellQuote(logPath) + `
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"session/cancel"'; then
    for h in $held; do printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$h"; done
    held=""
    continue
  fi
  id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
  if [ -z "$id" ]; then continue; fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"antigravity-mock","version":"1.5.13"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{},"resume":{},"close":{}}}}}\n' "$id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"'; then
    n=$((n+1))
    printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"agy-opening-%s","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"gemini-3.1-pro-high","options":[{"value":"gemini-3.1-pro-high","name":"Gemini 3.1 Pro (High)"}]}],"modes":{"currentModeId":"auto","availableModes":[{"id":"ask","name":"Ask"},{"id":"auto","name":"Auto"},{"id":"plan","name":"Plan"}]}}}\n' "$id" "$n"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please hang'; then
    held="$held $id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please reject'; then
    reject="$id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"'; then
    sid=$(/bin/echo "$line" | /usr/bin/grep -o '"sessionId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    if [ -n "$reject" ]; then
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"the prompt was refused"}}\n' "$reject"
      reject=""
    fi
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Reply"}}}}\n' "$sid"
    printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
  else
    printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
  fi
done
`
	return mockexec.Write(t, filepath.Join(t.TempDir(), "agy-opening.sh"), script)
}

// acpPrompts is the text of each session/prompt logPath records, in order.
func acpPrompts(t *testing.T, logPath string) []string {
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
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &request) != nil || request.Method != "session/prompt" {
			continue
		}
		var text []string
		for _, block := range request.Params.Prompt {
			text = append(text, block.Text)
		}
		out = append(out, strings.Join(text, "\n"))
	}
	return out
}

// switchToOpeningAgy switches the fixture's thread to agy on
// writeOpeningAgy, and returns the log of what agy reads.
func (f *switchFixture) switchToOpeningAgy(t *testing.T) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "agy.log")
	if _, err := f.app.settings.Update(map[string]any{"agyBinaryPath": writeOpeningAgy(t, log)}); err != nil {
		t.Fatal(err)
	}
	f.switchTo(t, string(provider.Agy), "gemini-3.1-pro-high")
	return log
}

// agy refuses the prompt that carried the opening after a follower
// reached its turn: nothing accepted the opening, the follower carried
// none, and the next message carries it.
func TestAnAgyPromptRefusedAfterAFollowerLeavesTheOpening(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	log := f.switchToOpeningAgy(t)
	f.sendNoWait(t, "please reject")
	waitfor.Until(t, "agy to be written the prompt", func() bool { return len(acpPrompts(t, log)) == 1 })
	dispatchThroughWorker(t, f.app, f.caller.ID, []triage.QueuedFlushItem{{ID: "queue:follow", Message: "a follower"}})
	waitfor.Until(t, "the thread to settle", func() bool {
		return len(acpPrompts(t, log)) == 2 &&
			threadToolsLiveState(f.app.triageRouter().LiveStateSnapshotForThread(f.caller.ID)) == threadtools.LiveState{}
	})
	if openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("a refused prompt took the opening")
	}
	f.send(t, "after the refusal")
	prompts := acpPrompts(t, log)
	if len(prompts) != 3 || !opens(prompts[0]) || opens(prompts[1]) || !strings.HasSuffix(prompts[1], "a follower") ||
		!opens(prompts[2]) || !strings.HasSuffix(prompts[2], "after the refusal") {
		t.Fatalf("agy was prompted %q; want the refused opening, the follower as typed, then the opening again", prompts)
	}
	if !openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("the accepted message after the refusal did not take the opening")
	}
}

// An interrupt before agy's first update for the prompt that carried the
// opening ends it with nothing accepted: the next message carries it.
func TestAnInterruptBeforeTheFirstACPUpdateLeavesTheOpening(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	log := f.switchToOpeningAgy(t)
	f.sendNoWait(t, "please hang")
	waitfor.Until(t, "agy to be written the prompt", func() bool { return len(acpPrompts(t, log)) == 1 })
	if err := f.app.InterruptTurn(f.caller.ID, nil); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the interrupted prompt to settle", func() bool {
		return !f.app.triageRouter().HasPendingSendForThread(f.caller.ID) &&
			f.app.triageRouter().LiveStateSnapshotForThread(f.caller.ID).ActiveTurn == nil
	})
	if openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("an interrupted prompt agy never updated took the opening")
	}
	f.send(t, "after the interrupt")
	prompts := acpPrompts(t, log)
	if len(prompts) != 2 || !opens(prompts[1]) || !strings.HasSuffix(prompts[1], "after the interrupt") {
		t.Fatalf("agy was prompted %q; want the message after the interrupt opened by the block", prompts)
	}
}

// writeOpeningCodex is a Codex app-server that records each request line
// to logPath. Its first turn/start starts the turn and echoes the message,
// which accepts it, and holds the turn open; a turn/steer is refused as
// steering no turn; a later turn/start runs to its end.
func writeOpeningCodex(t *testing.T, logPath string) string {
	t.Helper()
	return writeSwitchCodexAnswering(t, logPath, `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/steer"'; then
    printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"NoActiveTurn"}}\n' "$id"
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/start"' && [ "$turn" = 0 ]; then
    turn=1
    client=$(printf '%s' "$line" | sed -n 's/.*"clientUserMessageId":"\([^"]*\)".*/\1/p')
    printf '{"jsonrpc":"2.0","id":%s,"result":{"turn":{"id":"turn-1"}}}\n' "$id"
    printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"%s","turn":{"id":"turn-1"}}}\n' "$thread"
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-1","item":{"id":"user-1","type":"userMessage","clientId":"%s","content":[{"type":"text","text":"echo"}]}}}\n' "$thread" "$client"
    continue
  fi
`)
}

// Codex accepted the message that carried the opening; a follower whose
// steer Codex refuses goes as a fresh turn/start, which carries none.
func TestACodexSteerRefusedAfterTheOpeningWasTakenCarriesNone(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	log := filepath.Join(t.TempDir(), "codex-opening.log")
	if _, err := f.app.settings.Update(map[string]any{"codexBinaryPath": writeOpeningCodex(t, log)}); err != nil {
		t.Fatal(err)
	}
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	f.sendNoWait(t, "on codex")
	waitfor.Until(t, "the echo to take the opening", func() bool { return openingTaken(t, f.app, f.caller.ID) })
	dispatchThroughWorker(t, f.app, f.caller.ID, []triage.QueuedFlushItem{{ID: "queue:follow", Message: "a follower"}})
	waitfor.Until(t, "the follower's fresh turn", func() bool { return len(codexTurnInputs(t, log)) == 2 })
	inputs := codexTurnInputs(t, log)
	if !opens(inputs[0]) || inputs[1] != "a follower" {
		t.Fatalf("codex turn/start inputs %q; want the opening, then the follower as typed", inputs)
	}
	if methods := codexMethods(t, log); methods["turn/steer"] != 1 {
		t.Fatalf("codex was sent %v; want the follower steered once first", methods)
	}
}

// TestTheOpeningDecisionsStatementCounts counts the statements a send runs
// to place its turn and decide its opening (nextSendTurnIndex, then
// sessionOpeningBlock), the counts docs/specs/thread-sessions.md states:
// a thread that never switched and a switched thread whose opening is
// taken run the same statements, the turn read alone; a switched thread
// whose opening is not taken reads the switch's boundary row to build it.
func TestTheOpeningDecisionsStatementCounts(t *testing.T) {
	t.Parallel()
	a := newTestAppWithStore(t)
	a.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: a.store, Emit: func(eventchan.Event) {}}))
	statements := func() uint64 {
		stats := a.store.PoolStats()
		return stats.Reader.StatementHits + stats.Reader.StatementMisses + stats.Writer.StatementHits + stats.Writer.StatementMisses
	}
	decide := func(threadID string) (uint64, string) {
		t.Helper()
		before := statements()
		_, start, err := a.nextSendTurnIndex(threadID)
		if err != nil {
			t.Fatal(err)
		}
		opening, err := a.sessionOpeningBlock(threadID, start)
		if err != nil {
			t.Fatal(err)
		}
		return statements() - before, opening.Block
	}
	thread := func(id string) store.Thread {
		t.Helper()
		thread := testThread(id)
		thread.WorkspacePath = ""
		if err := a.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UnixMilli()
		if err := a.store.InsertTurn(store.Turn{TurnID: id + ":0", ThreadID: id, TurnIndex: 0, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := a.store.UpdateTurnCompleted(id+":0", now, "end_turn", "", "", ""); err != nil {
			t.Fatal(err)
		}
		insertUserItem(t, a.store, id, id+":user:0", 0, "hi")
		return thread
	}
	thread("plain")
	switched := thread("switched")
	if _, _, _, err := a.store.StartNextSession(mustLiveSession(t, a.store, switched.ID),
		store.ThreadModelSettings{Provider: string(provider.Codex), Model: "gpt-5.5"},
		store.SessionBoundary{ItemID: "switched-session-1", Facts: func([]string) (json.RawMessage, error) { return []byte(`{}`), nil }}); err != nil {
		t.Fatal(err)
	}

	never, block := decide("plain")
	if block != "" {
		t.Fatalf("a thread that never switched carries %q", block)
	}
	untaken, block := decide(switched.ID)
	if block == "" {
		t.Fatal("a switched thread whose opening is not taken carries none")
	}
	if _, err := a.store.MarkSessionOpeningTaken(switched.ID, 2, 2); err != nil {
		t.Fatal(err)
	}
	taken, block := decide(switched.ID)
	if block != "" {
		t.Fatalf("a switched thread whose opening is taken carries %q", block)
	}
	if never != 3 || taken != never || untaken != 11 {
		t.Fatalf("statements: never switched %d, switched and taken %d, switched and not taken %d; want 3, 3, 11 as the spec states", never, taken, untaken)
	}
}

// A switch carries the one-time facts of the switch before it only while
// that opening is untaken (untakenOpening): once a message took it, the
// next switch lists none of them.
func TestASwitchAfterATakenOpeningCarriesNoneOfItsFacts(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	if err := f.app.store.SetThreadLiveTodo(f.caller.ID, store.ThreadLiveTodo{Steps: []store.ThreadLiveTodoStep{
		{Step: "wire the parser", Status: "in_progress"},
	}}); err != nil {
		t.Fatal(err)
	}
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	if facts, found := switchFacts(t, f.app, f.caller.ID); !found || len(facts.OpenTasks) != 1 {
		t.Fatalf("the first switch's facts %+v; want its open task", facts)
	}
	f.send(t, "takes the opening")
	if !openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("the echoed message did not take the opening")
	}
	f.switchTo(t, string(provider.Codex), "gpt-5.4")
	if facts, found := switchFacts(t, f.app, f.caller.ID); !found || len(facts.OpenTasks) != 0 {
		t.Fatalf("the second switch's facts %+v; want none of the first's, whose opening was taken", facts)
	}
}

// A tail fork whose native capture finds no transcript leaf starts a
// fresh Claude session. That session has not taken the opening, even when
// the source recorded it taken before the fork's rows were written: the
// fork's first message carries the block.
func TestATailForkThatStartsFreshHasNotTakenTheOpening(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.send(t, "first")
	gate := filepath.Join(t.TempDir(), "release")
	t.Cleanup(func() {
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Error(err)
		}
	})
	f.claudeScript(t, []string{mockClaudeInitLine, testutil.MockReplayUserMessage(), testutil.MockWaitForFile(gate), mockClaudeResultLine})
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	f.sendNoWait(t, "opens")
	waitfor.Until(t, "the opening to be taken", func() bool { return openingTaken(t, f.app, f.caller.ID) })
	fork, err := f.app.ForkThread(context.Background(), f.caller.ID, nil)
	if err != nil {
		t.Fatalf("tail fork: %v", err)
	}
	if fork.SessionRef != "" || fork.PendingForkRef != "" {
		t.Fatalf("the tail fork resumes (%q, %q); want a fresh session", fork.SessionRef, fork.PendingForkRef)
	}
	if openingTaken(t, f.app, fork.ID) {
		t.Fatal("a fork that starts a fresh session has the opening taken")
	}
	if !openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("the fork cleared its source's opening")
	}
}
