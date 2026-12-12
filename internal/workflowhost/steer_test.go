package workflowhost

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workflow/engine"
)

// The runner half of a live steer: which attempt states take one, the fence it
// shares with every other send, and that a steered turn still settles on its
// own envelope.

type steerSent struct {
	threadID string
	content  string
}

func steerEntry(text string) engine.GuidanceEntry {
	return engine.GuidanceEntry{Text: text, At: 1, By: engine.GuidanceByHuman}
}

// recordSteers answers every steer with answer and records what was written.
func recordSteers(h *observeHarness, answer error) chan steerSent {
	sent := make(chan steerSent, 4)
	h.host.steer = func(_ context.Context, threadID, content string) error {
		sent <- steerSent{threadID: threadID, content: content}
		return answer
	}
	return sent
}

// steer plans and delivers one steer the way the engine does: the turn is
// read first, then delivered to.
func (h *observeHarness) steer(text string) engine.SteerDelivery {
	h.t.Helper()
	return h.runner.Steer(context.Background(), h.runner.SteerTurn(h.attempt.key), steerEntry(text))
}

func refuteSteerWritten(t *testing.T, sent chan steerSent, reason string) {
	t.Helper()
	select {
	case write := <-sent:
		t.Fatalf("%s: steer written %+v", reason, write)
	default:
	}
}

// A Codex turn in flight takes the steer, framed as an operator steer that
// keeps the envelope contract; the steer changes none of the attempt's turn
// state, and the same turn still finishes the phase on its envelope.
func TestWorkflowSteerDeliversIntoTheRunningTurnAndTheTurnStillSettles(t *testing.T) {
	h := newObserveHarness(t, string(provider.Codex))
	sent := recordSteers(h, nil)
	h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
	before := h.state()

	delivery := h.steer("prefer the smaller diff")
	if delivery.Outcome != engine.SteerDeliveredLive || delivery.Detail != "" {
		t.Fatalf("delivery = %+v, want delivered live", delivery)
	}
	write := <-sent
	if write.threadID != "thread" {
		t.Fatalf("steer went to %q, want the attempt's thread", write.threadID)
	}
	for _, want := range []string{"<operator-steer>", "a human operator", "prefer the smaller diff", "envelope"} {
		if !strings.Contains(write.content, want) {
			t.Fatalf("steer message %q lacks %q", write.content, want)
		}
	}
	if after := h.state(); after != before {
		t.Fatalf("a steer changed the attempt's turn state: %+v -> %+v", before, after)
	}
	h.refuteSend("a steer dispatched a workflow send")

	h.observe(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnID: "turn-1", StructuredOutput: workflowValidEnvelope})
	if outcome := h.awaitOutcome(); outcome.Kind != engine.OutcomeDone {
		t.Fatalf("outcome = %+v, want the steered turn's envelope", outcome)
	}
}

// Every state in which no bounded turn is running refuses without writing.
func TestWorkflowSteerRefusesStatesWithNoTurnToSteer(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(*observeHarness)
		want    engine.SteerOutcome
		detail  string
	}{
		{"before the turn starts", func(*observeHarness) {}, engine.SteerNotSteerable, "between turns"},
		{"during a retry backoff", func(h *observeHarness) { h.driveToFirstBackoffRung() }, engine.SteerNotSteerable, "backoff"},
		{"after a session death", func(h *observeHarness) {
			h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
			h.observe(provider.ProviderEvent{Kind: provider.EventSessionStatus, Content: "error"})
		}, engine.SteerNotSteerable, "session died"},
		{"under a takeover", func(h *observeHarness) {
			h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
			h.runner.mu.Lock()
			h.runner.takeovers["thread"] = workflowTakeover{itemID: "item", transitioning: true}
			h.runner.mu.Unlock()
		}, engine.SteerNotSteerable, "taking this thread over"},
		{"after the attempt ended", func(h *observeHarness) {
			h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
			detachedAttempt(h.t, h)
		}, engine.SteerMissedTurnEnded, "ended"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			h := newObserveHarness(t, string(provider.Codex))
			sent := recordSteers(h, nil)
			test.prepare(h)
			delivery := h.steer("late")
			if delivery.Outcome != test.want || !strings.Contains(delivery.Detail, test.detail) {
				t.Fatalf("delivery = %+v, want %s naming %q", delivery, test.want, test.detail)
			}
			refuteSteerWritten(t, sent, test.name)
		})
	}
}

