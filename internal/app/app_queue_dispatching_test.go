package app

import (
	"testing"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/eventchan"
)

// A queued message's snapshot entry says whether the dispatch holds it
// (QueuedItem.Dispatching): the Agents rail lists an agent's message as
// incoming only while it waits, so one sent at once never shows there.

// queueAgentMessage queues an agent's message as a notice does, flushed at
// once when the thread has a live session, and returns its queue id.
func queueAgentMessage(t *testing.T, a *App, threadID string) string {
	t.Helper()
	item, err := a.registerQueueItem(threadID, "Look at the crash report", SendMessageOptions{SendID: workflowWakeSendIDRoot + entityid.New()}, injectedQueueOptions{
		preserveDraft: true, appWritten: true, noticeStarts: true, origin: agentmeta.OriginAgentWake,
	})
	if err != nil {
		t.Fatal(err)
	}
	return item.ID
}

// queueFrame is one published frame about id: a snapshot that lists it,
// with its mark, or the queue_flushed that names it.
type queueFrame struct {
	flushed     bool
	dispatching bool
}

func queueFramesFor(rec *emitRecorder, threadID, id string) []queueFrame {
	var out []queueFrame
	for _, call := range rec.snapshot() {
		switch call.Channel {
		case string(eventchan.ProviderQueueStateChanged):
			evt := call.Data.(QueueStateChangedEvent)
			for _, item := range evt.Items {
				if evt.ThreadID == threadID && item.ID == id {
					out = append(out, queueFrame{dispatching: item.Dispatching})
				}
			}
		case string(eventchan.ProviderQueueFlushed):
			evt := call.Data.(QueueFlushedEvent)
			for _, item := range evt.Items {
				if evt.ThreadID == threadID && item.QueueItemID == id {
					out = append(out, queueFrame{flushed: true})
				}
			}
		}
	}
	return out
}

func newDispatchingQueue(t *testing.T, steerOutcome string) (*codexQueue, *emitRecorder) {
	t.Helper()
	q := newCodexQueueSteering(t, steerOutcome)
	rec := &emitRecorder{}
	q.app.setTestEmitHook(rec.capture)
	return q, rec
}

// Sent into a running turn at once: every snapshot that lists the message
// marks it dispatching, and each comes before the queue_flushed that removes
// it.
func TestAMessageSentAtOnceIsNeverPublishedAsWaiting(t *testing.T) {
	t.Parallel()
	q, rec := newDispatchingQueue(t, "ok")
	id := queueAgentMessage(t, q.app, q.thread.ID)
	q.app.flushDispatch.wg.Wait()
	frames := queueFramesFor(rec, q.thread.ID, id)
	if len(frames) < 2 || !frames[len(frames)-1].flushed {
		t.Fatalf("frames = %+v, want snapshots then queue_flushed", frames)
	}
	for _, frame := range frames[:len(frames)-1] {
		if frame.flushed || !frame.dispatching {
			t.Fatalf("frames = %+v: a snapshot listed the message as waiting, or after its queue_flushed", frames)
		}
	}
}

// A dispatch that cannot send puts the message back to wait (a Codex review
// takes no input), and the snapshot that follows lists it as waiting.
func TestAMessageItsDispatchPutsBackIsPublishedAsWaiting(t *testing.T) {
	t.Parallel()
	q, rec := newDispatchingQueue(t, "not-steerable")
	id := queueAgentMessage(t, q.app, q.thread.ID)
	q.app.flushDispatch.wg.Wait()
	frames := queueFramesFor(rec, q.thread.ID, id)
	if len(frames) < 2 || !frames[0].dispatching {
		t.Fatalf("frames = %+v, want the handoff first", frames)
	}
	if last := frames[len(frames)-1]; last.flushed || last.dispatching {
		t.Fatalf("frames = %+v, want the put-back listed as waiting", frames)
	}
	if memory, durable := q.queued(t, id); !memory || !durable {
		t.Fatalf("the put-back message is queued = %v, durable = %v", memory, durable)
	}
}

// A notice for a thread with no session waits for the session its own start
// brings up, and is listed as waiting.
func TestANoticeWithoutASessionIsPublishedAsWaiting(t *testing.T) {
	t.Parallel()
	app, rec := newAppForFlushQueueRPC(t)
	thread := testThread("dispatching-no-session")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	id := queueAgentMessage(t, app, thread.ID)
	frames := queueFramesFor(rec, thread.ID, id)
	if len(frames) != 1 || frames[0].flushed || frames[0].dispatching {
		t.Fatalf("frames = %+v, want one snapshot listing it as waiting", frames)
	}
}
