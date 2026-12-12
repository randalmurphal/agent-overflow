package acp

import (
	"encoding/json"
	"sync"
	"testing"

	"agent-overflow/internal/provider"
)

func lastTurnCompleteMeta(t *testing.T, events []provider.ProviderEvent) *provider.WireTurnCompleteMeta {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != provider.EventTurnComplete {
			continue
		}
		meta, ok := events[i].TurnComplete.(*provider.WireTurnCompleteMeta)
		if !ok || meta == nil {
			t.Fatalf("turn complete meta = %#v", events[i].TurnComplete)
		}
		return meta
	}
	t.Fatalf("no EventTurnComplete in %+v", events)
	return nil
}

// A prompt's end is an ordinary model end only for an end_turn stop with no
// error, on a prompt that is not /compact.
func TestACPPromptEndOrdinaryModelEnd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		resp    string
		compact bool
		want    bool
	}{
		{name: "end_turn", resp: `{"stopReason":"end_turn"}`, want: true},
		{name: "no stop reason", resp: `{}`, want: true},
		{name: "cancelled", resp: `{"stopReason":"cancelled"}`},
		{name: "max_tokens", resp: `{"stopReason":"max_tokens"}`},
		{name: "refusal", resp: `{"stopReason":"refusal"}`},
		{name: "compact", resp: `{"stopReason":"end_turn"}`, compact: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var events []provider.ProviderEvent
			s := newUnitSession(t, nil, &events, &mu)
			s.sessionID = "sess-1"
			s.turnOpen = true
			s.activeTurnID = "turn-1"
			s.inFlightPrompts = 1
			s.activeFinishers = 1
			var confirm *pendingPromptConfirm
			if tc.compact {
				confirm = &pendingPromptConfirm{isCompact: true}
			}

			s.finishPrompt(json.RawMessage(tc.resp), nil, 1, confirm)

			mu.Lock()
			defer mu.Unlock()
			if got := lastTurnCompleteMeta(t, events).OrdinaryModelEnd; got != tc.want {
				t.Fatalf("OrdinaryModelEnd = %v, want %v", got, tc.want)
			}
		})
	}
}

// A prompt the flavor reports failed out of band is not an ordinary end.
func TestACPPromptOverrideIsNotAnOrdinaryModelEnd(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	fl := &slowAfterPromptFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		override:      &PromptOutcomeOverride{ErrorMessage: "RESOURCE_EXHAUSTED"},
	}
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.inFlightPrompts = 1
	s.activeFinishers = 1

	s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 1, nil)

	mu.Lock()
	defer mu.Unlock()
	if lastTurnCompleteMeta(t, events).OrdinaryModelEnd {
		t.Fatal("a prompt the flavor reported failed read as an ordinary model end")
	}
}

// The end the adapter makes for a spontaneous wake is not a model end the
// provider reported.
func TestACPSpontaneousWakeEndIsNotAnOrdinaryModelEnd(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.sessionID = "sess-1"
	s.turnOpen = true
	s.spontaneousTurnOpen = true
	s.activeTurnID = "wake-1"

	s.handleUsageUpdate(1200, 100000)

	mu.Lock()
	defer mu.Unlock()
	if lastTurnCompleteMeta(t, events).OrdinaryModelEnd {
		t.Fatal("a spontaneous wake's end read as an ordinary model end")
	}
}
