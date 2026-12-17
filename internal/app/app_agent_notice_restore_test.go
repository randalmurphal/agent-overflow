package app

import (
	"context"
	"slices"
	"testing"

	"agent-overflow/internal/store"
	"github.com/google/uuid"
)

// queueWorkerStoppedNotice queues on the fixture's caller the message that
// tells it the user stopped a worker it spawned, and returns its send id.
func queueWorkerStoppedNotice(t *testing.T, f *requestFixture) string {
	t.Helper()
	spawn := store.ThreadRequest{
		Token: "spawn-" + uuid.NewString(), CallerThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn,
		TargetThreadID: uuid.NewString(), TargetThreadTitle: "Worker",
	}
	sendID := workerStoppedSendIDRoot + spawn.Token + ":1"
	result := ThreadAgentStop{}
	f.app.tellSpawnerOfUserStop(spawn, sendID, &result)
	if len(result.Failures) != 0 {
		t.Fatalf("tellSpawnerOfUserStop: %v", result.Failures)
	}
	f.app.waitAgentNoticeWork()
	return sendID
}

// The message that tells a spawner the user stopped its worker is the app's,
// not the person's: a restore gives the person's text beside it back to the
// composer and keeps the notice for the agent, queued for the thread's next
// start. That holds whether the notice was still queued or the provider was
// handed it joined with the person's text and never confirmed it.
func TestARestoreKeepsAWorkerStoppedNoticeOutOfTheComposer(t *testing.T) {
	t.Parallel()
	for _, dispatched := range []bool{false, true} {
		name := "queued"
		if dispatched {
			name = "unconfirmed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			f.app.setStartSessionFn(func(string) error { return nil })
			if _, err := f.app.RegisterQueueItem(context.Background(), f.caller.ID, "my own words", SendMessageOptions{SendID: "person-send"}); err != nil {
				t.Fatalf("RegisterQueueItem: %v", err)
			}
			notice := queueWorkerStoppedNotice(t, f)
			if dispatched {
				dispatchUnconfirmed(t, f)
			}

			f.app.restoreUnconfirmedQueueOnSessionDeath(f.caller.ID)

			requireDraft(t, f.app, f.caller.ID, "my own words")
			if queued := queuedSendIDsOf(t, f.app, f.caller.ID, ""); !slices.Equal(queued, []string{notice}) {
				t.Fatalf("queued after the restore = %q, want the notice alone", queued)
			}
		})
	}
}

// The boot gives back what was queued at quit the same way: the person's
// text goes to the composer, and the notice is queued again for the thread's
// next start.
func TestTheBootKeepsAWorkerStoppedNoticeOutOfTheComposer(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.app.setStartSessionFn(func(string) error { return nil })
	if _, err := f.app.RegisterQueueItem(context.Background(), f.caller.ID, "my own words", SendMessageOptions{SendID: "person-send"}); err != nil {
		t.Fatalf("RegisterQueueItem: %v", err)
	}
	notice := queueWorkerStoppedNotice(t, f)

	after := f.restart(t)
	after.app.restoreDurableFlushQueueAtBoot()
	after.app.waitAgentNoticeWork()

	requireDraft(t, after.app, f.caller.ID, "my own words")
	if queued := queuedSendIDsOf(t, after.app, f.caller.ID, ""); !slices.Equal(queued, []string{notice}) {
		t.Fatalf("queued after the boot = %q, want the notice alone", queued)
	}
}
