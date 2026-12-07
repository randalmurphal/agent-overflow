package acp

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

// assertNoAdmittedPrompts fails when a prompt's admission outlived a refused
// response waiter.
func assertNoAdmittedPrompts(t *testing.T, s *Session) {
	t.Helper()
	s.mu.Lock()
	inFlight, finishers, wire := s.inFlightPrompts, s.activeFinishers, s.wireInFlightPrompts
	s.mu.Unlock()
	if inFlight != 0 || finishers != 0 || wire != 0 {
		t.Fatalf("admitted prompt counters after Close = inFlight %d, finishers %d, wire %d; want 0", inFlight, finishers, wire)
	}
	if n := s.prompts.Members(); n != 0 {
		t.Fatalf("prompt waiters running after Close: %d", n)
	}
	s.conn.pendingMu.Lock()
	pending := len(s.conn.pending)
	s.conn.pendingMu.Unlock()
	if pending != 0 {
		t.Fatalf("Conn keeps %d pending responses nobody will read", pending)
	}
}

// closeOnEvent opens a session on conn that calls Close from inside the
// first event matching pred, as an app teardown racing a prompt does.
func closeOnEvent(t *testing.T, conn *Conn, pred func(provider.ProviderEvent) bool) (*Session, *eventCollector, <-chan error) {
	t.Helper()
	ev := newEventCollector()
	closed := make(chan error, 1)
	var once sync.Once
	var sess *Session
	sess, err := conn.Open(t.Context(), "thread-close-race", SessionConfig{
		WorkDir: t.TempDir(),
		Flavor:  questionTestFlavor{DefaultFlavor{Kind: "acp"}},
	}, func(e provider.ProviderEvent) {
		ev.record(e)
		if pred(e) {
			once.Do(func() { closed <- sess.Close() })
		}
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return sess, ev, closed
}

// A Close that lands after a prompt reached the wire but before its response
// waiter started refuses the waiter and returns everything the prompt took.
func TestCloseBeforePromptWaiterStartsReturnsAdmission(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	sess, _, closed := closeOnEvent(t, conn, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTurnStart
	})

	err := sess.Send(t.Context(), "STEER_SLOW", provider.SendOptions{})
	if err == nil || !strings.Contains(err.Error(), "session is closed") {
		t.Fatalf("Send = %v, want session is closed", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertNoAdmittedPrompts(t, sess)
}

// The ask_question follow-up prompt has the same admission and refusal.
func TestCloseBeforeFollowUpWaiterStartsReturnsAdmission(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	sess, ev, closed := closeOnEvent(t, conn, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventToolComplete && e.ItemID == "call_q_1"
	})

	if err := sess.Send(t.Context(), "ASK_TOOL_Q", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	qEvt := ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventUserInputRequest && e.ItemID == "call_q_1"
	})
	var req provider.UserInputRequest
	if err := json.Unmarshal(qEvt.Meta, &req); err != nil {
		t.Fatalf("decode question: %v", err)
	}
	// The first turn is held open for the question; let its waiter finish.
	sess.prompts.Wait()
	if err := sess.RespondToUserInput(t.Context(), provider.UserInputResponse{
		RequestID: req.RequestID,
		Decision:  "accept",
		Answers:   map[string]provider.UserInputAnswer{req.Questions[0].ID: {"Beta"}},
	}); err != nil {
		t.Fatalf("RespondToUserInput: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertNoAdmittedPrompts(t, sess)
}

// Closing the Conn under a running prompt must not surface the cancellation
// of the Conn's operation context as a turn error: readLoop marks every
// Session closing before it cancels that context.
func TestConnCloseUnderRunningPromptReportsNoCancellation(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	ev := newEventCollector()
	sess, err := conn.Open(t.Context(), "thread-conn-close", SessionConfig{WorkDir: t.TempDir()}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := sess.Send(t.Context(), "STEER_SLOW", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("Conn.Close: %v", err)
	}
	sess.prompts.Wait()
	for _, e := range ev.all() {
		if e.Kind == provider.EventError && strings.Contains(e.Content, "context canceled") {
			t.Fatalf("Conn.Close surfaced a cancellation as a turn error: %+v", e)
		}
	}
}

// Session.Close waits for a chunk emit in progress, so no streamed text is
// delivered after Close returns.
func TestSessionCloseWaitsForInFlightChunkEmit(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sess, err := conn.Open(t.Context(), "thread-close-chunk", SessionConfig{WorkDir: t.TempDir()}, func(e provider.ProviderEvent) {
		if e.Kind == provider.EventTextDelta {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	go sess.chunks.Buffer(provider.EventTextDelta, strings.Repeat("x", chunkCoalesceBytes))
	<-entered

	closed := make(chan error, 1)
	go func() { closed <- sess.Close() }()
	select {
	case <-closed:
		t.Fatal("Session.Close returned while a chunk emit was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Session.Close did not return after the emit ended")
	}
}
