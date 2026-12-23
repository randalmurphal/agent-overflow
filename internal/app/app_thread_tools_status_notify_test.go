package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
)

// gatedSpawn spawns a worker with notify off whose turn holds open until
// the returned gate is released, and waits until that turn runs.
func (f *requestFixture) gatedSpawn(t *testing.T, answer string) (threadtools.RequestAck, string) {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "worker-turn")
	installMockClaudeTurns(t, f.app, [][]string{gatedTurn(gate, answer)})
	ack, err := f.adapter().Spawn(t.Context(), f.callerIdentity(), threadtools.SpawnCall{Prompt: "watch the canary"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	f.awaitTurnRunning(t, ack.Token)
	if row := f.request(t, ack.Token); row.Notify {
		t.Fatalf("the spawn armed notify on its own: %+v", row)
	}
	return ack, gate
}

// spawnToolAnswer is what these tests read of a thread_spawn result.
type spawnToolAnswer struct {
	Token    string `json:"token"`
	ThreadID string `json:"thread_id"`
	Outcome  string `json:"outcome"`
	Answer   string `json:"answer"`
	Notify   bool   `json:"notify"`
}

// spawnTool is thread_spawn as an agent calls it, where an omitted notify is
// resolved.
func (f *requestFixture) spawnTool(t *testing.T, args string) spawnToolAnswer {
	t.Helper()
	answer, err := f.app.threadToolsServer().Call(t.Context(), f.callerIdentity(), "thread_spawn", json.RawMessage(args))
	if err != nil {
		t.Fatalf("thread_spawn %s: %v", args, err)
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	var ack spawnToolAnswer
	if err := json.Unmarshal(encoded, &ack); err != nil {
		t.Fatalf("decode %s: %v", encoded, err)
	}
	return ack
}

// A spawn whose worker outlives the call has its outcome delivered once,
// unless it said notify false: with no wait, and after a wait that ran out,
// which arms delivery whatever notify said.
func TestASpawnDeliversItsOutcomeOnceUnlessToldNotTo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, args string
		delivered  bool
	}{
		{"omitted", `{"prompt":"watch the canary"}`, true},
		{"true", `{"prompt":"watch the canary","notify":true}`, true},
		{"false", `{"prompt":"watch the canary","notify":false}`, false},
		{"wait ran out", `{"prompt":"watch the canary","wait_seconds":1}`, true},
		{"wait ran out, false", `{"prompt":"watch the canary","wait_seconds":1,"notify":false}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			f.holdCallerSession()
			gate := filepath.Join(t.TempDir(), "worker-turn")
			installMockClaudeTurns(t, f.app, [][]string{gatedTurn(gate, "The canary is healthy.")})
			ack := f.spawnTool(t, tc.args)
			if ack.Outcome != threadtools.OutcomeBackgrounded || ack.Notify != tc.delivered {
				t.Fatalf("ack = %+v, want it backgrounded with notify %v", ack, tc.delivered)
			}
			f.awaitTurnRunning(t, ack.Token)
			if row := f.request(t, ack.Token); row.Notify != tc.delivered {
				t.Fatalf("stored notify = %v, want %v", row.Notify, tc.delivered)
			}
			release(t, gate)
			f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
			if tc.delivered {
				waitUntil(t, 10*time.Second, func() bool { return f.request(t, ack.Token).DeliveredHow == store.ThreadWakeQueued })
			}
			// The settle lock waits out the settlement's own decision, and
			// the sweep is what would deliver a second time.
			f.app.threadRequestSettleLock(ack.Token)()
			f.app.retryUndeliveredThreadWakes(time.Now())
			f.app.threadRequestsWG.Wait()
			rows := durableQueueRows(t, f.app, f.caller.ID)
			switch {
			case !tc.delivered && len(rows) != 0:
				t.Fatalf("notify false queued %+v", rows)
			case tc.delivered && (len(rows) != 1 || !strings.Contains(rows[0].Message, "The canary is healthy.")):
				t.Fatalf("queue = %+v, want the outcome once", rows)
			}
		})
	}
}

// An answer the call itself returned is not sent again as a message, although
// the spawn has notify on.
func TestASpawnAnsweredInlineSendsNoMessage(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerSession()
	f.mockClaude(t, "The canary is healthy.")
	ack := f.spawnTool(t, `{"prompt":"watch the canary","wait_seconds":60}`)
	if ack.Outcome != threadtools.OutcomeSettled || ack.Answer != "The canary is healthy." {
		t.Fatalf("ack = %+v, want the answer inline", ack)
	}
	f.app.threadRequestSettleLock(ack.Token)()
	f.app.retryUndeliveredThreadWakes(time.Now())
	f.app.threadRequestsWG.Wait()
	if rows := durableQueueRows(t, f.app, f.caller.ID); len(rows) != 0 {
		t.Fatalf("an inline answer was queued too: %+v", rows)
	}
}

// A worker that calls thread_reply and then ends its turn wakes its spawner
// with the reply alone.
func TestASpawnsReplyIsItsOneMessage(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerSession()
	gate := filepath.Join(t.TempDir(), "worker-turn")
	installMockClaudeTurns(t, f.app, [][]string{gatedTurn(gate, "Said it already.")})
	ack := f.spawnTool(t, `{"prompt":"watch the canary"}`)
	f.awaitTurnRunning(t, ack.Token)
	if _, err := f.adapter().Reply(t.Context(), f.targetIdentity(t, ack.ThreadID), threadtools.ReplyCall{Token: ack.Token, Text: "Healthy."}); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool { return f.request(t, ack.Token).DeliveredHow == store.ThreadWakeQueued })
	release(t, gate)
	waitUntil(t, 10*time.Second, func() bool {
		_, running := f.app.triageRouter().ActiveTurnSnapshot(ack.ThreadID)
		return !running
	})
	f.app.retryUndeliveredThreadWakes(time.Now())
	f.app.threadRequestsWG.Wait()
	rows := durableQueueRows(t, f.app, f.caller.ID)
	if len(rows) != 1 || !strings.Contains(rows[0].Message, "Healthy.") || strings.Contains(rows[0].Message, "Said it already.") {
		t.Fatalf("queue = %+v, want the reply alone", rows)
	}
}

// A spawn the caller cancels, and one refused before its thread exists, owe
// no message although notify is on by default.
func TestACancelledOrRefusedSpawnSendsNoMessage(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerSession()
	f.mockClaudeHoldingTheTurn(t, "watching")
	if _, err := f.app.threadToolsServer().Call(t.Context(), f.callerIdentity(), "thread_spawn", json.RawMessage(`{"prompt":"x","model":"no-such-model"}`)); err == nil {
		t.Fatal("a spawn on a model nobody offers was accepted")
	}
	ack := f.spawnTool(t, `{"prompt":"watch the canary"}`)
	f.awaitTurnRunning(t, ack.Token)
	if _, err := f.adapter().Cancel(t.Context(), f.callerIdentity(), threadtools.CancelCall{Token: ack.Token}); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if row := f.request(t, ack.Token); row.State != store.ThreadRequestCancelled || row.Notify {
		t.Fatalf("row = %+v, want it cancelled and disarmed", row)
	}
	f.app.retryUndeliveredThreadWakes(time.Now())
	f.app.threadRequestsWG.Wait()
	if rows := durableQueueRows(t, f.app, f.caller.ID); len(rows) != 0 {
		t.Fatalf("queue = %+v, want nothing", rows)
	}
}

// A paired spawn records the resolved notify on both computers, and only one
// that says false is not delivered.
func TestAPairedSpawnCarriesItsNotify(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	pair := newReachPair(t)
	installMockClaudeTurns(t, pair.dest, [][]string{{mockClaudeInitLine}})
	for args, want := range map[string]bool{``: true, `,"notify":true`: true, `,"notify":false`: false} {
		ack := pair.call(t, "thread_spawn", `{"prompt":"hold on","computer_id":`+quoteJSON(pair.computer)+`,"project_id":`+quoteJSON(pair.project)+args+`}`)
		token, _ := ack["token"].(string)
		if ack["notify"] != want || pair.request(t, token).Notify != want {
			t.Errorf("spawn {%s}: ack notify %v, stored %v; want %v", args, ack["notify"], pair.request(t, token).Notify, want)
		}
		prompt := (&requestFixture{app: pair.dest}).userRow(t, ack["thread_id"].(string), token).Summary
		if told := strings.Contains(prompt, "is not waiting for an answer"); told == want {
			t.Errorf("spawn {%s}: the worker's footer = %q, want the sender waiting %v", args, prompt, want)
		}
	}
}

// notifyOn is thread_status with notify on one token.
func (f *requestFixture) notifyOn(t *testing.T, token string) threadtools.RequestState {
	t.Helper()
	report, err := f.adapter().RequestStates(t.Context(), f.callerIdentity(), threadtools.StatusCall{Tokens: []string{token}, Notify: true})
	if err != nil {
		t.Fatalf("RequestStates with notify: %v", err)
	}
	if len(report.Requests) != 1 || report.Requests[0].Token != token {
		t.Fatalf("report = %+v, want the one request", report)
	}
	return report.Requests[0]
}

// thread_status with notify on an open request arms its delivery: the row
// records notify, a second call changes nothing, and the settlement that
// follows queues the outcome as a message, which a spawn with notify off
// would not otherwise get for its final message.
func TestStatusNotifyArmsAnOpenRequest(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerSession()
	ack, gate := f.gatedSpawn(t, "The canary is healthy.")

	state := f.notifyOn(t, ack.Token)
	if state.State != threadtools.RequestRunning || state.Answer != "" {
		t.Fatalf("state = %+v, want the request still running", state)
	}
	armed := f.request(t, ack.Token)
	if !armed.Notify {
		t.Fatal("notify on an open request left it unarmed")
	}
	f.notifyOn(t, ack.Token)
	if again := f.request(t, ack.Token); !reflect.DeepEqual(again, armed) {
		t.Fatalf("a second notify changed the row:\n%+v\nwas\n%+v", again, armed)
	}

	release(t, gate)
	f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
	waitUntil(t, 10*time.Second, func() bool { return f.request(t, ack.Token).DeliveredHow == store.ThreadWakeQueued })
	rows := durableQueueRows(t, f.app, f.caller.ID)
	if len(rows) != 1 || !strings.Contains(rows[0].Message, ack.Token) || !strings.Contains(rows[0].Message, "The canary is healthy.") {
		t.Fatalf("queue = %+v, want the one wake carrying the outcome", rows)
	}
}

// Arming reads and writes the row under the token's settle lock, the lock
// a settlement decides delivery under, so the two cannot interleave.
func TestStatusNotifyArmsUnderTheTokensSettleLock(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	target := f.busyThread(t, "parked")
	ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{ThreadID: target.ID, Message: "when you get to it"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	unlock := f.app.threadRequestSettleLock(ack.Token)
	done := make(chan error, 1)
	go func() {
		_, err := f.adapter().RequestStates(context.Background(), f.callerIdentity(), threadtools.StatusCall{
			Tokens: []string{ack.Token}, Notify: true,
		})
		done <- err
	}()
	waitUntil(t, 10*time.Second, func() bool { return f.app.threadRequests.settleLocks.Refs(ack.Token) == 2 })
	select {
	case err := <-done:
		unlock()
		t.Fatalf("notify returned while the token's settle lock was held: %v", err)
	default:
	}
	if f.request(t, ack.Token).Notify {
		unlock()
		t.Fatal("notify armed the row without the token's settle lock")
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RequestStates: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("notify never finished after the settle lock was released")
	}
	if !f.request(t, ack.Token).Notify {
		t.Fatal("notify did not arm the request")
	}
}

// Notify on a request that already settled with notify off shows the
// answer as stored and changes nothing: no notify, and no message.
func TestStatusNotifyOnASettledRequestChangesNothing(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerSession()
	ack, gate := f.gatedSpawn(t, "The canary is healthy.")
	release(t, gate)
	f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
	// Taking the settle lock once waits out the settlement's delivery
	// decision.
	f.app.threadRequestSettleLock(ack.Token)()
	before := f.request(t, ack.Token)

	state := f.notifyOn(t, ack.Token)
	if state.State != threadtools.RequestFinished || state.Answer != "The canary is healthy." || state.Delivered != "" {
		t.Fatalf("state = %+v, want the stored answer with no delivery", state)
	}
	if after := f.request(t, ack.Token); !reflect.DeepEqual(after, before) {
		t.Fatalf("notify on a settled request changed it:\n%+v\nwas\n%+v", after, before)
	}
	f.app.retryUndeliveredThreadWakes(time.Now())
	f.app.threadRequestsWG.Wait()
	if rows := durableQueueRows(t, f.app, f.caller.ID); len(rows) != 0 {
		t.Fatalf("notify on a settled request queued a wake: %+v", rows)
	}
}

// Notify is refused, with the row untouched, on a reminder, on a request
// another thread made, and on a call naming several tokens or asking for
// a file.
func TestStatusNotifyRefusals(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	target := f.busyThread(t, "parked")
	adapter, caller := f.adapter(), f.callerIdentity()
	sent, err := adapter.Send(t.Context(), caller, threadtools.SendCall{ThreadID: target.ID, Message: "when you get to it"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	other, err := adapter.Send(t.Context(), caller, threadtools.SendCall{ThreadID: target.ID, Message: "and this"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	reminder, err := adapter.Remind(t.Context(), caller, threadtools.RemindCall{DueAtUnixMs: time.Now().Add(time.Hour).UnixMilli(), Note: "check the canary"})
	if err != nil {
		t.Fatalf("Remind: %v", err)
	}
	rows := map[string]store.ThreadRequest{}
	for _, token := range []string{sent.Token, other.Token, reminder.Token} {
		rows[token] = f.request(t, token)
	}

	for name, call := range map[string]struct {
		caller threadtools.Caller
		status threadtools.StatusCall
		code   string
	}{
		"a reminder":               {caller, threadtools.StatusCall{Tokens: []string{reminder.Token}, Notify: true}, threadtools.CodeInvalidRequest},
		"another thread's request": {f.targetIdentity(t, target.ID), threadtools.StatusCall{Tokens: []string{sent.Token}, Notify: true}, threadtools.CodeRequestNotYours},
		"two tokens":               {caller, threadtools.StatusCall{Tokens: []string{sent.Token, other.Token}, Notify: true}, threadtools.CodeInvalidRequest},
		"to_file":                  {caller, threadtools.StatusCall{Tokens: []string{sent.Token}, Notify: true, ToFile: true}, threadtools.CodeInvalidRequest},
	} {
		_, err := adapter.RequestStates(t.Context(), call.caller, call.status)
		if code := publicCode(t, err); code != call.code {
			t.Errorf("notify on %s = %q (%v), want %s", name, code, err, call.code)
		}
	}
	for token, before := range rows {
		if after := f.request(t, token); !reflect.DeepEqual(after, before) {
			t.Errorf("a refused notify changed %s:\n%+v\nwas\n%+v", token, after, before)
		}
	}
}

// A thread_status notify that passed authentication and is held before
// admission while an archive ends the caller's session arms nothing once
// released: the archive turned the open send's notify off, and the late
// call cannot turn it back on, so the send's final message does not bring
// the archived caller back. A session started after the thread is
// unarchived still opts in.
func TestAStatusNotifyFromASessionAnArchiveEndedArmsNothing(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	first := filepath.Join(t.TempDir(), "first-turn")
	second := filepath.Join(t.TempDir(), "second-turn")
	installMockClaudeTurns(t, f.app, [][]string{gatedTurn(first, "Shipped the fix."), gatedTurn(second, "Shipped the docs.")})
	if err := f.app.startSessionTakingLock(context.Background(), f.caller.ID); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	live, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok {
		t.Fatal("the caller has no session")
	}
	target := f.plainThread(t)
	ack, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{ThreadID: target.ID, Message: "fix it"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	f.awaitTurnRunning(t, ack.Token)
	if f.request(t, ack.Token).Notify {
		t.Fatal("the send armed notify on its own")
	}

	stale := f.callerIdentity()
	stale.Session = live.Token
	reached, admit := holdAdmission(f.app, f.caller.ID)
	late := make(chan error, 1)
	go func() {
		_, err := f.adapter().RequestStates(context.Background(), stale, threadtools.StatusCall{Tokens: []string{ack.Token}, Notify: true})
		late <- err
	}()
	awaitClosed(t, reached, "the notify reaching admission")
	if _, err := f.app.ArchiveThread(f.caller.ID); err != nil {
		t.Fatalf("ArchiveThread: %v", err)
	}
	close(admit)
	if err := <-late; err == nil || !strings.Contains(err.Error(), "The agent session that made this call has ended") {
		t.Fatalf("the late notify = %v; want it refused as from an ended session", err)
	}
	if f.request(t, ack.Token).Notify {
		t.Fatal("the late notify armed the archived caller's request")
	}

	release(t, first)
	f.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
	// The settlement decides delivery under the token's settle lock; taking
	// it once waits that decision out.
	f.app.threadRequestSettleLock(ack.Token)()
	if row := f.request(t, ack.Token); row.Notify || row.DeliveredAt != 0 {
		t.Fatalf("the final was delivered to the archived caller: %+v", row)
	}
	if caller := f.reload(t, f.caller.ID); !caller.Archived {
		t.Fatal("the final brought the archived caller back")
	}
	if rows := durableQueueRows(t, f.app, f.caller.ID); len(rows) != 0 {
		t.Fatalf("queue = %+v, want nothing for the archived caller", rows)
	}

	if _, err := f.app.UnarchiveThread(f.caller.ID); err != nil {
		t.Fatalf("UnarchiveThread: %v", err)
	}
	if err := f.app.startSessionTakingLock(context.Background(), f.caller.ID); err != nil {
		t.Fatalf("StartSession again: %v", err)
	}
	fresh, ok := f.app.sessionManager().get(f.caller.ID)
	if !ok || fresh.Token == live.Token {
		t.Fatalf("the new session = %+v, %v; want a new one", fresh, ok)
	}
	again, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{ThreadID: target.ID, Message: "now the docs"})
	if err != nil {
		t.Fatalf("Send again: %v", err)
	}
	f.awaitTurnRunning(t, again.Token)
	current := f.callerIdentity()
	current.Session = fresh.Token
	if _, err := f.adapter().RequestStates(t.Context(), current, threadtools.StatusCall{Tokens: []string{again.Token}, Notify: true}); err != nil {
		t.Fatalf("notify from the new session: %v", err)
	}
	if !f.request(t, again.Token).Notify {
		t.Fatal("notify from the new session left the request unarmed")
	}
	release(t, second)
	f.awaitRequestState(t, again.Token, store.ThreadRequestFinished)
}

// A snapshot rendered from a row read before a wake wrote its message still
// says the message is on its way: the delivery is sampled again under the
// token's settle lock, after the wake has ended and its in-flight mark is
// gone.
func TestAStatusSnapshotOfARowReadBeforeTheWakeWroteSaysItIsQueued(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerSession()
	token := f.settledAnswerOwingAWake(t)
	stale := f.request(t, token)
	if stale.DeliveredAt != 0 || !stale.Notify {
		t.Fatalf("the row read first = %+v, want a settled answer owing its wake", stale)
	}
	f.app.deliverThreadWake(token, false)
	if row := f.request(t, token); row.DeliveredHow != store.ThreadWakeQueued {
		t.Fatalf("the wake did not queue: %+v", row)
	}
	if f.app.threadWakeInFlight(token, false) {
		t.Fatal("the wake is still in flight after it queued")
	}

	state, err := f.adapter().requestSnapshot(stale)
	if err != nil {
		t.Fatalf("requestSnapshot: %v", err)
	}
	if !state.WakeQueued || state.Delivered != store.ThreadWakeQueued {
		t.Fatalf("snapshot = delivered %q, wake_queued %v; want the queued wake reported", state.Delivered, state.WakeQueued)
	}
	if row := f.request(t, token); row.DeliveredHow != store.ThreadWakeQueued || row.ConfirmedAt != 0 {
		t.Fatalf("the snapshot changed the row: %+v", row)
	}
}
