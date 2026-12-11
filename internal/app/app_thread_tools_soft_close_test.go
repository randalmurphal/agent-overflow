package app

import (
	"errors"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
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