// Claude's mid-turn input can become a new turn after the phase's envelope,
// so it is never written to; Codex and Antigravity take a steer bounded to
// the running turn.
func TestWorkflowSteerRefusesProvidersWithoutBoundedMidTurnInput(t *testing.T) {
	for _, name := range []string{string(provider.Claude), string(provider.ClaudeTUI)} {
		t.Run(name, func(t *testing.T) {
			h := newObserveHarness(t, name)
			sent := recordSteers(h, nil)
			h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
			delivery := h.steer("now")
			if delivery.Outcome != engine.SteerNotSteerable || !strings.Contains(delivery.Detail, name) {
				t.Fatalf("delivery = %+v, want not steerable naming the provider", delivery)
			}
			refuteSteerWritten(t, sent, name)
		})
	}
	for _, name := range []string{string(provider.Codex), string(provider.Agy)} {
		t.Run(name, func(t *testing.T) {
			h := newObserveHarness(t, name)
			sent := recordSteers(h, nil)
			h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
			if delivery := h.steer("now"); delivery.Outcome != engine.SteerDeliveredLive {
				t.Fatalf("delivery = %+v, want delivered", delivery)
			}
			<-sent
		})
	}
}

// The elements that have no provider turn on this computer refuse by kind.
func TestWorkflowSteerRefusesElementsWithoutALocalTurn(t *testing.T) {
	h := newObserveHarness(t, string(provider.Codex))
	sent := recordSteers(h, nil)
	detachedAttempt(t, h)
	key := h.attempt.key

	h.runner.mu.Lock()
	h.runner.remotes[h.runKey] = &remoteAttempt{workflowCompletion: workflowCompletion{key: key}, computerName: "studio"}
	h.runner.mu.Unlock()
	if delivery := h.steer("x"); delivery.Outcome != engine.SteerNotSteerable || !strings.Contains(delivery.Detail, "studio") {
		t.Fatalf("remote delivery = %+v", delivery)
	}
	h.runner.mu.Lock()
	delete(h.runner.remotes, h.runKey)
	h.runner.tools[h.runKey] = &workflowToolAttempt{}
	h.runner.mu.Unlock()
	if delivery := h.steer("x"); delivery.Outcome != engine.SteerNotSteerable || !strings.Contains(delivery.Detail, "deterministic command") {
		t.Fatalf("tool delivery = %+v", delivery)
	}
	h.runner.mu.Lock()
	delete(h.runner.tools, h.runKey)
	h.runner.mu.Unlock()
	// The engine can steer as soon as Start signals entry. Leave the driver
	// unset so validation ends the start immediately after that observation.
	var delivery engine.SteerDelivery
	entered := func() { delivery = h.steer("x") }
	if err := h.runner.Start(t.Context(), engine.RunRequest{Key: key}, entered, func(engine.Outcome) {}); err == nil {
		t.Fatal("start without a driver succeeded")
	}
	if delivery.Outcome != engine.SteerNotSteerable || !strings.Contains(delivery.Detail, "starting") {
		t.Fatalf("starting delivery = %+v", delivery)
	}
	refuteSteerWritten(t, sent, "an element without a local turn")
}

// The provider's own answers map by type: a turn that ended on the wire is a
// miss, a turn that cannot take input is refused, an unacknowledged write and
// any other failure are errors that never claim delivery.
func TestWorkflowSteerMapsTheProvidersAnswer(t *testing.T) {
	cases := []struct {
		answer error
		want   engine.SteerOutcome
		detail string
	}{
		{ErrSteerNoActiveTurn, engine.SteerMissedTurnEnded, "ended"},
		{ErrSteerTurnNotSteerable, engine.SteerNotSteerable, "review or a compaction"},
		{ErrSteerNoSession, engine.SteerNotSteerable, "not live"},
		{ErrSteerUnsupported, engine.SteerNotSteerable, "cannot steer"},
		{ErrSteerUnconfirmed, engine.SteerFailed, "never acknowledged"},
		{errors.New("pipe closed"), engine.SteerFailed, "pipe closed"},
	}
	for _, test := range cases {
		t.Run(test.answer.Error(), func(t *testing.T) {
			h := newObserveHarness(t, string(provider.Codex))
			sent := recordSteers(h, test.answer)
			h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
			delivery := h.steer("now")
			if delivery.Outcome != test.want || !strings.Contains(delivery.Detail, test.detail) {
				t.Fatalf("delivery = %+v, want %s naming %q", delivery, test.want, test.detail)
			}
			<-sent
		})
	}
}

