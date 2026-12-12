package codex

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

func turnCompletedMeta(t *testing.T, events []provider.ProviderEvent) *provider.WireTurnCompleteMeta {
	t.Helper()
	for _, evt := range events {
		if evt.Kind != provider.EventTurnComplete {
			continue
		}
		meta, ok := evt.TurnComplete.(*provider.WireTurnCompleteMeta)
		if !ok || meta == nil {
			t.Fatalf("turn complete meta = %#v", evt.TurnComplete)
		}
		return meta
	}
	t.Fatalf("no EventTurnComplete in %#v", events)
	return nil
}

// Only a completed turn with no error is an ordinary model end on the wire.
func TestTurnCompletedOrdinaryModelEnd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		params string
		want   bool
	}{
		{name: "completed", params: `{"turn":{"id":"t","status":"completed","error":null}}`, want: true},
		{name: "completed with an error", params: `{"turn":{"id":"t","status":"completed","error":{"message":"boom"}}}`},
		{name: "failed", params: `{"turn":{"id":"t","status":"failed","error":{"message":"boom"}}}`},
		{name: "interrupted", params: `{"turn":{"id":"t","status":"interrupted"}}`},
		{name: "unknown status", params: `{"turn":{"id":"t","status":"inProgress"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			meta := turnCompletedMeta(t, classifyTurnCompleted("ao-thread", json.RawMessage(tc.params), time.Now()))
			if meta.OrdinaryModelEnd != tc.want {
				t.Fatalf("OrdinaryModelEnd = %v, want %v", meta.OrdinaryModelEnd, tc.want)
			}
		})
	}
}

// The turn end after the session's own thread/compact/start is the
// compaction's and not an ordinary model end; the turn after it is again.
// A request that fails is owed no turn.
func TestCompactionTurnIsNotAnOrdinaryModelEnd(t *testing.T) {
	t.Parallel()
	s, fx := newCapturingSession(t, "codex-thread-compact")
	completed := func() bool {
		t.Helper()
		events := classifyTurnCompleted("ao-thread", json.RawMessage(`{"turn":{"id":"t","status":"completed"}}`), time.Now())
		for i := range events {
			s.updateNotificationState(&events[i])
		}
		return turnCompletedMeta(t, events).OrdinaryModelEnd
	}

	errCh := make(chan error, 1)
	go func() { errCh <- s.CompactThread(context.Background()) }()
	newPendingAnswerer(t, s).answer(t, `{}`)
	if err := <-errCh; err != nil {
		t.Fatalf("CompactThread: %v", err)
	}
	if completed() {
		t.Fatal("the compaction's turn end read as an ordinary model end")
	}
	if !completed() {
		t.Fatal("the turn after the compaction did not read as an ordinary model end")
	}

	go func() { errCh <- s.CompactThread(context.Background()) }()
	fx.respondError(fx.claimRequest(), -32603, "refused")
	if err := <-errCh; err == nil {
		t.Fatal("CompactThread succeeded against an error answer")
	}
	if !completed() {
		t.Fatal("a refused compaction left the next turn end marked as the compaction's")
	}
}

// A review's end is a sub-conversation's, not the thread's model turn.
func TestReviewTurnIsNotAnOrdinaryModelEnd(t *testing.T) {
	t.Parallel()
	var events []provider.ProviderEvent
	s := newReviewProjectionSession(&events)
	s.handleReviewSpecialNotification("item/started", json.RawMessage(`{
		"threadId":"codex-thread","turnId":"outer-turn",
		"item":{"type":"enteredReviewMode","id":"enter-1","review":"Review"}
	}`), nil)
	s.handleReviewSpecialNotification("turn/completed", json.RawMessage(`{
		"threadId":"codex-thread","turn":{"id":"outer-turn","status":"completed","items":[]}
	}`), nil)
	if turnCompletedMeta(t, events).OrdinaryModelEnd {
		t.Fatal("a review's turn end read as an ordinary model end")
	}
}
