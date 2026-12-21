package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/flushqueue"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"

	"github.com/google/uuid"
)

// steerText is the message every test here steers into a running turn.
const steerText = "please hold this steer"

// steeredThread is a thread with a turn running and steerText steered into
// it, which the provider has not confirmed.
type steeredThread struct {
	store.Thread
	// sentAgain counts the times the steer went out again as a new turn,
	// once every write the app made to the provider before the call has
	// reached it.
	sentAgain func(t *testing.T) int
	// interrupts counts the interrupts the provider was sent, read after
	// sentAgain.
	interrupts func(t *testing.T) int
}

// steerProviders are the providers whose interrupt drops a steered message
// the app then sends again: Codex, and agy over ACP.
var steerProviders = []struct {
	name  string
	steer func(t *testing.T, a *App) steeredThread
}{
	{"codex", steerIntoRunningCodexTurn},
	{"agy", steerIntoRunningAgyTurn},
}

// steerIntoRunningCodexTurn gives a new Codex thread a live session with a
// turn running and steers steerText into it.
func steerIntoRunningCodexTurn(t *testing.T, a *App) steeredThread {
	t.Helper()
	return steerItemsIntoRunningCodexTurn(t, a, triage.QueuedFlushItem{ID: "queue:steered", Message: steerText, Payload: json.RawMessage(`{}`)})
}

// steerItemsIntoRunningCodexTurn is steerIntoRunningCodexTurn steering
// items, each in its own turn/steer.
func steerItemsIntoRunningCodexTurn(t *testing.T, a *App, items ...triage.QueuedFlushItem) steeredThread {
	t.Helper()
	thread := testThread("steer-" + uuid.NewString())
	thread.WorkspacePath = t.TempDir()
	if err := a.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	capture := filepath.Join(t.TempDir(), "requests.jsonl")
	codexSess := installCodexTestSessionWithEvents(t, a, thread,
		writeCodexRecordingBinary(t, thread.ID+"-codex", capture), func(provider.ProviderEvent) {})
	a.sessionManager().put(thread.ID, session{
		Provider: string(provider.Codex), Token: thread.ID + "-session", Codex: codexSess,
		Liveness: newSessionLiveness(time.Now()),
	})
	if err := a.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: thread.ID, TurnID: "active-turn", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("turn start: %v", err)
	}
	for _, item := range items {
		dispatchThroughWorker(t, a, thread.ID, []triage.QueuedFlushItem{item})
	}
	waitForSteerFrames(t, capture, len(items))
	requireUnconfirmedSteer(t, a, thread.ID)
	// Every request is answered before the call that wrote it returns, so
	// the frame file already holds every one the app wrote. The fake never
	// reports a turn's end, so the turn an interrupt cut stays open.
	return steeredThread{Thread: thread, sentAgain: func(t *testing.T) int {
		count := 0
		for _, text := range codexTurnStartTexts(t, capture) {
			if strings.Contains(text, steerText) {
				count++
			}
		}
		return count
	}, interrupts: func(t *testing.T) int {
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(raw), `"method":"turn/interrupt"`)
	}}
}

// holdingAgyBinary is the pool's fake agy that holds every prompt saying
// "please hold" until a session/cancel, which ends each as cancelled, as agy
// does, and that logs every line it reads to wireLog.
func holdingAgyBinary(t *testing.T, wireLog string) string {
	t.Helper()
	payload, err := os.ReadFile(writeSharedPoolAgyBinary(t, wireLog) + ".payload")
	if err != nil {
		t.Fatal(err)
	}
	script := string(payload)
	idCheck := `  if [ -z "$id" ]; then continue; fi`
	anchor := `  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"'; then`
	if !strings.Contains(script, idCheck) || !strings.Contains(script, anchor) {
		t.Fatal("the pool's fake agy changed shape")
	}
	script = strings.Replace(script, idCheck, `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"session/cancel"'; then
    for h in $held; do printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$h"; done
    held=""
  fi
`+idCheck, 1)
	script = strings.Replace(script, anchor, `  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please hold'; then
    if /bin/echo "$line" | /usr/bin/grep -q 'please hold the turn'; then
    sid=$(/bin/echo "$line" | /usr/bin/grep -o '"sessionId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Reply"}}}}\n' "$sid"
    fi
    held="$held $id"
`+anchor, 1)
	path := filepath.Join(t.TempDir(), "agy-holding.sh")
	mockexec.Write(t, path, script)
	return path
}

