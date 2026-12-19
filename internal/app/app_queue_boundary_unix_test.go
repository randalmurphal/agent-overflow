//go:build unix

package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
)

// The mock holds the refusal until the test can pause the put-back at
// the thread mutation lock. Complete the turn on each side of that
// put-back. Both orders should send the message once after the refusal.
func TestHandoffQueueBoundaryOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                        string
		early, arrival, refuseAgain bool
	}{
		{name: "after return"},
		{name: "before return", early: true},
		{name: "arrival during write", arrival: true},
		{name: "persistent refusal", early: true, arrival: true, refuseAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, _ := newAppForFlushQueueRPC(t)
			thread := providerQueueReconcileThread(t, app, "flush-codex-not-steerable")

			now := time.Now().UnixMilli()
			if err := app.store.InsertTurn(store.Turn{
				TurnID: "turn-7", ThreadID: thread.ID, TurnIndex: 7, StartedAt: now,
			}); err != nil {
				t.Fatalf("InsertTurn: %v", err)
			}

			capture := filepath.Join(t.TempDir(), "requests.jsonl")
			codexSess := newProviderQueueSessionWith(t, thread, capture, codexQueueBinaryOpts{
				steerNotSteerable: true,
			})
			app.sessionManager().put(thread.ID, session{
				Provider: string(provider.Codex), Codex: codexSess, Token: "not-steerable",
			})
			toggle := steerRefusalTogglePath(capture)
			gate := toggle + ".gate"
			if err := syscall.Mkfifo(gate, 0600); err != nil {
				t.Fatal(err)
			}
			pipe, err := os.OpenFile(gate, os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			released := false
			defer func() {
				if !released {
					if _, err := pipe.WriteString("refuse\n"); err != nil {
						t.Error(err)
					}
				}
				if err := pipe.Close(); err != nil {
					t.Error(err)
				}
			}()
			app.triageRouter().MarkThreadActive(thread.ID, "not-steerable")
			emit := app.sessionEventHandler(thread.ID, "not-steerable", string(provider.Codex), "")
			_, err = app.RegisterQueueItem(context.Background(), thread.ID, "held for the review", SendMessageOptions{SendID: "probe-held"})
			if err != nil {
				t.Fatal(err)
			}
			if n := len(waitForSteerFrames(t, capture, 1)); n != 1 {
				t.Fatalf("sends %d", n)
			}
			router := app.triageRouter()
			if !router.HasPendingSendForThread(thread.ID) {
				t.Fatal("no pending send with mock waiting")
			}
			if tc.arrival {
				if _, err := app.RegisterQueueItem(context.Background(), thread.ID, "following message", SendMessageOptions{SendID: "probe-next"}); err != nil {
					t.Fatal(err)
				}
			}
			unlock := app.threadApplication().LockMutations(thread.ID)
			defer func() {
				if unlock != nil {
					unlock()
				}
			}()
			if _, err := pipe.WriteString("refuse\n"); err != nil {
				t.Fatal(err)
			}
			released = true
			waitfor.Until(t, "refusal removed pending send", func() bool { return !router.HasPendingSendForThread(thread.ID) })
			if err := os.Remove(gate); err != nil {
				t.Fatal(err)
			}
			if !tc.refuseAgain {
				if err := os.Remove(toggle); err != nil {
					t.Fatal(err)
				}
			}
			complete := func() {
				emit(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: thread.ID, TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}, Timestamp: time.Now()})
				if err := app.providerEvents.drain(thread.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.early {
				complete()
			}
			unlock()
			unlock = nil
			app.flushDispatch.wg.Wait()
			if tc.refuseAgain {
				durable, visible := queuedSendIDs(t, app, thread.ID)
				want := []string{"probe-held", "probe-next"}
				if !slices.Equal(durable, want) || !slices.Equal(visible, want) || router.HasPendingSendForThread(thread.ID) {
					t.Fatalf("refused again: durable %v, visible %v, want %v without pending echo", durable, visible, want)
				}
				if got := len(waitForSteerFrames(t, capture, 2)); got != 2 {
					t.Fatalf("got %d steers after one opportunity", got)
				}
				if err := os.Remove(toggle); err != nil {
					t.Fatal(err)
				}
			}
			if (!tc.early && !tc.arrival) || tc.refuseAgain {
				complete()
				app.flushDispatch.wg.Wait()
			}
			want := []string{"held for the review", "held for the review"}
			if tc.refuseAgain {
				want = append(want, "held for the review")
			}
			if tc.arrival {
				want = append(want, "following message")
			}
			var frames []string
			for _, s := range capturedFrames(t, capture) {
				if strings.Contains(s, `"method":"turn/steer"`) {
					frames = append(frames, s)
				}
			}
			if len(frames) != len(want) {
				t.Fatalf("steers %v, want %v", frames, want)
			}
			for i, msg := range want {
				if !strings.Contains(frames[i], msg) {
					t.Fatalf("steer %d = %s, want %s", i, frames[i], msg)
				}
			}
			assertNoProviderQueueWrite(t, capture)
			durable, visible := queuedSendIDs(t, app, thread.ID)
			if !router.HasPendingSendForThread(thread.ID) || len(durable)+len(visible) != 0 {
				t.Fatalf("expected only pending echo, durable %v visible %v", durable, visible)
			}
		})
	}
}
