package app

import (
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// A Claude soft close (the message's stop reason, before the result) ends
// the turn a plain request was read in: the request is answered there, and
// neither the result nor the session's end changes that answer.

// endTurnWith is the target's turn ending with meta, handled by triage and
// then by the turn observers, as the provider event worker does.
func (q *queuedRequests) endTurnWith(t *testing.T, what string, meta provider.TurnCompleteMeta) {
	t.Helper()
	evt := provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: meta}
	q.handle(t, what, evt)
	evt.ThreadID, evt.SessionToken, evt.Timestamp = q.target.ID, q.session, time.Now()
	q.f.app.dispatchTurnObservers(q.target.ID, evt)
	q.f.app.threadRequestsWG.Wait()
}

// The soft close settles the request finished with the turn's last words.
// The result that follows is an error, which triage folds into the turn's
// row; the request keeps the answer it was given.
func TestAPlainRequestSettlesAtItsTurnsSoftClose(t *testing.T) {
	t.Parallel()
	q := newQueuedRequests(t)
	r := q.queue(t, 1, 1)
	r.bind(t)
	r.consumed(t)

	q.endTurnWith(t, "soft close", &provider.SoftRoundCloseMeta{StopReason: "end_turn"})
	r.wantFinishedWith(t, "turn zero's own last words")

	q.endTurnWith(t, "late error result", &provider.WireTurnCompleteMeta{StopReason: "error", ErrorMessage: "API Error: 529 Overloaded."})
	turn, found, err := q.f.app.store.GetTurnByThreadIndex(q.target.ID, 0)
	if err != nil || !found || turn.StopReason != "error" {
		t.Fatalf("turn 0 after the late error = (%+v, %v, %v), want the error folded in", turn, found, err)
	}
	r.wantFinishedWith(t, "turn zero's own last words")
}

// A session that dies after the soft close, before any pass settled the
// request, leaves the turn the soft close ended: the request settles
// finished from it, not as a session ended mid-turn.
func TestARequestStillRunningAtADeathAfterASoftCloseSettlesFinished(t *testing.T) {
	t.Parallel()
	q := newQueuedRequests(t)
	r := q.queue(t, 1, 1)
	r.bind(t)
	r.consumed(t)
	q.handle(t, "soft close", provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: &provider.SoftRoundCloseMeta{StopReason: "end_turn"}})
	r.wantRunning(t, "before any pass read the soft close")

	q.f.app.triageRouter().CleanupThread(q.target.ID)
	q.endSession(t, queuedTargetSession)

	r.wantFinishedWith(t, "turn zero's own last words")
	if row := q.f.request(t, r.token); row.State != store.ThreadRequestFinished {
		t.Fatalf("request = %s, want finished", row.State)
	}
}