// steerIntoRunningAgyTurn starts a new agy thread's session through a send
// whose turn agy holds, and steers steerText into that turn.
func steerIntoRunningAgyTurn(t *testing.T, a *App) steeredThread {
	t.Helper()
	ctx := context.Background()
	wireLog := filepath.Join(t.TempDir(), "wire.log")
	attachFileAccountStoresForTest(t, a)
	if _, err := a.settings.Update(map[string]any{"agyBinaryPath": holdingAgyBinary(t, wireLog)}); err != nil {
		t.Fatal(err)
	}
	thread, err := createTestThread(t, a, string(provider.Agy), t.TempDir(), "gemini-3.1-pro-high", "chat")
	if err != nil {
		t.Fatal(err)
	}
	a.triageRouter().SetFlushDispatcher(a.enqueueFlushDispatch)
	if _, err := a.SendMessageWithOptions(ctx, thread.ID, "please hold the turn", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the held turn to open", func() bool {
		turns, err := a.store.ListRecentTurns(thread.ID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	if _, err := a.sendMessageWithOptions(ctx, thread.ID, steerText, sendMessageOptions{SendID: uuid.NewString(), Admission: admitQueueing}); err != nil {
		t.Fatal(err)
	}
	lines := func(match ...string) int {
		raw, _ := os.ReadFile(wireLog)
		count := 0
		for line := range strings.SplitSeq(string(raw), "\n") {
			all := true
			for _, m := range match {
				all = all && strings.Contains(line, m)
			}
			if all {
				count++
			}
		}
		return count
	}
	prompts := func() int { return lines(`"method":"session/prompt"`, steerText) }
	waitfor.Until(t, "the steer to reach agy", func() bool { return prompts() == 1 })
	requireUnconfirmedSteer(t, a, thread.ID)
	// A write reaches the fake agy after the call that made it returns, so
	// the count waits for a probe written now: agy reads its input in order.
	return steeredThread{Thread: thread, sentAgain: func(t *testing.T) int {
		t.Helper()
		probe := uuid.NewString()
		writeAgyProbe(t, a, thread.ID, probe)
		waitfor.Until(t, "agy to read what was written before the probe", func() bool {
			raw, _ := os.ReadFile(wireLog)
			return strings.Contains(string(raw), probe)
		})
		return prompts() - 1
	}, interrupts: func(*testing.T) int { return lines(`"method":"session/cancel"`) }}
}

// writeAgyProbe writes a request naming probe on the agy process that served
// threadID, which is still running: the pool keeps it for other threads.
func writeAgyProbe(t *testing.T, a *App, threadID, probe string) {
	t.Helper()
	other, err := createTestThread(t, a, string(provider.Agy), t.TempDir(), "gemini-3.1-pro-high", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SendMessageWithOptions(context.Background(), other.ID, "probe "+probe, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("probe send on %s after %s: %v", other.ID, threadID, err)
	}
}

// requireUnconfirmedSteer fails a test whose steer the provider confirmed
// before the stop could land.
func requireUnconfirmedSteer(t *testing.T, a *App, threadID string) {
	t.Helper()
	if !a.triageRouter().HasPendingSendForThread(threadID) {
		t.Fatal("the steer has no pending send; the test needs it unconfirmed when the stop lands")
	}
}

// assertEndedWithoutResend checks that the stop ended the thread's session
// and sent the steer to no new turn, and that the steer left no pending
// send, no row in the timeline and nothing queued.
func assertEndedWithoutResend(t *testing.T, a *App, thread steeredThread) {
	t.Helper()
	if _, live := a.sessionManager().get(thread.ID); live {
		t.Fatal("the stopped thread still has a session")
	}
	if again := thread.sentAgain(t); again != 0 {
		t.Fatalf("a stop that ends the session sent the steer again as a new turn %d times", again)
	}
	if n := thread.interrupts(t); n != 1 {
		t.Errorf("a stop that ends the session interrupted the provider %d times, want once", n)
	}
	if labels := stopRowLabels(t, a, thread.ID); len(labels) != 1 {
		t.Errorf("stop rows = %q, want the one stop", labels)
	}
	if a.triageRouter().HasPendingSendForThread(thread.ID) {
		t.Error("the steer's pending send outlived the session")
	}
	items, err := a.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	for _, item := range items {
		if item.Role == "user" && strings.Contains(item.Summary, steerText) {
			t.Errorf("the steer left a row in the timeline: %+v", item)
		}
	}
	if queued := a.triageRouter().QueuedFlushItems(thread.ID); len(queued) != 0 {
		t.Errorf("queued after the stop = %+v, want none", queued)
	}
}

// assertSentAgainOnce checks that the stop left the session running and sent
// the steer again as one new turn.
func assertSentAgainOnce(t *testing.T, a *App, thread steeredThread) {
	t.Helper()
	if _, live := a.sessionManager().get(thread.ID); !live {
		t.Fatal("a stop of the turn ended the session")
	}
	if again := thread.sentAgain(t); again != 1 {
		t.Fatalf("a stop of the turn sent the steer again %d times, want once", again)
	}
}

// draftHolds reports whether the thread's composer holds the steer and
// nothing else, once.
func draftHolds(t *testing.T, a *App, threadID string) bool {
	t.Helper()
	draft, _, err := a.store.GetThreadDraft(threadID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if draft.Content != steerText {
		t.Logf("composer = %q, want %q", draft.Content, steerText)
	}
	return draft.Content == steerText
}

// seedSpawn records the fixture's caller as having spawned worker, the
// spawn still open. ownsTurn binds it to the worker's running turn as that
// turn's own, as a worker's first prompt is.
func seedSpawn(t *testing.T, f *requestFixture, worker string, ownsTurn bool) string {
	t.Helper()
	return seedRequest(t, f, store.ThreadRequestSpawn, worker, ownsTurn)
}

// seedRequest records an open request of kind from the fixture's caller to
// target, as seedSpawn does.
func seedRequest(t *testing.T, f *requestFixture, kind, target string, ownsTurn bool) string {
	t.Helper()
	worker := target
	now := time.Now().UnixMilli()
	token := kind + "-" + worker
	if err := f.app.store.InsertThreadRequest(store.ThreadRequest{
		Token: token, CallerThreadID: f.caller.ID, Kind: kind, TargetThreadID: worker,
		State: store.ThreadRequestAccepted, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("InsertThreadRequest: %v", err)
	}
	if _, _, err := f.app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: token, OwnerDeviceID: threadReceiptLocalOwner, SourceThreadID: f.caller.ID,
		Kind: kind, TargetThreadID: worker, CreatedAt: now,
	}); err != nil {
		t.Fatalf("AcceptThreadRequestReceipt: %v", err)
	}
	if ownsTurn {
		turn := fmt.Sprintf("%s#%d", worker, f.app.triageRouter().OpenTurnIndex(worker))
		if bound, err := f.app.store.BindThreadReceiptTurn(token, "spawn-prompt", turn, true); err != nil || !bound {
			t.Fatalf("BindThreadReceiptTurn = %v, %v", bound, err)
		}
	}
	return token
}

// A Stop of a worker's row in the Agents tray ends the worker's session, so
// a message steered into its turn and not yet confirmed is not sent again as
// a new turn of the session the Stop is closing: it goes back to the
// worker's composer with the rest of its queue. That holds when the spawn
// owns the running turn too, the worker's first prompt: the rest settles
// the spawn and cuts the turn once, as it ends the session.
func TestAWorkerStopDoesNotResendAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	for _, p := range steerProviders {
		for _, ownsTurn := range []bool{false, true} {
			name := p.name + "/spawn accepted"
			if ownsTurn {
				name = p.name + "/spawn owns the running turn"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newRequestFixture(t)
				worker := p.steer(t, f.app)
				token := seedSpawn(t, f, worker.ID, ownsTurn)

				stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, token)
				if err != nil || stop.Outcome != threadAgentStopped || len(stop.Failures) != 0 {
					t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
				}

				assertEndedWithoutResend(t, f.app, worker)
				if !draftHolds(t, f.app, worker.ID) {
					t.Error("the Stop did not put the steer back in the worker's composer")
				}
			})
		}
	}
}

