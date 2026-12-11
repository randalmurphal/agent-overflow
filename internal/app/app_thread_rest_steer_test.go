package app

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

// framesAfter returns the methods of the frames recorded after the first
// frame whose method is after.
func framesAfter(t *testing.T, capturePath, after string) []string {
	t.Helper()
	var methods []string
	seen := false
	for _, frame := range capturedFrames(t, capturePath) {
		var wire struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal([]byte(frame), &wire); err != nil {
			t.Fatalf("decode frame %q: %v", frame, err)
		}
		if seen {
			methods = append(methods, wire.Method)
		} else if wire.Method == after {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("no %s frame was written:\n%s", after, strings.Join(capturedFrames(t, capturePath), "\n"))
	}
	return methods
}

// steerIntoRunningCodexTurn gives thread a live Codex session with a turn
// running and steers text into it, leaving the steer unconfirmed. It returns
// the file of the request frames the session wrote.
func steerIntoRunningCodexTurn(t *testing.T, a *App, thread store.Thread, text string) string {
	t.Helper()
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
		{ID: "queue:steered", Message: text, Payload: json.RawMessage(`{}`)},
	})
	waitForSteerFrames(t, capture, 1)
	if !a.triageRouter().HasPendingSendForThread(thread.ID) {
		t.Fatal("the steer has no pending send; the test needs it unconfirmed when the stop lands")
	}
	return capture
}

// assertEndedWithoutResend checks that the stop ended thread's session and
// wrote no new turn after its interrupt, and that the steer left no pending
// send, no row in the timeline and nothing queued.
func assertEndedWithoutResend(t *testing.T, a *App, threadID, capture string) {
	t.Helper()
	if _, live := a.sessionManager().get(threadID); live {
		t.Fatal("the stopped thread still has a session")
	}
	if after := framesAfter(t, capture, "turn/interrupt"); slices.Contains(after, "turn/start") {
		t.Fatalf("a stop that ends the session sent the steer again as a new turn; frames after the interrupt: %v", after)
	}
	if a.triageRouter().HasPendingSendForThread(threadID) {
		t.Error("the steer's pending send outlived the session")
	}
	items, err := a.store.ListItems(threadID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	for _, item := range items {
		if item.Role == "user" {
			t.Errorf("the steer left a row in the timeline: %+v", item)
		}
	}
	if queued := a.triageRouter().QueuedFlushItems(threadID); len(queued) != 0 {
		t.Errorf("queued after the stop = %+v, want none", queued)
	}
}

// A Stop from the Agents tray ends the worker's session, so a message
// steered into its turn and not yet confirmed is not sent again as a new
// turn of the session the Stop is closing. It goes with the queue the
// teardown drops.
func TestAWorkerStopDoesNotResendAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	now := time.Now().UnixMilli()
	worker := store.Thread{
		ID: "steer-stop-worker", ProjectID: f.caller.ProjectID, Title: "worker",
		Provider: string(provider.Codex), WorkspacePath: t.TempDir(), CreatedAt: now, UpdatedAt: now,
	}
	if err := f.app.store.CreateThread(worker); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	const token = "steer-stop-spawn"
	if err := f.app.store.InsertThreadRequest(store.ThreadRequest{
		Token: token, CallerThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn, TargetThreadID: worker.ID,
		State: store.ThreadRequestAccepted, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("InsertThreadRequest: %v", err)
	}
	if _, _, err := f.app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
		Token: token, OwnerDeviceID: threadReceiptLocalOwner, SourceThreadID: f.caller.ID,
		Kind: store.ThreadRequestSpawn, TargetThreadID: worker.ID, CreatedAt: now,
	}); err != nil {
		t.Fatalf("AcceptThreadRequestReceipt: %v", err)
	}
	capture := steerIntoRunningCodexTurn(t, f.app, worker, "steered mid-turn")

	stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, token)
	if err != nil || stop.Outcome != threadAgentStopped || len(stop.Failures) != 0 {
		t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
	}

	assertEndedWithoutResend(t, f.app, worker.ID, capture)
	if draft, _, err := f.app.store.GetThreadDraft(worker.ID); err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	} else if strings.Contains(draft.Content, "steered mid-turn") {
		t.Errorf("the dropped steer went to the composer: %q", draft.Content)
	}
}

// Turning assistants off ends an assistant thread's session the same way,
// so its unconfirmed steer is not sent again either. It goes back to the
// composer, as the pause's teardown returns what was queued.
func TestAnAssistantPauseDoesNotResendAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := providerQueueReconcileThread(t, app, "steer-pause")
	capture := steerIntoRunningCodexTurn(t, app, thread, "steered mid-turn")

	if failures := app.pauseAssistantThread(thread.ID); len(failures) != 0 {
		t.Fatalf("pauseAssistantThread: %v", failures)
	}

	assertEndedWithoutResend(t, app, thread.ID, capture)
	draft, _, err := app.store.GetThreadDraft(thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDraft: %v", err)
	}
	if !strings.Contains(draft.Content, "steered mid-turn") {
		t.Errorf("composer after the pause = %q, want the steer back in it", draft.Content)
	}
}

// The composer's Stop ends only the turn, and the session stays: Codex
// discarded the steer at the interrupt, so it is sent again as a new turn.
func TestATurnStopResendsAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := providerQueueReconcileThread(t, app, "steer-turn-stop")
	capture := steerIntoRunningCodexTurn(t, app, thread, "steered mid-turn")

	if err := app.InterruptTurn(thread.ID, nil); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}

	if _, live := app.sessionManager().get(thread.ID); !live {
		t.Fatal("the turn's Stop ended the session")
	}
	if after := framesAfter(t, capture, "turn/interrupt"); !slices.Contains(after, "turn/start") {
		t.Fatalf("the turn's Stop did not send the steer again; frames after the interrupt: %v", after)
	}
	if got := codexTurnStartTexts(t, capture); len(got) != 1 || !strings.Contains(got[0], "steered mid-turn") {
		t.Fatalf("turn/start texts = %q, want the steer once", got)
	}
}

// A delete closes a thread's admission before it knows it will delete it.
// The composer's Stop in that window ends only the turn: if the delete is
// then refused, the session lives on, so the steer is sent again as for any
// Stop of a turn, and is not left pending with nothing to settle it.
func TestATurnStopDuringARefusedDeleteResendsAnUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	thread := providerQueueReconcileThread(t, app, "steer-refused-delete")
	capture := steerIntoRunningCodexTurn(t, app, thread, "steered mid-turn")

	var stopErr error
	var once sync.Once
	app.deleteVerifiedForTest = func(id string) {
		once.Do(func() { stopErr = app.InterruptTurn(id, nil) })
	}
	refused := errors.New("refused at the verify")
	if _, err := app.deleteThreads(deleteRequest{
		seeds:    []string{thread.ID},
		verified: func([]store.DeleteMember) error { return refused },
	}); !errors.Is(err, refused) {
		t.Fatalf("deleteThreads = %v, want it refused at its verify", err)
	}
	if stopErr != nil {
		t.Fatalf("InterruptTurn during the delete: %v", stopErr)
	}

	if _, live := app.sessionManager().get(thread.ID); !live {
		t.Fatal("the refused delete ended the session")
	}
	if got := codexTurnStartTexts(t, capture); len(got) != 1 || !strings.Contains(got[0], "steered mid-turn") {
		t.Fatalf("turn/start texts = %q, want the steer sent again once", got)
	}
}
