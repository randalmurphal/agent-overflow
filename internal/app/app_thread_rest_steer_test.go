package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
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
	// sentAgain; nil for a fake that never reports the cut turn's end,
	// after which a second interrupt is the rest's to send.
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
	dispatchThroughWorker(t, a, thread.ID, []triage.QueuedFlushItem{
		{ID: "queue:steered", Message: steerText, Payload: json.RawMessage(`{}`)},
	})
	waitForSteerFrames(t, capture, 1)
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
	if thread.interrupts != nil {
		if n := thread.interrupts(t); n != 1 {
			t.Errorf("a stop that ends the session interrupted the provider %d times, want once", n)
		}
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

// draftHolds reports whether the thread's composer holds the steer.
func draftHolds(t *testing.T, a *App, threadID string) bool {
	t.Helper()
	draft, _, err := a.store.GetThreadDraft(threadID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	return strings.Contains(draft.Content, steerText)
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
// a new turn of the session the Stop is closing: it goes with the queue the
// teardown drops. That holds when the spawn owns the running turn too, the
// worker's first prompt, whose cancel interrupts the turn before the rest.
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
				if draftHolds(t, f.app, worker.ID) {
					t.Error("the dropped steer went to the composer")
				}
			})
		}
	}
}

// An agent's thread_cancel by thread id of a thread it spawned brings that
// thread to rest, ending its session as a Stop in the Agents tray does: the
// unconfirmed steer is not sent again, and goes with the dropped queue.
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
				if draftHolds(t, f.app, worker.ID) {
					t.Error("the dropped steer went to the composer")
				}
			})
		}
	}
}

// Turning assistants off ends an assistant thread's session the same way,
// so its unconfirmed steer is not sent again either. It goes back to the
// composer, as the pause's teardown returns what was queued. That holds when
// a request on the thread owns the running turn too, whose cancel interrupts
// the turn before the session ends.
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
