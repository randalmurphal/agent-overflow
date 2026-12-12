package app

// What the app runs when a provider turn ends, per kind of end: which frames
// reach the turn observers, how many receipt settlement passes run and what
// they settle, which turn ends retry an echo, and which drop a held read
// mark. Every frame goes through the session's own event handler, as
// production delivers it.

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
)

const claudeErrorResultLine = `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["request failed after retries"]}`

// claudeWireFrames is what the Claude parser emits for lines, read in order
// by one parser as a session's read loop does.
func claudeWireFrames(t *testing.T, threadID string, lines ...string) []provider.ProviderEvent {
	t.Helper()
	parser := claude.NewParser()
	var out []provider.ProviderEvent
	for _, line := range lines {
		events, err := parser.ParseLine(threadID, []byte(line))
		if err != nil {
			t.Fatalf("parse %s: %v", line, err)
		}
		out = append(out, events...)
	}
	return out
}

// codexTurnCompleted is what the Codex parser emits for app-server's
// turn/completed notification closing turnID with status.
func codexTurnCompleted(t *testing.T, threadID, turnID, status string) []provider.ProviderEvent {
	t.Helper()
	turnError := "null"
	if status == "failed" {
		turnError = `{"message":"the model failed"}`
	}
	params := fmt.Sprintf(`{"threadId":"codex-thread-1","turn":{"id":%q,"items":[],"status":%q,"error":%s}}`, turnID, status, turnError)
	events := codex.ClassifyNotification(threadID, "turn/completed", []byte(params))
	if len(events) == 0 {
		t.Fatalf("turn/completed %s classified to no frames", params)
	}
	return events
}

// sessionDeath is what a session's read loop emits when its process exits
// without the host closing it. Tests hand these statuses to the handler
// directly: they are inputs here, not a parser's output.
func sessionDeath() []provider.ProviderEvent {
	return []provider.ProviderEvent{
		{Kind: provider.EventSessionStatus, Content: "error"},
		{Kind: provider.EventSessionStatus, Content: "disconnected"},
	}
}

// turnEndKind is one way a provider turn or session ends, as the frames the
// provider emits for it. turnID is the open turn a Codex completion closes;
// Claude frames carry no turn id.
type turnEndKind struct {
	name     string
	provider provider.ProviderKind
	frames   func(t *testing.T, threadID, turnID string) []provider.ProviderEvent
}

func claudeTurnEnd(name string, lines ...string) turnEndKind {
	return turnEndKind{name: name, provider: provider.Claude, frames: func(t *testing.T, threadID, _ string) []provider.ProviderEvent {
		return claudeWireFrames(t, threadID, lines...)
	}}
}

func codexTurnEnd(name, status string) turnEndKind {
	return turnEndKind{name: name, provider: provider.Codex, frames: func(t *testing.T, threadID, turnID string) []provider.ProviderEvent {
		return codexTurnCompleted(t, threadID, turnID, status)
	}}
}

func sessionDeathEnd(name string, kind provider.ProviderKind) turnEndKind {
	return turnEndKind{name: name, provider: kind, frames: func(*testing.T, string, string) []provider.ProviderEvent { return sessionDeath() }}
}

var (
	claudeResultEnd      = claudeTurnEnd("claude result", mockClaudeResultLine)
	claudeErrorEnd       = claudeTurnEnd("claude error result", claudeErrorResultLine)
	claudeSoftCloseEnd   = claudeTurnEnd("claude soft close then result", softCloseLine, mockClaudeResultLine)
	claudeDeathEnd       = sessionDeathEnd("claude session death", provider.Claude)
	codexCompletedEnd    = codexTurnEnd("codex completed turn", "completed")
	codexFailedEnd       = codexTurnEnd("codex failed turn", "failed")
	codexInterruptedEnd  = codexTurnEnd("codex interrupted turn", "interrupted")
	codexDeathEnd        = sessionDeathEnd("codex session death", provider.Codex)
	sessionErrorStatus   = []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "error"}}
	sessionDisconnection = []provider.ProviderEvent{{Kind: provider.EventSessionStatus, Content: "disconnected"}}
)