// An agent's thread_cancel by thread id of a thread it spawned brings that
// thread to rest, ending its session as a Stop in the Agents tray does: the
// unconfirmed steer is not sent again, and goes back to the composer.
func TestAThreadCancelOfASpawnedThreadDoesNotResendAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	for _, p := range steerProviders {
		for _, ownsTurn := range []bool{false, true} {
			name := p.name + "/spawn accepted"
			if ownsTurn {
				name = p.name + "/spawn owns the running turn"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newRequestFixture(t)
				worker := p.steer(t, f.app)
				seedSpawn(t, f, worker.ID, ownsTurn)

				if _, err := f.adapter().Cancel(t.Context(), f.callerIdentity(), threadtools.CancelCall{ThreadID: worker.ID}); err != nil {
					t.Fatalf("Cancel by thread id: %v", err)
				}

				assertEndedWithoutResend(t, f.app, worker)
				if !draftHolds(t, f.app, worker.ID) {
					t.Error("the Stop did not put the steer back in the worker's composer")
				}
			})
		}
	}
}

// Turning assistants off ends an assistant thread's session the same way,
// so its unconfirmed steer is not sent again either. It goes back to the
// composer, as the pause's teardown returns what was queued. That holds when
// a request on the thread owns the running turn too: the pause settles it
// and cuts the turn once, as it ends the session.
func TestAnAssistantPauseDoesNotResendAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	for _, p := range steerProviders {
		for _, ownsTurn := range []bool{false, true} {
			name := p.name
			if ownsTurn {
				name = p.name + "/a request owns the running turn"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newRequestFixture(t)
				thread := p.steer(t, f.app)
				if ownsTurn {
					seedSpawn(t, f, thread.ID, true)
				}

				if failures := f.app.pauseAssistantThread(thread.ID); len(failures) != 0 {
					t.Fatalf("pauseAssistantThread: %v", failures)
				}

				assertEndedWithoutResend(t, f.app, thread)
				if !draftHolds(t, f.app, thread.ID) {
					t.Error("the pause did not put the steer back in the composer")
				}
			})
		}
	}
}

// The composer's Stop ends only the turn, and the session stays: the
// provider dropped the steer at the interrupt, so it is sent again as a new
// turn.
func TestATurnStopResendsAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	for _, p := range steerProviders {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			thread := p.steer(t, f.app)

			if err := f.app.InterruptTurn(thread.ID, nil); err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}

			assertSentAgainOnce(t, f.app, thread)
		})
	}
}

