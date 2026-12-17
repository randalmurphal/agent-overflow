package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"
	"github.com/google/uuid"
)

// queueWorkerStoppedNotice queues on the fixture's caller the message that
// tells it the user stopped a worker it spawned, and returns its send id.
func queueWorkerStoppedNotice(t *testing.T, f *requestFixture) string {
	t.Helper()
	return queueWorkerStoppedNoticeOn(t, f, f.caller.ID, uuid.NewString())
}

// queueWorkerStoppedNoticeOn queues on spawner the message that tells it
// the user stopped worker, as a Stop of a worker that outlived its spawn
// does (tellSpawnerOfUserStop), and returns its send id.
func queueWorkerStoppedNoticeOn(t *testing.T, f *requestFixture, spawner, worker string) string {
	t.Helper()
	spawn := store.ThreadRequest{
		Token: "spawn-" + uuid.NewString(), CallerThreadID: spawner, Kind: store.ThreadRequestSpawn,
		TargetThreadID: worker, TargetThreadTitle: "Worker",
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
// composer and drops the notice, as a session end drops a wake. That holds
// whether the notice was still queued or the provider was handed it joined
// with the person's text and never confirmed it.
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
			queueWorkerStoppedNotice(t, f)
			if dispatched {
				dispatchUnconfirmed(t, f)
			}

			f.app.restoreUnconfirmedQueueOnSessionDeath(f.caller.ID)

			requireDraft(t, f.app, f.caller.ID, "my own words")
			if durable, memory := queuedSendIDs(t, f.app, f.caller.ID); len(durable)+len(memory) != 0 {
				t.Fatalf("queued after the restore: durable %q, memory %q; want none", durable, memory)
			}
		})
	}
}

// The boot gives back what was queued at quit, or written and unconfirmed,
// the same way: the person's text goes to the composer, and the notice is
// dropped.
func TestTheBootKeepsAWorkerStoppedNoticeOutOfTheComposer(t *testing.T) {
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
			if dispatched {
				seedUnconfirmedJoinWithNotice(t, f)
			} else {
				if _, err := f.app.RegisterQueueItem(context.Background(), f.caller.ID, "my own words", SendMessageOptions{SendID: "person-send"}); err != nil {
					t.Fatalf("RegisterQueueItem: %v", err)
				}
				queueWorkerStoppedNotice(t, f)
			}

			after := f.restart(t)
			after.app.restoreDurableFlushQueueAtBoot()
			after.app.waitAgentNoticeWork()

			requireDraft(t, after.app, f.caller.ID, "my own words")
			if durable, memory := queuedSendIDs(t, after.app, f.caller.ID); len(durable)+len(memory) != 0 {
				t.Fatalf("queued after the boot: durable %q, memory %q; want none", durable, memory)
			}
		})
	}
}

// A worker whose only leftover at a restart is the notice that the user
// stopped a worker it spawned comes to rest at the boot, so the request that
// spawned it settles: the notice is dropped, not held for a start nothing
// makes. P spawns W, W spawns C, C finishes, the user stops C, W's session
// cannot take the notice in, and the app restarts.
func TestAWorkerLeftOnlyAStopNoticeRestsAfterARestart(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	f.watchAgentRows()
	f.holdCallerSession()
	workerGate := filepath.Join(t.TempDir(), "worker")
	installMockClaudeTurns(t, f.app, [][]string{gatedTurn(workerGate, "Started a helper.")})
	ack := f.spawnWorker(t, "run the board")
	f.awaitTurnRunning(t, ack.Token)
	// Nothing W is sent reaches its session.
	caller, worker := f.caller.ID, ack.ThreadID
	f.app.triageRouter().SetFlushDispatcher(func(threadID string, items []triage.QueuedFlushItem) {
		if threadID != caller && threadID != worker {
			f.app.enqueueFlushDispatch(threadID, items)
		}
	})
	// C's session runs a turn of its own that is not held.
	installMockClaudeTurns(t, f.app, [][]string{echoedTurn("helper", "Helper done.")})
	helper, err := f.adapter().Spawn(t.Context(), f.targetIdentity(t, ack.ThreadID), threadtools.SpawnCall{Prompt: "help", Notify: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	// C finishes before the restart, and its answer waits on W's queue,
	// which the boot gives back to C's request. The first run keeps running
	// beside the restarted one, so an answer it queued after the boot would
	// be a second leftover that no restart leaves.
	f.awaitRequestState(t, helper.Token, store.ThreadRequestFinished)
	answer := threadWakeSendID(helper.Token)
	waitUntil(t, 20*time.Second, func() bool {
		return slices.ContainsFunc(durableQueueRows(t, f.app, worker), func(row store.FlushQueueItem) bool { return row.SendID == answer })
	})
	queueWorkerStoppedNoticeOn(t, f, worker, helper.ThreadID)
	release(t, workerGate)
	f.awaitRestHold(t, ack)

	after := f.restart(t)
	after.watchAgentRows()
	after.app.restoreDurableFlushQueueAtBoot()
	after.app.sweepThreadRequestsAtBoot()
	after.app.recoverRestAtBoot()
	row := after.awaitRequestState(t, ack.Token, store.ThreadRequestFinished)
	if string(row.Answer) != "Started a helper." {
		t.Fatalf("settled %+v; want the worker's last message", row)
	}
	if durable, memory := queuedSendIDs(t, after.app, worker); len(durable)+len(memory) != 0 {
		t.Fatalf("queued on the worker after the boot: durable %q, memory %q; want none", durable, memory)
	}
	requireDraft(t, after.app, worker, "")
}

// seedUnconfirmedJoinWithNotice records on the fixture's caller what a quit
// leaves of a person's message joined with a worker-stopped notice that the
// CLI was written and never confirmed: the joined row, unconfirmed, in the
// thread's last turn.
func seedUnconfirmedJoinWithNotice(t *testing.T, f *requestFixture) {
	t.Helper()
	const person, notice = "my own words", "The user stopped thread \"Worker\"."
	noticeID := workerStoppedSendIDRoot + "spawn-" + uuid.NewString() + ":1"
	meta, err := json.Marshal(map[string]any{
		"joinedSendIds": []string{"person-send", noticeID},
		"joinedParts": []agentmeta.JoinedPart{
			{SendID: "person-send", Bytes: len(person)},
			{SendID: noticeID, Bytes: len(notice), Origin: agentmeta.OriginApp},
		},
		"pendingFlush": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := f.app.store.AppendItem(store.Item{
		ID: "user:1:flush:1", ThreadID: f.caller.ID, TurnIndex: 1, Kind: "user_text", Role: "user", Status: "completed",
		Summary: person + agentmeta.JoinSeparator + notice, Meta: string(meta), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
}