// observedFrame is what a test compares of a frame a turn observer saw.
type observedFrame struct {
	kind    provider.EventKind
	turn    string
	content string
	// end is the turn end's meta type, and stop its wire stop reason.
	end  string
	stop string
}

func observe(evt provider.ProviderEvent) observedFrame {
	f := observedFrame{kind: evt.Kind, turn: evt.TurnID, content: evt.Content}
	if evt.TurnComplete != nil {
		f.end = fmt.Sprintf("%T", evt.TurnComplete)
	}
	if wire, ok := evt.TurnComplete.(*provider.WireTurnCompleteMeta); ok {
		f.stop = wire.StopReason
	}
	return f
}

const (
	wireEnd = "*provider.WireTurnCompleteMeta"
	softEnd = "*provider.SoftRoundCloseMeta"
)

// Every frame a current session emits for these ends reaches the turn
// observers exactly once and in order, and nothing else does: a Claude soft
// close and the result after it are two turn ends, a Codex failure is an
// error and then a turn end, a Codex interruption is one turn end, and a
// session death is its two status frames with no turn end, although triage
// closes the open turn with a truncated end of its own.
func TestTurnObserversSeeEachTurnEndFrameOnce(t *testing.T) {
	t.Parallel()
	const threadID = "thread-observed-ends"
	// openCodexTurn opens this turn.
	const codexTurn = "turn-" + threadID
	for _, tc := range []struct {
		kind turnEndKind
		want []observedFrame
		// truncated counts the ends triage writes for the open turn itself.
		truncated int
	}{
		// mockClaudeResultLine carries no stop_reason.
		{claudeResultEnd, []observedFrame{
			{kind: provider.EventTurnComplete, end: wireEnd},
		}, 0},
		{claudeErrorEnd, []observedFrame{
			{kind: provider.EventTurnComplete, end: wireEnd, stop: "error"},
		}, 0},
		{claudeSoftCloseEnd, []observedFrame{
			{kind: provider.EventTurnComplete, end: softEnd},
			{kind: provider.EventTurnComplete, end: wireEnd},
		}, 0},
		{claudeDeathEnd, []observedFrame{
			{kind: provider.EventSessionStatus, content: "error"},
			{kind: provider.EventSessionStatus, content: "disconnected"},
		}, 1},
		{codexCompletedEnd, []observedFrame{
			{kind: provider.EventTurnComplete, turn: codexTurn, end: wireEnd, stop: "end_turn"},
		}, 0},
		{codexFailedEnd, []observedFrame{
			{kind: provider.EventError, turn: codexTurn, content: "the model failed"},
			{kind: provider.EventTurnComplete, turn: codexTurn, end: wireEnd, stop: "error"},
		}, 0},
		{codexInterruptedEnd, []observedFrame{
			{kind: provider.EventTurnComplete, turn: codexTurn, end: wireEnd, stop: "interrupted"},
		}, 0},
		{codexDeathEnd, []observedFrame{
			{kind: provider.EventSessionStatus, content: "error"},
			{kind: provider.EventSessionStatus, content: "disconnected"},
		}, 1},
	} {
		t.Run(tc.kind.name, func(t *testing.T) {
			t.Parallel()
			app := newTestAppWithTriage(t)
			thread := testThread(threadID)
			thread.Provider = string(tc.kind.provider)
			if err := app.store.CreateThread(thread); err != nil {
				t.Fatal(err)
			}
			if tc.kind.provider == provider.Claude {
				openClaudeTurn(t, app, thread.ID)
			} else {
				openCodexTurn(t, app, thread.ID)
			}
			var mu sync.Mutex
			var seen []observedFrame
			truncated := 0
			app.triageRouter().SetEventHook(func(evt provider.ProviderEvent) {
				if _, ok := evt.TurnComplete.(*provider.TruncatedTurnCompleteMeta); ok {
					mu.Lock()
					truncated++
					mu.Unlock()
				}
			})
			t.Cleanup(app.subscribeGlobalTurnObserver(func(id string, evt provider.ProviderEvent) {
				if id != thread.ID {
					return
				}
				mu.Lock()
				seen = append(seen, observe(evt))
				mu.Unlock()
			}))

			handle := startedSessionEventHandler(app, thread.ID, "tok-observed", string(tc.kind.provider))
			for _, evt := range tc.kind.frames(t, thread.ID, codexTurn) {
				evt.ThreadID = thread.ID
				evt.Timestamp = time.Now()
				handle(evt)
			}
			waitProviderEvents(t, app, thread.ID)

			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(seen, tc.want) {
				t.Fatalf("turn observers saw %+v, want %+v", seen, tc.want)
			}
			if truncated != tc.truncated {
				t.Fatalf("triage wrote %d truncated ends, want %d", truncated, tc.truncated)
			}
		})
	}
}