// An agent's thread_cancel of its spawn's token cancels the request and
// stops the turn the spawn owns, and leaves the worker's session running:
// the steer in that turn is sent again as for any Stop of a turn.
func TestARequestCancelResendsAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	for _, p := range steerProviders {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			worker := p.steer(t, f.app)
			token := seedSpawn(t, f, worker.ID, true)

			report, err := f.adapter().Cancel(t.Context(), f.callerIdentity(), threadtools.CancelCall{Token: token})
			if err != nil || report.Effect != threadtools.EffectInterrupted {
				t.Fatalf("Cancel = %+v, %v; want the spawn's turn interrupted", report, err)
			}

			assertSentAgainOnce(t, f.app, worker)
		})
	}
}

// A Stop of a send's row in the Agents tray cancels that request and stops
// the turn it owns, and leaves the thread, which the caller did not spawn,
// running: the steer in that turn is sent again as for any Stop of a turn.
func TestATraySendStopResendsAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	for _, p := range steerProviders {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			target := p.steer(t, f.app)
			token := seedRequest(t, f, store.ThreadRequestSend, target.ID, true)

			stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, token)
			if err != nil || stop.Outcome != threadAgentStopped || !stop.Interrupted {
				t.Fatalf("StopThreadAgentRow = %+v, %v; want the send's turn interrupted", stop, err)
			}

			assertSentAgainOnce(t, f.app, target)
		})
	}
}

// A delete closes a thread's admission before it knows it will delete it.
// The composer's Stop in that window ends only the turn: if the delete is
// then refused, the session lives on, so the steer is sent again as for any
// Stop of a turn, and is not left pending with nothing to settle it.
func TestATurnStopDuringARefusedDeleteResendsAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	thread := steerIntoRunningCodexTurn(t, f.app)

	var stopErr error
	var once sync.Once
	f.app.deleteVerifiedForTest = func(id string) {
		once.Do(func() { stopErr = f.app.InterruptTurn(id, nil) })
	}
	refused := errors.New("refused at the verify")
	if _, err := f.app.deleteThreads(deleteRequest{
		seeds:    []string{thread.ID},
		verified: func([]store.DeleteMember) error { return refused },
	}); !errors.Is(err, refused) {
		t.Fatalf("deleteThreads = %v, want it refused at its verify", err)
	}
	if stopErr != nil {
		t.Fatalf("InterruptTurn during the delete: %v", stopErr)
	}

	assertSentAgainOnce(t, f.app, thread)
}

// A Stop of a worker's row whose spawn is held for the worker's rest, with a
// newer request owning the worker's running turn, answers the spawn as the
// user's Stop of it and wakes its caller: every request on the worker
// settles cancelled before the one interrupt, so the end of the cut turn
// does not settle the spawn first as the turn's stop. The gate holds the
// spawn's cancel, should the Stop make it after it cut the turn, until the
// end of the cut turn has been read.
func TestAWorkerStopAnswersAHeldSpawnWhenANewerRequestOwnsTheTurn(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	a := f.app
	wireLog := filepath.Join(t.TempDir(), "wire.log")
	attachFileAccountStoresForTest(t, a)
	if _, err := a.settings.Update(map[string]any{"agyBinaryPath": holdingAgyBinary(t, wireLog)}); err != nil {
		t.Fatal(err)
	}
	worker, err := createTestThread(t, a, string(provider.Agy), t.TempDir(), "gemini-3.1-pro-high", "chat")
	if err != nil {
		t.Fatal(err)
	}
	a.triageRouter().SetFlushDispatcher(a.enqueueFlushDispatch)
	lastTurn := func() store.Turn {
		turns, err := a.store.ListRecentTurns(worker.ID, 1)
		if err != nil || len(turns) != 1 {
			return store.Turn{TurnIndex: -1}
		}
		return turns[0]
	}
	if _, err := a.SendMessageWithOptions(t.Context(), worker.ID, "the spawned job", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the spawn's turn to end", func() bool { return lastTurn().CompletedAt != nil })
	spawnTurn := lastTurn().TurnIndex
	if _, err := a.SendMessageWithOptions(t.Context(), worker.ID, "please hold the newer job", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the newer turn to open", func() bool {
		turn := lastTurn()
		return turn.TurnIndex > spawnTurn && turn.CompletedAt == nil
	})
	newerTurn := lastTurn().TurnIndex
	f.holdCallerTurn(t)

	now := time.Now().UnixMilli()
	spawn := seedRunningRequest(t, f, store.ThreadRequestSpawn, worker.ID, spawnTurn, now)
	a.holdReceiptGate(worker.ID, spawn, spawnTurn, spawnTurn)
	send := seedRunningRequest(t, f, store.ThreadRequestSend, worker.ID, newerTurn, now+1)

	read := make(chan struct{})
	var readOnce sync.Once
	a.receiptSettledOnTurnEndForTest = func(_, token string) {
		if token == spawn {
			readOnce.Do(func() { close(read) })
		}
	}
	a.cancelReadForTest = func(token string) {
		if token != spawn {
			return
		}
		raw, err := os.ReadFile(wireLog)
		if err != nil {
			t.Errorf("read the worker's wire log at the spawn's cancel: %v", err)
			return
		}
		if !strings.Contains(string(raw), `"method":"session/cancel"`) {
			return
		}
		select {
		case <-read:
		case <-time.After(10 * time.Second):
			t.Error("the spawn's cancel ran before the cut turn's end was read")
		}
	}

	stop, err := a.StopThreadAgentRow(t.Context(), f.caller.ID, spawn)
	if err != nil || stop.Outcome != threadAgentStopped || len(stop.Failures) != 0 {
		t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
	}

	for _, token := range []string{spawn, send} {
		row := f.request(t, token)
		if row.State != store.ThreadRequestCancelled || string(row.Answer) != threadRequestUserStop {
			t.Errorf("%s settled %s with %q, want cancelled with %q", token, row.State, row.Answer, threadRequestUserStop)
		}
	}
	waitfor.Until(t, "the spawn's wake to reach its caller", func() bool { return f.request(t, spawn).DeliveredAt != 0 })
	if row := f.request(t, spawn); row.DeliveredHow != store.ThreadWakeQueued {
		t.Errorf("the spawn's wake was delivered %q, want queued for its caller", row.DeliveredHow)
	}
	woken := false
	for _, row := range durableQueueRows(t, a, f.caller.ID) {
		var payload flushqueue.Payload
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			t.Fatalf("decode wake payload: %v", err)
		}
		if payload.OriginThread == nil || payload.OriginThread.Facts == nil {
			continue
		}
		facts := payload.OriginThread.Facts
		if slices.Contains(facts.Tokens, spawn) {
			woken = true
			if facts.Outcome != threadtools.WakeCancelled || !strings.Contains(facts.BodyOf(row.Message), threadRequestUserStop) {
				t.Errorf("the spawn's wake = %+v %q, want it cancelled with %q", facts, row.Message, threadRequestUserStop)
			}
		}
	}
	if !woken {
		t.Error("no wake in the caller's queue names the spawn")
	}
	raw, err := os.ReadFile(wireLog)
	if err != nil {
		t.Fatalf("read the worker's wire log: %v", err)
	}
	if n := strings.Count(string(raw), `"method":"session/cancel"`); n != 1 {
		t.Errorf("the Stop interrupted the worker %d times, want once", n)
	}
	if _, live := a.sessionManager().get(worker.ID); live {
		t.Error("the stopped worker still has a session")
	}
}

