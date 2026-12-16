package triage

import (
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

// A send that carries a session's opening stays in flight while the turn
// start that claimed it writes the turn row and before the turn is open,
// so a message placed in that gap does not carry the opening again. Once
// the turn ends without the send's confirmation, the opening is no
// longer in flight.
func TestTheOpeningIsInFlightWhileItsTurnStarts(t *testing.T) {
	router, st, _ := newTestRouter(t)
	createTestThread(t, st, "t1")
	router.RegisterPendingSendWithExpectation("t1", "user:2", 2, PendingSendExpectation{ProviderItemID: "p-2", OpensSession: 1})
	if !router.OpeningInFlight("t1", 1) {
		t.Fatal("a registered send's opening is not in flight")
	}

	held := holdTurnStart(t, router, turnStartEvent("t1", 0), false)
	if !router.OpeningInFlight("t1", 1) {
		t.Fatal("the opening is not in flight while the turn that claimed its send starts")
	}
	held.release()
	select {
	case err := <-held.handled:
		if err != nil {
			t.Fatalf("turn start: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("released turn start never returned")
	}
	if got := router.OpenTurnIndex("t1"); got != 2 {
		t.Fatalf("open turn %d, want the send's turn 2", got)
	}
	if !router.OpeningInFlight("t1", 1) {
		t.Fatal("the opening is not in flight in its open turn")
	}

	if err := router.Handle(provider.ProviderEvent{
		Kind: provider.EventTurnComplete, ThreadID: "t1",
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"},
		Timestamp:    time.Now(),
	}); err != nil {
		t.Fatalf("turn complete: %v", err)
	}
	if router.OpeningInFlight("t1", 1) {
		t.Fatal("the opening is in flight after its turn ended without the send's confirmation")
	}
}