// Each top-level turn end runs one receipt settlement pass on a thread with a
// running request, whatever its outcome, and the request it answered
// settles once with one wake to its caller. A soft close settles the request
// on its own, so the result after it finds nothing running and runs no pass.
// A Codex failure's error frame runs none. A session death runs no pass:
// its "error" runs nothing, and its "disconnected" settles the request
// through the session's end instead.
func TestEachTurnEndRunsOneReceiptSettlementPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind turnEndKind
		// passes is how many passes each frame of the end runs, in order.
		passes  []int32
		receipt string
	}{
		{claudeResultEnd, []int32{1}, store.ThreadReceiptFinished},
		{claudeErrorEnd, []int32{1}, store.ThreadReceiptErrored},
		{claudeSoftCloseEnd, []int32{1, 0}, store.ThreadReceiptFinished},
		{claudeDeathEnd, []int32{0, 0}, store.ThreadReceiptInterrupted},
		{codexCompletedEnd, []int32{1}, store.ThreadReceiptFinished},
		{codexFailedEnd, []int32{0, 1}, store.ThreadReceiptErrored},
		{codexInterruptedEnd, []int32{1}, store.ThreadReceiptInterrupted},
	} {
		t.Run(tc.kind.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			var threadID string
			var frame func(*testing.T, provider.ProviderEvent)
			var token string
			if tc.kind.provider == provider.Claude {
				callerMidTurn(t, f)
				h := newHeldRequestTarget(t, f)
				tokens, uuid := h.send(t, "check the changelog")
				threadID, frame, token = h.thread.ID, h.frame, tokens[0]
				if tc.kind.name == claudeDeathEnd.name {
					// The CLI read the request and holds it for a turn of
					// its own, which the death means it never opens: the
					// session's end, not a restore, settles it.
					h.turnComplete(t)
					h.lifecycle(t, uuid, provider.CommandStarted)
				} else {
					// Drained into the open turn, which answers it.
					h.lifecycle(t, uuid, provider.CommandStarted)
					h.echo(t, uuid, "check the changelog")
					h.text(t, "a-turn0", "The changelog lists the fix.")
				}
			} else {
				c := newCodexRequestTarget(t, f)
				steered, head := c.steer(t)
				// Echoed inside the open turn, which answers it.
				c.echo(t, head)
				token = steered
				threadID, frame = c.thread.ID, c.frame
				c.frame(t, provider.ProviderEvent{Kind: provider.EventTextDelta, TurnID: "codex-turn-0", ItemID: "codex-agent-1", Content: "The changelog lists the fix."})
			}
			f.app.threadRequestsWG.Wait()
			var passes atomic.Int32
			f.app.turnEndSettledForTest = func(id string) {
				if id == threadID {
					passes.Add(1)
				}
			}

			// newCodexRequestTarget opens codex-turn-0.
			var got []int32
			for _, evt := range tc.kind.frames(t, threadID, "codex-turn-0") {
				frame(t, evt)
				got = append(got, passes.Swap(0))
			}
			if !slices.Equal(got, tc.passes) {
				t.Fatalf("settlement passes per frame = %v, want %v", got, tc.passes)
			}
			if receipt := f.receipt(t, token); receipt.State != tc.receipt {
				t.Fatalf("receipt = %q, want %q", receipt.State, tc.receipt)
			}
			waitfor.Until(t, "the request's wake", func() bool { return f.request(t, token).DeliveredAt != 0 })
			f.app.threadRequestsWG.Wait()
			if wakes := f.wakes(t, token); len(wakes) != 1 || wakes[0].SendID != threadWakeSendID(token) {
				t.Fatalf("wakes = %+v, want exactly one", wakes)
			}
		})
	}
}