// seedRunningRequest records a request of kind from the fixture's caller to
// target, created at createdAt, its message read by target's turn turn as
// that turn's own, and its caller to be woken when it settles.
func seedRunningRequest(t *testing.T, f *requestFixture, kind, target string, turn int, createdAt int64) string {
	t.Helper()
	token := kind + "-" + uuid.NewString()
	if err := f.app.store.InsertThreadRequest(store.ThreadRequest{
		Token: token, CallerThreadID: f.caller.ID, Kind: kind, TargetThreadID: target, Notify: true,
		State: store.ThreadRequestAccepted, CreatedAt: createdAt, UpdatedAt: createdAt,
	}); err != nil {
		t.Fatalf("InsertThreadRequest: %v", err)
	}
	if _, _, err := f.app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: token, OwnerDeviceID: threadReceiptLocalOwner, SourceThreadID: f.caller.ID,
		Kind: kind, TargetThreadID: target, CreatedAt: createdAt,
	}); err != nil {
		t.Fatalf("AcceptThreadRequestReceipt: %v", err)
	}
	if bound, err := f.app.store.BindThreadReceiptTurn(token, "u:"+token, threadRequestTurnKey(target, turn), true); err != nil || !bound {
		t.Fatalf("BindThreadReceiptTurn = %v, %v", bound, err)
	}
	f.app.noteReceiptRunning(target, token, testSessionToken(f.app, target))
	return token
}

// A person's Stop in the worker's composer that lands while a Stop of the
// worker's row is bringing it to rest, after the requests on it settled and
// before its session ends, stops only the turn, as the composer's Stop
// does: the steer goes out again as a new turn, and the rest then cuts that
// turn and ends the session. The provider never confirmed the resend,
// so the steered text goes back to the worker’s draft.
func TestAComposerStopDuringAWorkerStopKeepsTheSteer(t *testing.T) {
	t.Parallel()
	for _, p := range steerProviders {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			worker := p.steer(t, f.app)
			token := seedSpawn(t, f, worker.ID, true)
			var stopErr error
			f.app.restSettledForTest = func(threadID string) {
				if threadID == worker.ID {
					stopErr = f.app.InterruptTurn(threadID, nil)
				}
			}

			stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, token)
			if err != nil || stop.Outcome != threadAgentStopped || len(stop.Failures) != 0 {
				t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
			}
			if stopErr != nil {
				t.Fatalf("InterruptTurn during the rest: %v", stopErr)
			}

			if _, live := f.app.sessionManager().get(worker.ID); live {
				t.Fatal("the stopped worker still has a session")
			}
			if again := worker.sentAgain(t); again != 1 {
				t.Fatalf("the composer's Stop sent the steer again %d times, want once", again)
			}
			if n := worker.interrupts(t); n != 2 {
				t.Errorf("interrupts = %d, want the composer's and the rest's", n)
			}
			if a := f.app; a.triageRouter().HasPendingSendForThread(worker.ID) {
				t.Error("the steer's pending send outlived the session")
			}
			items, err := f.app.store.ListItems(worker.ID)
			if err != nil {
				t.Fatalf("ListItems: %v", err)
			}
			rows := 0
			for _, item := range items {
				if item.Role == "user" && strings.Contains(item.Summary, steerText) {
					rows++
				}
			}
			if rows != 0 || !draftHolds(t, f.app, worker.ID) {
				t.Errorf("the unconfirmed steer should be in the draft alone, found %d timeline rows", rows)
			}
		})
	}
}

