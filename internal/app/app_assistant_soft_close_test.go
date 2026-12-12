package app

import (
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// A Claude soft close (the parent message's stop reason, before the CLI
// turn's result) ends the turn on a standing assistant's current thread as
// it does on any thread: the turns row closes and the round is announced at
// the soft close, and the result only folds its late payload into the
// settled row.

// feedClaudeWire parses each line as the session's read loop does, hands
// its events to handle, the session's event handler, and waits after each
// line until the thread's event worker handled them and the request passes
// they started have run.
func feedClaudeWire(t *testing.T, a *App, threadID string, parser *claude.Parser, handle func(provider.ProviderEvent), lines ...string) {
	t.Helper()
	for _, line := range lines {
		events, err := parser.ParseLine(threadID, []byte(line))
		if err != nil {
			t.Fatalf("parse %s: %v", line, err)
		}
		for _, evt := range events {
			handle(evt)
		}
		waitProviderEvents(t, a, threadID)
		a.threadRequestsWG.Wait()
	}
}

const (
	wireAnswerStart = `{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_answer","role":"assistant","content":[]}},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireAnswerBlock = `{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireAnswerDelta = `{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"The backfill touched 41,220 rows."}},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireAnswerStop  = `{"type":"stream_event","event":{"type":"content_block_stop","index":0},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireAnswer      = `{"type":"assistant","message":{"id":"msg_answer","role":"assistant","content":[{"type":"text","text":"The backfill touched 41,220 rows."}]},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireSoftClose   = `{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":14}},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireResult      = `{"type":"result","subtype":"success","is_error":false,"num_turns":2,"result":"The backfill touched 41,220 rows.","stop_reason":"end_turn","session_id":"sess-soft","total_cost_usd":0.0125,"usage":{"input_tokens":6,"output_tokens":34}}`

	wireToolCall     = `{"type":"assistant","message":{"id":"msg_tool","role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"make check"}}]},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireToolUseClose = `{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":9}},"parent_tool_use_id":null,"session_id":"sess-soft"}`
	wireToolResult   = `{"type":"user","message":{"role":"user","content":[{"tool_use_id":"call-1","type":"tool_result","content":"ok","is_error":false}]},"parent_tool_use_id":null,"session_id":"sess-soft"}`
)

// A soft close settles the turn the person's message opened, on an
// ordinary thread and on a standing assistant's current thread alike: the
// row closes end_turn with the message's id and the round is announced
// once. The answer the thread shows, settled when its block ended, stays
// complete. The result then folds its usage into that row and changes
// nothing else.
func TestASoftCloseSettlesTheTurnOnAnAssistantsThreadAsOnAnyThread(t *testing.T) {
	t.Parallel()
	answer := []string{wireAnswerStart, wireAnswerBlock, wireAnswerDelta, wireAnswerStop, wireAnswer}
	for _, turn := range []struct {
		name   string
		frames []string
		tool   string
	}{
		{name: "text only", frames: answer},
		{name: "a tool call", frames: append([]string{wireToolCall, wireToolUseClose, wireToolResult}, answer...), tool: "call-1"},
	} {
		for _, assistant := range []bool{false, true} {
			name := turn.name + " on an ordinary thread"
			if assistant {
				name = turn.name + " on an assistant's thread"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				// The production router, whose emits reach the recorder where
				// they reach a client's bus.
				a := newTestAppWithStore(t)
				rec := &emitRecorder{}
				a.setTestEmitHook(rec.capture)
				a.setTriageRouter(triage.NewRouter(a.triageRouterConfig(a.store)))
				thread := testThread("soft-close")
				thread.Provider = string(provider.Claude)
				thread.Model = "claude-opus-4-7"
				thread.WorkspacePath = t.TempDir()
				if err := a.store.CreateThread(thread); err != nil {
					t.Fatalf("CreateThread: %v", err)
				}
				if assistant {
					testAssistant(t, a, thread.ID)
				}
				handle := startedSessionEventHandler(a, thread.ID, "soft-tok", string(provider.Claude))
				parser := claude.NewParser()

				// The person's message, as the send registers it for the
				// init that opens its turn.
				if _, err := a.store.UpsertItem(store.Item{
					ID: "user:0", ThreadID: thread.ID, Kind: "user_text", Role: "user", Status: "completed", Summary: "how many rows?",
				}, nil); err != nil {
					t.Fatalf("UpsertItem: %v", err)
				}
				a.triageRouter().RegisterPendingSendWithExpectation(thread.ID, "user:0", 0, triage.PendingSendExpectation{})
				feedClaudeWire(t, a, thread.ID, parser, handle, mockClaudeInitLine)
				rec.reset()
				feedClaudeWire(t, a, thread.ID, parser, handle, turn.frames...)

				// Before the soft close: a client was sent the answer's
				// text, and the turn is open with no round completed. The
				// text block's stop started a tracked settle that persists
				// the row's completed status and emits its patch; it may
				// still be running here, so the status is not checked.
				wantClientAnswer(t, rec, thread.ID, "")
				if open := turnZero(t, a, thread.ID); open.CompletedAt != nil {
					t.Fatalf("turn 0 before the soft close = %+v, want it open", open)
				}
				if n := turnCompletions(rec); n != 0 {
					t.Fatalf("turn_completed emissions before the soft close = %d, want 0", n)
				}

				feedClaudeWire(t, a, thread.ID, parser, handle, wireSoftClose)
				soft := turnZero(t, a, thread.ID)
				if soft.CompletedAt == nil || soft.StopReason != "end_turn" || soft.AssistantMessageID != "msg_answer" || soft.TokenUsageJSON != "" {
					t.Fatalf("turn 0 at the soft close = completed_at %v stop %q amid %q usage %q, want settled end_turn msg_answer with no usage",
						soft.CompletedAt, soft.StopReason, soft.AssistantMessageID, soft.TokenUsageJSON)
				}
				wantSettledAnswer(t, a, thread.ID, turn.tool)
				if n := turnCompletions(rec); n != 1 {
					t.Fatalf("turn_completed emissions at the soft close = %d, want 1", n)
				}
				// The block stop's settle emits the completed patch; the
				// soft close does not emit it. The soft close joins that
				// settle if it is still running (settleTurnStreaming waits
				// out the thread's settles in flight), so the patch has
				// been sent by the time the handler returns.
				wantClientAnswer(t, rec, thread.ID, "completed")

				feedClaudeWire(t, a, thread.ID, parser, handle, wireResult)
				settled := turnZero(t, a, thread.ID)
				if settled.TokenUsageJSON == "" {
					t.Fatal("the result folded no usage into turn 0")
				}
				if settled.CompletedAt == nil || *settled.CompletedAt != *soft.CompletedAt || settled.StopReason != "end_turn" || settled.AssistantMessageID != "msg_answer" {
					t.Fatalf("turn 0 after the result = %+v, want the soft close's completed_at %d, end_turn and msg_answer", settled, *soft.CompletedAt)
				}
				wantSettledAnswer(t, a, thread.ID, turn.tool)
				if n := turnCompletions(rec); n != 1 {
					t.Fatalf("turn_completed emissions after the result = %d, want only the soft close's", n)
				}
			})
		}
	}
}

func turnZero(t *testing.T, a *App, threadID string) store.Turn {
	t.Helper()
	turn, found, err := a.store.GetTurnByThreadIndex(threadID, 0)
	if err != nil || !found {
		t.Fatalf("turn 0: found=%v err=%v", found, err)
	}
	return turn
}

// wantSettledAnswer checks that turn 0 shows one completed answer and,
// when tool names one, that tool's completed row.
func wantSettledAnswer(t *testing.T, a *App, threadID, tool string) {
	t.Helper()
	texts, err := a.store.ListTurnItemsOfKind(threadID, 0, "assistant_text")
	if err != nil {
		t.Fatalf("ListTurnItemsOfKind: %v", err)
	}
	if len(texts) != 1 || texts[0].Status != "completed" || texts[0].Summary != "The backfill touched 41,220 rows." {
		t.Fatalf("turn 0 answer rows = %+v, want one completed with the answer", texts)
	}
	if tool == "" {
		return
	}
	if row, found, err := a.store.GetThreadItem(threadID, tool); err != nil || !found || row.Status != "completed" {
		t.Fatalf("tool %s = (%+v, %v, %v), want completed", tool, row, found, err)
	}
}

// wantClientAnswer folds the item frames a top-level client applies into
// turn 0's answer row, as a client does (an upsert, then text deltas and
// patches of that row, all outside any agent's scope), and checks the row
// it holds carries the answer and, unless status is empty, that status.
func wantClientAnswer(t *testing.T, rec *emitRecorder, threadID, status string) {
	t.Helper()
	var id, held, text string
	for _, c := range rec.snapshot() {
		evt, ok := c.Data.(triage.ItemStreamEvent)
		if c.Channel != string(eventchan.ProviderItemEvent) || !ok || evt.ThreadID != threadID || evt.EventScopeRootID() != "" {
			continue
		}
		switch {
		case evt.Action == "upsert" && evt.Item != nil && evt.Item.Kind == "assistant_text":
			id, held = evt.Item.ID, evt.Item.Status
			// A streaming row is pushed with its text blanked for the
			// deltas to fill; a settled one carries it.
			if evt.Item.Summary != "" || held != "streaming" {
				text = evt.Item.Summary
			}
		case id == "" || evt.ItemID != id:
		case evt.Action == "patch" && evt.Patch != nil:
			if evt.Patch.Status != nil {
				held = *evt.Patch.Status
			}
			if evt.Patch.Summary != nil {
				text = *evt.Patch.Summary
			}
		case evt.Action == "delta":
			text += evt.Delta
		}
	}
	if id == "" || text != "The backfill touched 41,220 rows." || (status != "" && held != status) {
		t.Fatalf("the answer a client holds = %q %s %q, want the answer, status %q", id, held, text, status)
	}
}

func turnCompletions(rec *emitRecorder) int {
	n := 0
	for _, c := range rec.snapshot() {
		if c.Channel == "provider:turn_completed" {
			n++
		}
	}
	return n
}