// A steer holds the attempt's send lock for its whole delivery, so a workflow
// send decided meanwhile (an envelope retry, a transient resend) cannot open a
// turn on the thread until the steer has its answer: the only turn a steer can
// land in is the one it checked.
func TestWorkflowSteerFencesOtherSendsUntilItsAnswer(t *testing.T) {
	h := newObserveHarness(t, string(provider.Codex))
	release := make(chan struct{})
	entered := make(chan struct{})
	h.host.steer = func(context.Context, string, string) error {
		close(entered)
		<-release
		return nil
	}
	h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})

	delivered := make(chan engine.SteerDelivery, 1)
	go func() { delivered <- h.steer("now") }()
	<-entered
	epoch := h.epoch()
	sendDone := make(chan struct{})
	go func() {
		defer close(sendDone)
		if _, err := h.send("the envelope-feedback turn", epoch); err != nil {
			t.Errorf("send: %v", err)
		}
	}()
	h.refuteSendWithin("a send reached the wire while a steer held the attempt", 50*time.Millisecond)
	close(release)
	if delivery := <-delivered; delivery.Outcome != engine.SteerDeliveredLive {
		t.Fatalf("delivery = %+v", delivery)
	}
	if message := h.awaitSend(); message != "the envelope-feedback turn" {
		t.Fatalf("send after the steer = %q", message)
	}
	<-sendDone
}

// awaitSteerBlockedOnSendLock waits until a Steer has read the attempt and is
// parked on its send lock, so the test can change the attempt in the window
// between the two.
func awaitSteerBlockedOnSendLock(t *testing.T) {
	t.Helper()
	waitfor.Until(t, "a steer waiting on the attempt's send lock", func() bool {
		buf := make([]byte, 1<<20)
		for {
			size := runtime.Stack(buf, true)
			if size < len(buf) {
				for _, stack := range strings.Split(string(buf[:size]), "\n\n") {
					header, _, _ := strings.Cut(stack, "\n")
					if strings.Contains(header, "sync.Mutex.Lock") && strings.Contains(stack, "workflowhost.(*Runner).Steer(") {
						return true
					}
				}
				return false
			}
			buf = make([]byte, 2*len(buf))
		}
	})
}

// The turn ending while a steer waits for the send lock (a send or a stop
// holds it) is the race the recheck exists for: once the lock is taken the
// attempt is read again, and an attempt that was claimed meanwhile is a miss,
// never a write into a turn that is gone.
func TestWorkflowSteerRechecksTheAttemptAfterTakingTheSendLock(t *testing.T) {
	h := newObserveHarness(t, string(provider.Codex))
	sent := recordSteers(h, nil)
	h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})

	turn := h.runner.SteerTurn(h.attempt.key)
	h.attempt.sendMu.Lock()
	delivered := make(chan engine.SteerDelivery, 1)
	go func() { delivered <- h.runner.Steer(context.Background(), turn, steerEntry("now")) }()
	awaitSteerBlockedOnSendLock(t)
	detachedAttempt(t, h)
	h.attempt.sendMu.Unlock()

	if delivery := <-delivered; delivery.Outcome != engine.SteerMissedTurnEnded {
		t.Fatalf("delivery = %+v, want a miss for the attempt claimed meanwhile", delivery)
	}
	refuteSteerWritten(t, sent, "a steer into a claimed attempt")
}