// A worker that answers its spawn while a person's Stop of the spawn is
// bringing it to rest, after the Stop found the spawn open and before the
// rest cancels the requests on it, keeps its answer: the Stop is then one of
// a worker that outlived its spawn, and the spawner is told once that the
// user stopped it.
func TestAWorkerThatAnswersDuringItsStopTellsTheSpawnerOnce(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerTurn(t)
	f.mockClaudeHoldingTheTurn(t, "working")
	ack := f.runningRequest(t, "deploy it and keep watching")
	const answer = "Deployed; still watching."
	var replyErr error
	replied := false
	f.app.restRunsListedForTest = func([]store.WorkItem) {
		if replied {
			return
		}
		replied = true
		_, replyErr = f.adapter().Reply(context.Background(), f.targetIdentity(t, ack.ThreadID), threadtools.ReplyCall{Token: ack.Token, Text: answer})
	}

	stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, ack.Token)
	if !replied || replyErr != nil {
		t.Fatalf("the worker's reply during the rest: ran %v, %v", replied, replyErr)
	}
	if err != nil || stop.Outcome != threadAgentStopped || len(stop.Failures) != 0 {
		t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
	}
	if row := f.request(t, ack.Token); row.State != store.ThreadRequestReplied || string(row.Answer) != answer {
		t.Errorf("the spawn = %s %q, want the worker's reply %q", row.State, row.Answer, answer)
	}
	if got := workerStoppedMessages(t, f.app, f.caller.ID, ack.Token); got != 1 {
		t.Errorf("the spawner was told %d times that the user stopped its worker, want once", got)
	}
}

// A Stop All pressed while a Stop's rest is under way, after the worker
// answered, stops the same stopping of the worker: the spawner is told once,
// whichever Stop finishes first.
func TestAStopAllDuringAStopOfAWorkerThatAnsweredTellsTheSpawnerOnce(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.holdCallerTurn(t)
	f.mockClaudeHoldingTheTurn(t, "working")
	ack := f.runningRequest(t, "deploy it and keep watching")
	var replyErr, stopAllErr error
	replied := false
	f.app.restRunsListedForTest = func([]store.WorkItem) {
		if replied {
			return
		}
		replied = true
		if _, replyErr = f.adapter().Reply(context.Background(), f.targetIdentity(t, ack.ThreadID), threadtools.ReplyCall{Token: ack.Token, Text: "Deployed; still watching."}); replyErr != nil {
			return
		}
		_, stopAllErr = f.app.StopThreadAgentRows(context.Background(), f.caller.ID)
	}

	stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, ack.Token)
	if !replied || replyErr != nil || stopAllErr != nil {
		t.Fatalf("the reply and the Stop All during the rest: ran %v, %v, %v", replied, replyErr, stopAllErr)
	}
	if err != nil || len(stop.Failures) != 0 {
		t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
	}
	if got := workerStoppedMessages(t, f.app, f.caller.ID, ack.Token); got != 1 {
		t.Errorf("the spawner was told %d times that the user stopped its worker, want once", got)
	}
}

// Turning assistants off ends the calls the thread's turn parked on its own
// requests, as the interrupt of a request's turn on it did: the turn is cut
// with the session, and a wait left behind would hold the answer it waited
// on until it ran out.
func TestAnAssistantPauseEndsTheCallsItsTurnParked(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.mockClaudeHoldingTheTurn(t, "working")
	assistant := steerIntoRunningCodexTurn(t, f.app)
	seedRunningRequest(t, f, store.ThreadRequestSend, assistant.ID, f.app.triageRouter().OpenTurnIndex(assistant.ID), time.Now().UnixMilli())
	other := f.plainThread(t)
	caller := f.targetIdentity(t, assistant.ID)
	tokens := make(chan string, 1)
	f.app.requestAckForTest = func(token string) { tokens <- token }
	done := make(chan error, 1)
	go func() {
		_, err := f.adapter().Send(context.Background(), caller, threadtools.SendCall{ThreadID: other.ID, Message: "when you can", WaitSeconds: 600})
		done <- err
	}()
	var token string
	select {
	case token = <-tokens:
	case err := <-done:
		t.Fatalf("Send returned before it parked: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Send never reached its wait")
	}
	waitUntil(t, 10*time.Second, func() bool { return f.app.parkedOn(token) })

	if failures := f.app.pauseAssistantThread(assistant.ID); len(failures) != 0 {
		t.Fatalf("pauseAssistantThread: %v", failures)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the call the turn parked outlived the pause")
	}
	if f.app.parkedOn(token) {
		t.Error("the token still reads as held after the pause")
	}
}

