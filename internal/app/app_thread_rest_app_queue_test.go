package app

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/workflow/wake"
)

// A Stop from outside a thread gives the person's queued text back to its
// composer, and nothing the app queued beside it: a workflow run's wake and
// the message that continues a thread after a usage limit are dropped, as
// the Stop dropped them before it gave the person's text back, and the run
// is not told its wake was delivered.
func TestAStopGivesBackOnlyWhatThePersonQueued(t *testing.T) {
	t.Parallel()
	stops := []struct {
		name string
		stop func(t *testing.T, f *requestFixture, child threadtools.RequestAck)
	}{
		{"tray Stop", func(t *testing.T, f *requestFixture, child threadtools.RequestAck) {
			if stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, child.Token); err != nil || len(stop.Failures) != 0 {
				t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
			}
		}},
		{"thread_cancel by thread id", func(t *testing.T, f *requestFixture, child threadtools.RequestAck) {
			if _, err := f.adapter().Cancel(t.Context(), f.callerIdentity(), threadtools.CancelCall{ThreadID: child.ThreadID}); err != nil {
				t.Fatalf("Cancel by thread id: %v", err)
			}
		}},
	}
	for _, entry := range stops {
		t.Run(entry.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			f.mockClaudeHoldingTheTurn(t, "working")
			child := f.runningRequest(t, "lead the fix")
			if _, err := f.app.RegisterQueueItem(t.Context(), child.ThreadID, "my next step", SendMessageOptions{SendID: "person-next"}); err != nil {
				t.Fatalf("RegisterQueueItem: %v", err)
			}
			var told atomic.Bool
			if err := f.app.queueWorkflowWake(child.ThreadID, "release", wake.Message{Notice: wake.DataNotice, Data: "Phase build finished."}, func() { told.Store(true) }); err != nil {
				t.Fatalf("queueWorkflowWake: %v", err)
			}
			if err := f.app.continueAfterUsageLimit(t.Context(), child.ThreadID, nil, func() bool { return true }); err != nil {
				t.Fatalf("continueAfterUsageLimit: %v", err)
			}

			entry.stop(t, f, child)

			draft, err := f.app.GetDraft(child.ThreadID)
			if err != nil {
				t.Fatalf("GetDraft: %v", err)
			}
			if draft.Content != "my next step" {
				t.Errorf("composer = %q, want %q", draft.Content, "my next step")
			}
			if durable, memory := queuedSendIDs(t, f.app, child.ThreadID); len(durable)+len(memory) != 0 {
				t.Errorf("queued after the Stop: durable %q, memory %q; want none", durable, memory)
			}
			if told.Load() {
				t.Error("the run was told its wake was delivered")
			}
		})
	}
}

// The same holds for messages the provider was handed and had not
// confirmed when the Stop came, steered each alone or joined into one: the
// person's steer goes back to the composer, and a workflow run's wake
// steered beside it does not.
func TestAStopGivesBackOnlyThePersonsUnconfirmedSteer(t *testing.T) {
	t.Parallel()
	const wakeText = "Phase build finished."
	wakeAttribution := `"origin":"agent-wake","originWake":{"kind":"workflow","label":"release"}`
	joinedParts := fmt.Sprintf(`[{"sendId":"person-steer","bytes":%d},{"sendId":"workflow-wake:joined","bytes":%d,%s}]`,
		len(steerText), len(wakeText), wakeAttribution)
	cases := []struct {
		name  string
		items []triage.QueuedFlushItem
	}{
		{"each alone", []triage.QueuedFlushItem{
			{ID: "queue:person", Message: steerText, Payload: json.RawMessage(`{"sendId":"person-steer"}`)},
			{ID: "queue:wake", Message: wakeText, Payload: json.RawMessage(`{"sendId":"workflow-wake:steered",` + wakeAttribution + `}`)},
		}},
		{"joined", []triage.QueuedFlushItem{{
			ID: "queue:joined", Message: steerText + agentmeta.JoinSeparator + wakeText,
			Payload: json.RawMessage(`{"joinedSendIds":["person-steer","workflow-wake:joined"],"joinedParts":` + joinedParts + `}`),
		}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			worker := steerItemsIntoRunningCodexTurn(t, f.app, c.items...)
			token := seedSpawn(t, f, worker.ID, false)

			if stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, token); err != nil || len(stop.Failures) != 0 {
				t.Fatalf("StopThreadAgentRow = %+v, %v", stop, err)
			}

			assertEndedWithoutResend(t, f.app, worker)
			if !draftHolds(t, f.app, worker.ID) {
				t.Error("the composer does not hold the person's steer alone")
			}
		})
	}
}
