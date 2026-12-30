package notify

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func marshalSend(t *testing.T, s Send) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal send: %v", err)
	}
	return b
}

func TestStreamCursorLiveBeforeReplayAndReplayFolding(t *testing.T) {
	c := NewStreamCursor(true)
	if seq := c.BeginConnection("launch-1", 10); seq != 10 {
		t.Fatalf("initial seq = %d, want 10", seq)
	}
	if _, err := c.EndReplay(); err != nil {
		t.Fatalf("initial EndReplay: %v", err)
	}

	// Reconnect on same launch: replay from 10.
	if seq := c.BeginConnection("launch-1", 14); seq != 10 {
		t.Fatalf("reconnect seq = %d, want 10", seq)
	}
	// Live frame 12 arrives BEFORE replayed 11 (retracting thread:1 after alert 11).
	_, _ = c.Push(StreamEvent{Seq: 12, Data: marshalSend(t, Send{ID: "thread:1", Kind: KindTurnComplete, Retract: true})})
	_, _ = c.Push(StreamEvent{Seq: 11, Data: marshalSend(t, Send{ID: "thread:1", Kind: KindTurnComplete, Title: "T1", Target: Target{Kind: TargetNone}})})
	// Another alert 13 stays live and must be silenced because it was replayed.
	_, _ = c.Push(StreamEvent{Seq: 13, Data: marshalSend(t, Send{ID: "thread:2", Kind: KindTurnComplete, Title: "T2", Target: Target{Kind: TargetNone}})})

	got, err := c.EndReplay()
	if err != nil {
		t.Fatalf("EndReplay: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("folded replay = %+v, want 2 actions (retract thread:1 + silent thread:2)", got)
	}
	if !got[0].Retract || got[0].ID != "thread:1" {
		t.Fatalf("got[0] = %+v, want retract thread:1", got[0])
	}
	if got[1].Retract || got[1].ID != "thread:2" || !got[1].Silent {
		t.Fatalf("got[1] = %+v, want silent presentation thread:2", got[1])
	}
	if c.LastSeq() != 13 {
		t.Fatalf("LastSeq = %d, want 13", c.LastSeq())
	}

	// Peer restarts with new LaunchID: must reset to 0 so post-restart seq 1 is not skipped!
	if seq := c.BeginConnection("launch-2", 3); seq != 0 {
		t.Fatalf("restart seq = %d, want 0", seq)
	}
}

func TestStreamCursorHandlesGapHeadTiesPiggybackDataAndLiveGapReconnect(t *testing.T) {
	c := NewStreamCursor(false)
	c.BeginConnection("launch-1", 4)
	_, _ = c.EndReplay()

	// Reconnect: live frame 20 arrives BEFORE standalone control gap 20.
	c.BeginConnection("launch-1", 20)
	_, _ = c.Push(StreamEvent{Seq: 20, Data: marshalSend(t, Send{ID: "thread:live20", Kind: KindTurnComplete, Title: "Live 20", Target: Target{Kind: TargetNone}})})
	_, _ = c.Push(StreamEvent{Seq: 20, Gap: true})
	got, err := c.EndReplay()
	if err != nil {
		t.Fatalf("EndReplay tie: %v", err)
	}
	if len(got) != 1 || got[0].ID != "thread:live20" || c.LastSeq() != 20 {
		t.Fatalf("tie result = %+v, lastSeq=%d", got, c.LastSeq())
	}

	// Live gap must trigger ErrStreamReconnect so caller reconnects and replays.
	if _, err := c.Push(StreamEvent{Seq: 25, Gap: true}); !errors.Is(err, ErrStreamReconnect) {
		t.Fatalf("live gap err = %v, want ErrStreamReconnect", err)
	}

	// Reconnect with piggyback data-bearing gap at 25: must deliver its own data.
	c.BeginConnection("launch-1", 25)
	_, _ = c.Push(StreamEvent{Seq: 25, Gap: true, Data: marshalSend(t, Send{ID: "thread:piggy", Kind: KindTurnComplete, Title: "Piggy", Target: Target{Kind: TargetNone}})})
	got, err = c.EndReplay()
	if err != nil {
		t.Fatalf("EndReplay piggyback: %v", err)
	}
	if len(got) != 1 || got[0].ID != "thread:piggy" || c.LastSeq() != 25 {
		t.Fatalf("piggyback result = %+v, lastSeq=%d", got, c.LastSeq())
	}
}

func TestScopedIDBoundsLongIDsDeterministically(t *testing.T) {
	backendID := "11111111-1111-4111-8111-111111111111"
	short := ScopedID(backendID, "thread:abc")
	if short != backendID+"|thread:abc" {
		t.Fatalf("short = %q", short)
	}
	longID := "thread:" + strings.Repeat("x", 240)
	scoped1 := ScopedID(backendID, longID)
	scoped2 := ScopedID(backendID, longID)
	if len(scoped1) > MaxIDBytes {
		t.Fatalf("scoped len = %d > %d", len(scoped1), MaxIDBytes)
	}
	if scoped1 != scoped2 || !strings.HasPrefix(scoped1, backendID+"|h:") {
		t.Fatalf("scoped = %q vs %q", scoped1, scoped2)
	}
}

func TestStreamCursorRejectsOverflowingReplayBuffer(t *testing.T) {
	c := NewStreamCursor(false)
	c.maxEvents = 16
	c.BeginConnection("launch-1", 0)
	payload := marshalSend(t, Send{ID: "thread:x", Kind: KindTurnComplete, Title: "X", Target: Target{Kind: TargetNone}})

	// Interleave a live frame at seq 1000 BEFORE replay frames 1..16 arrive.
	if _, err := c.Push(StreamEvent{Seq: 1000, Data: payload}); err != nil {
		t.Fatalf("live 1000 push: %v", err)
	}
	var overflowErr error
	for i := uint64(1); i <= 16; i++ {
		if _, err := c.Push(StreamEvent{Seq: i, Data: payload}); err != nil {
			overflowErr = err
			break
		}
	}
	if !errors.Is(overflowErr, ErrStreamReconnect) {
		t.Fatalf("overflow err = %v, want ErrStreamReconnect", overflowErr)
	}
	// Next connection must advance ONLY to the contiguous prefix (16), NEVER
	// jumping over the gap to 1000 so a retained clear at 700 is delivered.
	nextCursor := c.BeginConnection("launch-1", 0)
	if nextCursor != 16 {
		t.Fatalf("next cursor after interleaved overflow = %d, want contiguous prefix 16", nextCursor)
	}
	clearPayload := marshalSend(t, Send{ID: "thread:x", Kind: KindTurnComplete, Retract: true})
	if _, err := c.Push(StreamEvent{Seq: 17, Gap: true, Data: clearPayload}); err != nil {
		t.Fatalf("push gap-clear 17: %v", err)
	}
	got, err := c.EndReplay()
	if err != nil {
		t.Fatalf("EndReplay after reconnect: %v", err)
	}
	if len(got) != 1 || !got[0].Retract || got[0].ID != "thread:x" {
		t.Fatalf("replayed clear = %+v, want retraction for thread:x", got)
	}
}

func TestStreamCursorObserveLaunchIDResetsCursorOnRestart(t *testing.T) {
	c := NewStreamCursor(false)
	c.BeginConnection("", 0)
	if err := c.ObserveLaunchID("launch-a"); err != nil {
		t.Fatalf("first launchId: %v", err)
	}
	_, _ = c.Push(StreamEvent{Seq: 5, Data: marshalSend(t, Send{ID: "thread:a", Kind: KindTurnComplete, Title: "A", Target: Target{Kind: TargetNone}})})
	if _, err := c.EndReplay(); err != nil {
		t.Fatalf("EndReplay: %v", err)
	}
	if c.LastSeq() != 5 {
		t.Fatalf("lastSeq = %d, want 5", c.LastSeq())
	}

	// Reconnect to a restarted server with a new launchId: even if the new
	// server's head is >= 5, ObserveLaunchID resets lastSeq to 0 and signals
	// ErrStreamReconnect so the caller replays from 0.
	c.BeginConnection("", 0)
	if err := c.ObserveLaunchID("launch-b"); !errors.Is(err, ErrStreamReconnect) {
		t.Fatalf("restarted launchId err = %v, want ErrStreamReconnect", err)
	}
	if c.LastSeq() != 0 {
		t.Fatalf("lastSeq after restart = %d, want 0", c.LastSeq())
	}
}
