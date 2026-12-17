package app

import (
	"errors"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
)

// A Claude soft close (the message's stop reason, before the result) ends
// the turn a plain request was read in: the request is answered there, and
// neither the result nor the session's end changes that answer.

// targetWire is the target's session: its parser and its event handler.
type targetWire struct {
	q      *queuedRequests
	parser *claude.Parser
	handle func(provider.ProviderEvent)
}

func (q *queuedRequests) wire() *targetWire {
	return &targetWire{q: q, parser: claude.NewParser(), handle: startedSessionEventHandler(q.f.app, q.target.ID, q.session, string(provider.Claude))}
}

func (w *targetWire) feed(t *testing.T, lines ...string) {
	t.Helper()
	feedClaudeWire(t, w.q.f.app, w.q.target.ID, w.parser, w.handle, lines...)
}

// echo is the CLI's replay of the request's message.
func (w *targetWire) echo(t *testing.T, r *queuedRequest) {
	t.Helper()
	w.feed(t, `{"type":"user","isReplay":true,"uuid":"`+r.echo+`","session_id":"sess-request","parent_tool_use_id":null,"message":{"role":"user","content":"`+r.row.Summary+`"}}`)
}

const requestAnswer = `{"type":"assistant","message":{"id":"msg-answer","role":"assistant","content":[{"type":"text","text":"The backfill touched 41,220 rows."}]},"parent_tool_use_id":null,"session_id":"sess-request"}`

// The soft close settles the request finished with the turn's last words.
// The result that follows is an error, which triage folds into the turn's
// row; the request keeps the answer it was given.
func TestAPlainRequestSettlesAtItsTurnsSoftClose(t *testing.T) {
	t.Parallel()
	q := newQueuedRequests(t)
	w := q.wire()
	r := q.queue(t, 1, 1)
	r.bind(t)
	w.echo(t, r)
	w.feed(t, requestAnswer)
	r.wantRunning(t, "before the soft close")

	w.feed(t, wireSoftClose)
	r.wantFinishedWith(t, "41,220 rows")

	w.feed(t, `{"type":"result","subtype":"success","is_error":true,"result":"API Error: 529 Overloaded.","session_id":"sess-request","usage":{"input_tokens":6,"output_tokens":34}}`)
	turn, found, err := q.f.app.store.GetTurnByThreadIndex(q.target.ID, 0)
	if err != nil || !found || turn.StopReason != "error" {
		t.Fatalf("turn 0 after the late error = (%+v, %v, %v), want the error folded in", turn, found, err)
	}
	r.wantFinishedWith(t, "41,220 rows")
}

// A session that dies after the soft close, before any pass settled the
// request, leaves the turn the soft close ended: the request settles
// finished from it, not as a session ended mid-turn. Triage alone handles
// the soft close here, so no turn-end pass reads it; the death is the read
// loop's error then disconnected, through the session's handler.
func TestARequestStillRunningAtADeathAfterASoftCloseSettlesFinished(t *testing.T) {
	t.Parallel()
	q := newQueuedRequests(t)
	w := q.wire()
	r := q.queue(t, 1, 1)
	r.bind(t)
	w.echo(t, r)
	w.feed(t, requestAnswer)
	q.handle(t, "soft close", provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: &provider.SoftRoundCloseMeta{StopReason: "end_turn"}})
	r.wantRunning(t, "before any pass read the soft close")

	provider.EmitTeardownStatusWithMeta(w.handle, q.target.ID, provider.MarshalProcessExitMeta(errors.New("exit status 1"), ""), false)
	waitProviderEvents(t, q.f.app, q.target.ID)
	q.f.app.threadRequestsWG.Wait()

	r.wantFinishedWith(t, "41,220 rows")
	if row := q.f.request(t, r.token); row.State != store.ThreadRequestFinished {
		t.Fatalf("request = %s, want finished", row.State)
	}
}