// mixedRequests gives the fixture's caller a worker it spawned, whose turn
// is running, with three open requests on it from the caller, each asking
// to be woken: the spawn, bound to the running turn as its own; a send whose
// message is still queued; and a send held for the worker's rest. The
// caller's wakes stay in its queue.
func mixedRequests(t *testing.T, f *requestFixture) (worker string, requests map[string]string) {
	t.Helper()
	f.holdCallerTurn(t)
	f.mockClaudeHoldingTheTurn(t, "working")
	spawn := f.runningRequest(t, "work on it")
	worker = spawn.ThreadID
	a := f.app
	a.triageRouter().SetFlushDispatcher(func(threadID string, items []triage.QueuedFlushItem) {
		if threadID != f.caller.ID && threadID != worker {
			a.enqueueFlushDispatch(threadID, items)
		}
	})
	queued, err := f.adapter().Send(t.Context(), f.callerIdentity(), threadtools.SendCall{ThreadID: worker, Message: "and this", Notify: true})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if receipt := f.receipt(t, queued.Token); receipt.State != store.ThreadReceiptAccepted {
		t.Fatalf("the queued send's receipt is %s, want it accepted", receipt.State)
	}
	open := a.triageRouter().OpenTurnIndex(worker)
	held := seedRunningRequest(t, f, store.ThreadRequestSend, worker, open, time.Now().UnixMilli())
	a.holdReceiptGate(worker, held, open, open)
	return worker, map[string]string{"bound": spawn.Token, "queued": queued.Token, "held": held}
}

// wakeFor is the caller's queued wake that names token, with its facts.
func wakeFor(t *testing.T, a *App, callerID, token string) (store.FlushQueueItem, *threadtools.MessageFacts, bool) {
	t.Helper()
	for _, row := range durableQueueRows(t, a, callerID) {
		var payload flushqueue.Payload
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			t.Fatalf("decode the payload of %s: %v", row.SendID, err)
		}
		if payload.OriginThread != nil && payload.OriginThread.Facts != nil && slices.Contains(payload.OriginThread.Facts.Tokens, token) {
			return row, payload.OriginThread.Facts, true
		}
	}
	return store.FlushQueueItem{}, nil, false
}

// Every stop that ends a worker's session settles each open request on it
// cancelled with that stop's answer before it cuts the turn: one queued,
// one bound to the running turn and one held for the worker's rest. Each
// caller is woken as it asked, with the real wake naming the request,
// except where the stop disarms the wake: an agent's thread_cancel of a
// thread it spawned disarms its own spawn's, since the agent stopped it.
func TestAStopThatEndsASessionSettlesEachKindOfRequestOnIt(t *testing.T) {
	t.Parallel()
	byThread := func(f *requestFixture) string { return threadRestStop(f.caller.Title, f.caller.ID, "").answer }
	entries := []struct {
		name     string
		stop     func(t *testing.T, f *requestFixture, worker string, requests map[string]string)
		answer   func(f *requestFixture) string
		disarmed []string
	}{
		{"tray Stop", func(t *testing.T, f *requestFixture, _ string, requests map[string]string) {
			if stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, requests["bound"]); err != nil || len(stop.Failures) != 0 {
				t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
			}
		}, func(*requestFixture) string { return threadRequestUserStop }, nil},
		{"Stop All", func(t *testing.T, f *requestFixture, _ string, _ map[string]string) {
			stops, err := f.app.StopThreadAgentRows(t.Context(), f.caller.ID)
			if err != nil {
				t.Fatalf("StopThreadAgentRows: %v", err)
			}
			for _, stop := range stops {
				if len(stop.Failures) != 0 {
					t.Fatalf("StopThreadAgentRows = %+v", stops)
				}
			}
		}, func(*requestFixture) string { return threadRequestUserStop }, nil},
		{"thread_cancel by thread id", func(t *testing.T, f *requestFixture, worker string, _ map[string]string) {
			if _, err := f.adapter().Cancel(t.Context(), f.callerIdentity(), threadtools.CancelCall{ThreadID: worker}); err != nil {
				t.Fatalf("Cancel by thread id: %v", err)
			}
		}, byThread, []string{"bound"}},
		{"assistants off", func(t *testing.T, f *requestFixture, worker string, _ map[string]string) {
			if failures := f.app.pauseAssistantThread(worker); len(failures) != 0 {
				t.Fatalf("pauseAssistantThread: %v", failures)
			}
		}, func(*requestFixture) string { return assistantsOffStop().answer }, nil},
	}
	for _, entry := range entries {
		t.Run(entry.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			worker, requests := mixedRequests(t, f)

			entry.stop(t, f, worker, requests)

			if _, live := f.app.sessionManager().get(worker); live {
				t.Fatal("the worker still has a session")
			}
			answer := entry.answer(f)
			for kind, token := range requests {
				row := f.request(t, token)
				if row.State != store.ThreadRequestCancelled || string(row.Answer) != answer {
					t.Errorf("%s request settled %s with %q, want cancelled with %q", kind, row.State, row.Answer, answer)
				}
				if slices.Contains(entry.disarmed, kind) {
					if _, _, woken := wakeFor(t, f.app, f.caller.ID, token); woken || row.Notify || row.DeliveredAt != 0 {
						t.Errorf("%s request: woken %v, notify %v, delivered at %d; want its wake disarmed", kind, woken, row.Notify, row.DeliveredAt)
					}
					continue
				}
				waitfor.Until(t, kind+" request's wake", func() bool { return f.request(t, token).DeliveredAt != 0 })
				wake, facts, woken := wakeFor(t, f.app, f.caller.ID, token)
				if !woken {
					t.Errorf("no wake in the caller's queue names the %s request", kind)
					continue
				}
				if facts.Outcome != threadtools.WakeCancelled || !strings.Contains(facts.BodyOf(wake.Message), answer) {
					t.Errorf("the %s request's wake = %+v %q, want it cancelled with %q", kind, facts, wake.Message, answer)
				}
			}
			if queued := queuedSendIDsOf(t, f.app, worker, threadRequestSendIDPrefix); len(queued) != 0 {
				t.Errorf("the worker still queues %q, want the queued send taken back", queued)
			}
		})
	}
}