// An echo whose confirmation failed to write is written again by the
// thread's next top-level turn end, a soft close included, or by its
// session's end; a session's "error" status alone does not retry it.
func TestATurnEndRetriesAnEchoWhoseConfirmationFailed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		frames  func(t *testing.T, threadID string) []provider.ProviderEvent
		retried bool
	}{
		{"claude result", func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, mockClaudeResultLine)
		}, true},
		{"claude soft close", func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, softCloseLine)
		}, true},
		{"session disconnected", func(*testing.T, string) []provider.ProviderEvent { return sessionDisconnection }, true},
		{"session error status", func(*testing.T, string) []provider.ProviderEvent { return sessionErrorStatus }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAsyncQuestionFixture(t, "echo-retry", store.PlacementOwned)
			f.app.installThreadRequestObserver()
			sendID := f.answered(t)
			execOnStore(t, f.dbPath, `CREATE TRIGGER refuse_answer_confirm BEFORE UPDATE OF state ON async_questions
				WHEN NEW.state='delivered' BEGIN SELECT RAISE(ABORT, 'injected confirm failure'); END`)
			f.echoAnswerWithItsRowFailing(t)
			if !f.app.echoed(sendID) {
				t.Fatal("the failed confirmation was not kept")
			}
			execOnStore(t, f.dbPath, `DROP TRIGGER refuse_answer_confirm`)

			handle := startedSessionEventHandler(f.app, f.worker.ID, "tok", string(provider.Claude))
			for _, evt := range tc.frames(t, f.worker.ID) {
				evt.ThreadID = f.worker.ID
				evt.Timestamp = time.Now()
				handle(evt)
			}
			waitProviderEvents(t, f.app, f.worker.ID)
			f.app.threadRequestsWG.Wait()

			if kept := f.app.echoed(sendID); kept == tc.retried {
				t.Fatalf("echo still unwritten = %v, want retried = %v", kept, tc.retried)
			}
			if tc.retried {
				f.requireTakenIn(t, sendID, "delivered")
			}
		})
	}
}

// A read mark held for a turn that has not completed stays through the end
// of another turn and through a session's "error" status; the session's
// "disconnected" drops it, since nothing will complete that turn.
func TestASessionDisconnectDropsAHeldReadMark(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// otherTurnEnds opens turn 0 and ends it with frames.
		otherTurnEnds bool
		frames        func(t *testing.T, threadID string) []provider.ProviderEvent
		dropped       bool
	}{
		{"claude result of another turn", true, func(t *testing.T, threadID string) []provider.ProviderEvent {
			return claudeWireFrames(t, threadID, mockClaudeResultLine)
		}, false},
		{"session error status", false, func(*testing.T, string) []provider.ProviderEvent { return sessionErrorStatus }, false},
		{"session disconnected", false, func(*testing.T, string) []provider.ProviderEvent { return sessionDisconnection }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			thread, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
			if err != nil {
				t.Fatalf("create thread: %v", err)
			}
			if tc.otherTurnEnds {
				openClaudeTurn(t, f.app, thread.ID)
			}
			// The held mark is for turn 1, which never starts here.
			f.app.holdAnsweredRead(thread.ID, 1)
			handle := startedSessionEventHandler(f.app, thread.ID, "tok-read", string(provider.Claude))
			for _, evt := range tc.frames(t, thread.ID) {
				evt.ThreadID = thread.ID
				evt.Timestamp = time.Now()
				handle(evt)
			}
			waitProviderEvents(t, f.app, thread.ID)
			f.app.threadRequestsWG.Wait()
			if tc.otherTurnEnds {
				turn, found, err := f.app.store.GetTurnByThreadIndex(thread.ID, 0)
				if err != nil || !found || turn.CompletedAt == nil {
					t.Fatalf("turn 0 = %+v (found %v, err %v), want the result to have completed it", turn, found, err)
				}
			}
			if held := f.app.hasAnsweredReads(thread.ID); held == tc.dropped {
				t.Fatalf("read mark still held = %v, want dropped = %v", held, tc.dropped)
			}
		})
	}
}