// In a posts session the soft close of a turn that has not posted is
// deferred, so the turn is still open when the session dies and the death
// truncates it. The request read in it settles interrupted by the session's
// end, where an ordinary session's settles finished from the soft-closed
// turn (TestARequestStillRunningAtADeathAfterASoftCloseSettlesFinished).
func TestARequestRunningAtADeathAfterADeferredSoftCloseSettlesWithTheDeath(t *testing.T) {
	t.Parallel()
	q := newQueuedRequestsIn(t, true)
	// The fixture marked the session active and admitted it; marking it
	// again, as startedSessionEventHandler does, would start a new record.
	w := &targetWire{q: q, parser: claude.NewParser(), handle: q.f.app.sessionEventHandler(q.target.ID, q.session, string(provider.Claude), "")}
	r := q.queue(t, 1, 1)
	r.bind(t)
	w.echo(t, r)
	w.feed(t, requestAnswer)
	q.handle(t, "soft close", provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: &provider.SoftRoundCloseMeta{StopReason: "end_turn"}})
	r.wantRunning(t, "after the deferred soft close")

	provider.EmitTeardownStatusWithMeta(w.handle, q.target.ID, provider.MarshalProcessExitMeta(errors.New("exit status 1"), ""), false)
	waitProviderEvents(t, q.f.app, q.target.ID)
	q.f.app.threadRequestsWG.Wait()

	turns, err := q.f.app.store.ListRecentTurns(q.target.ID, 1)
	if err != nil || len(turns) != 1 || turns[0].StopReason != "interrupted" {
		t.Fatalf("turns %+v (%v), want the death to truncate the open turn", turns, err)
	}
	receipt := q.f.receipt(t, r.token)
	row := q.f.request(t, r.token)
	if receipt.State != store.ThreadReceiptInterrupted || row.State != store.ThreadRequestInterrupted || row.Cause != threadtools.CauseSessionEndedMidTurn {
		t.Fatalf("receipt %s, request %s cause %q; want both interrupted mid-turn", receipt.State, row.State, row.Cause)
	}
}

// In a posts session the soft close of a turn that has not posted is
// deferred; a message queued during the turn is delivered in the
// continuation, the turn-end check reminds, and the post that follows
// answers the request the queued message bound, not with the turn's
// folded text.
func TestARemindedPostReachesItsRequester(t *testing.T) {
	t.Parallel()
	q := newQueuedRequestsIn(t, true)
	// The fixture marked the session active and admitted it; marking it
	// again, as startedSessionEventHandler does, would start a new record.
	w := &targetWire{q: q, parser: claude.NewParser(), handle: q.f.app.sessionEventHandler(q.target.ID, q.session, string(provider.Claude), "")}
	r := q.queue(t, 1, 1)
	r.bind(t)
	w.feed(t, requestAnswer, wireSoftClose)
	r.wantRunning(t, "after the deferred soft close")

	w.echo(t, r)
	// Drained into the running turn, the message is that turn's: the
	// request is bound to turn 0.
	r.wantRunningIn(t, "after its message was delivered in the continuation", 0)
	if !q.f.app.triageRouter().DecideTurnEnd(q.target.ID, q.session, nil, triage.NoPause) {
		t.Fatal("the turn-end check did not remind the turn that has not posted")
	}
	w.feed(t, `{"type":"assistant","message":{"id":"msg-post","role":"assistant","content":[{"type":"tool_use","id":"toolu_post","name":"mcp__ao-thread-tools__thread_post","input":{"text":"Backfill done."}}]},"parent_tool_use_id":null,"session_id":"sess-request"}`)
	result, err := q.f.app.triageRouter().PublishPost(t.Context(), q.target.ID, q.session, triage.Post{Caller: provider.ToolCaller{ToolUse: "toolu_post"}, Text: "Backfill done: 41,220 rows."})
	if err != nil || result.Refusal != triage.PostTaken {
		t.Fatalf("the continuation's post: %+v, %v", result, err)
	}
	if result.Row.TurnIndex != 0 {
		t.Fatalf("the post was written into turn %d, want turn 0, which the request is bound to", result.Row.TurnIndex)
	}
	w.feed(t, `{"type":"result","subtype":"success","is_error":false,"result":"","stop_reason":"end_turn","session_id":"sess-request","usage":{"input_tokens":6,"output_tokens":34}}`)
	r.wantFinishedWith(t, "Backfill done: 41,220 rows.")
	if receipt := q.f.receipt(t, r.token); strings.Contains(string(receipt.Answer), "The backfill touched") {
		t.Fatalf("answer %q carries the turn's folded text", receipt.Answer)
	}
}