// A fan-out steer delivers unit by unit. A unit whose planned turn ended and
// was replaced (here by the retry ladder's resend) while an earlier unit's
// steer waited on its ACK is a miss: the replacement turn is not the one the
// steer was planned against.
func TestWorkflowSteerIsAMissForATurnReplacedBeforeItsDelivery(t *testing.T) {
	h := newObserveHarness(t, string(provider.Codex))
	firstKey := engine.RunKey{ItemID: "item", PhaseID: "phase", Attempt: 1, UnitID: "u1"}
	first := &workflowAttempt{
		workflowCompletion: workflowCompletion{key: firstKey},
		threadID:           "thread-u1", schema: h.attempt.schema, provider: string(provider.Codex),
		phase: h.attempt.phase, complete: func(engine.Outcome) {}, unsubscribe: func() {},
		currentPrompt: "run the unit", watchdog: 10 * time.Minute, backoff: h.attempt.backoff,
	}
	h.runner.mu.Lock()
	h.runner.runs[workflowRunKey(firstKey)] = first
	h.runner.mu.Unlock()
	h.runner.observe(workflowRunKey(firstKey), provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "u1-turn"})
	h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})

	firstTurn := h.runner.SteerTurn(firstKey)
	secondTurn := h.runner.SteerTurn(h.attempt.key)
	if firstTurn.Refused.Outcome != "" || secondTurn.Refused.Outcome != "" || firstTurn.Turn == secondTurn.Turn {
		t.Fatalf("planned turns = %+v / %+v", firstTurn, secondTurn)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	written := make(chan string, 4)
	h.host.steer = func(_ context.Context, threadID, _ string) error {
		if threadID == "thread-u1" {
			close(entered)
			<-release
		}
		written <- threadID
		return nil
	}
	delivered := make(chan engine.SteerDelivery, 1)
	go func() { delivered <- h.runner.Steer(context.Background(), firstTurn, steerEntry("now")) }()
	<-entered

	// The second unit's turn fails transiently and the ladder starts a new one.
	h.driveToFirstBackoffRung()
	h.fire(0)
	h.awaitSend()
	h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-2"})

	close(release)
	if delivery := <-delivered; delivery.Outcome != engine.SteerDeliveredLive {
		t.Fatalf("first unit = %+v, want delivered", delivery)
	}
	if threadID := <-written; threadID != "thread-u1" {
		t.Fatalf("first write went to %q", threadID)
	}
	if delivery := h.runner.Steer(context.Background(), secondTurn, steerEntry("now")); delivery.Outcome != engine.SteerMissedTurnEnded {
		t.Fatalf("second unit = %+v, want a miss for the replaced turn", delivery)
	}
	select {
	case threadID := <-written:
		t.Fatalf("the steer was written into the replacement turn on %q", threadID)
	default:
	}
}

// A stop that detaches the attempt while a steer is being written does not
// interrupt ahead of the write: the steer holds the send lock, so the stop's
// interrupt lands after it and ends whatever the steered input started. No
// steered work outlives the attempt.
func TestWorkflowStopInterruptsAfterASteerInFlight(t *testing.T) {
	h, interrupted := newStopHarness(t)
	h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
	entered, release := make(chan struct{}), make(chan struct{})
	h.host.steer = func(context.Context, string, string) error {
		close(entered)
		<-release
		return nil
	}
	delivered := make(chan engine.SteerDelivery, 1)
	go func() { delivered <- h.steer("now") }()
	<-entered

	if _, err := h.runner.Stop(context.Background(), h.attempt.key); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case threadID := <-interrupted:
		t.Fatalf("the stop interrupted %q while the steer was still being written", threadID)
	default:
	}
	close(release)
	if delivery := <-delivered; delivery.Outcome != engine.SteerDeliveredLive {
		t.Fatalf("delivery = %+v", delivery)
	}
	select {
	case threadID := <-interrupted:
		if threadID != "thread" {
			t.Fatalf("interrupted %q, want the attempt's thread", threadID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stop never interrupted the thread the steer was written into")
	}
}

// The turn token says which turn was planned; it does not say the turn is
// still steerable. A session that died, or a takeover that began, between the
// plan and the delivery refuses the steer at delivery.
func TestWorkflowSteerRechecksTheTurnsStateAtDelivery(t *testing.T) {
	cases := map[string]func(*observeHarness){
		"session died": func(h *observeHarness) {
			h.observe(provider.ProviderEvent{Kind: provider.EventSessionStatus, Content: "error"})
		},
		"takeover began": func(h *observeHarness) {
			h.runner.mu.Lock()
			h.runner.takeovers["thread"] = workflowTakeover{itemID: "item", transitioning: true}
			h.runner.mu.Unlock()
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			h := newObserveHarness(t, string(provider.Codex))
			sent := recordSteers(h, nil)
			h.observe(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnID: "turn-1"})
			turn := h.runner.SteerTurn(h.attempt.key)
			if turn.Refused.Outcome != "" {
				t.Fatalf("planned turn refused: %+v", turn)
			}
			change(h)
			if delivery := h.runner.Steer(context.Background(), turn, steerEntry("now")); delivery.Outcome != engine.SteerNotSteerable {
				t.Fatalf("delivery = %+v, want not steerable", delivery)
			}
			refuteSteerWritten(t, sent, name)
		})
	}
}