// steerIntoRunningClaudeTurn gives a new Claude thread a live session with a
// turn running and steers steerText into it. Claude never confirms it, and
// acks each interrupt, which interrupts counts; sentAgain counts the user
// messages carrying the steer written to Claude after the first.
func steerIntoRunningClaudeTurn(t *testing.T, a *App) steeredThread {
	t.Helper()
	thread := testThread("steer-" + uuid.NewString())
	thread.Provider = string(provider.Claude)
	thread.WorkspacePath = t.TempDir()
	if err := a.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	dir := t.TempDir()
	stdinLog, interruptLog := filepath.Join(dir, "stdin.log"), filepath.Join(dir, "interrupts.log")
	sess, err := claude.NewSession(context.Background(), thread.ID,
		claude.Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Cleanup: claude.CleanupDays(0),
			Binary: writeClaudeStdinAndInterruptRecorder(t, stdinLog, interruptLog), WorkDir: thread.WorkspacePath},
		func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("claude.NewSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	a.sessionManager().put(thread.ID, session{
		Provider: string(provider.Claude), Token: thread.ID + "-session", Claude: sess,
		Liveness: newSessionLiveness(time.Now()),
	})
	if err := a.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: thread.ID, TurnID: "active-turn", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("turn start: %v", err)
	}
	dispatchThroughWorker(t, a, thread.ID, []triage.QueuedFlushItem{
		{ID: "queue:steered", Message: steerText, Payload: json.RawMessage(`{}`)},
	})
	waitForRecordedUserEnvelopes(t, stdinLog, 1)
	requireUnconfirmedSteer(t, a, thread.ID)
	return steeredThread{Thread: thread, sentAgain: func(t *testing.T) int {
		count := 0
		for _, envelope := range recordedUserEnvelopes(t, stdinLog) {
			if text, _ := envelopeText(t, envelope); strings.Contains(text, steerText) {
				count++
			}
		}
		return count - 1
	}, interrupts: func(t *testing.T) int {
		raw, err := os.ReadFile(interruptLog)
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		if err != nil {
			t.Fatalf("read the interrupt log: %v", err)
		}
		return strings.Count(string(raw), "\n")
	}}
}

// writeClaudeStdinAndInterruptRecorder writes a fake Claude CLI that logs
// every line it reads to stdinLog, and each interrupt to interruptLog, which
// it acks.
func writeClaudeStdinAndInterruptRecorder(t *testing.T, stdinLog, interruptLog string) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
set -u
while IFS= read -r line; do
    printf '%%s\n' "$line" >> %s
    case "$line" in
        *'"subtype":"interrupt"'*)
            printf '%%s\n' "$line" >> %s
            reqid=$(printf '%%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
            printf '{"type":"control_response","response":{"subtype":"success","request_id":"%%s","response":{}}}\n' "$reqid"
            ;;
    esac
done
`, stringsx.ShellQuote(stdinLog), stringsx.ShellQuote(interruptLog))
	path := filepath.Join(t.TempDir(), "claude-stdin-recorder.sh")
	mockexec.Write(t, path, script)
	return path
}

// Claude takes a message sent during a turn without confirming it, and its
// row is written quietly; an interrupt shows that row in the timeline. A Stop
// of the worker from the Agents tray then gives the message back to the
// worker's composer exactly once: its row goes, and nothing of it stays
// queued, durable or pending.
func TestAWorkerStopGivesAClaudeMessageBackToTheComposerOnce(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	worker := steerIntoRunningClaudeTurn(t, f.app)
	token := seedSpawn(t, f, worker.ID, true)

	stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, token)
	if err != nil || stop.Outcome != threadAgentStopped || len(stop.Failures) != 0 {
		t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
	}

	assertEndedWithoutResend(t, f.app, worker)
	requireDraft(t, f.app, worker.ID, steerText)
	if rows := durableQueueRows(t, f.app, worker.ID); len(rows) != 0 {
		t.Errorf("durable queue after the Stop = %+v, want none", rows)
	}
}
