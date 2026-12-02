package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

// TestRolloutObserverArmRacesCloseWithoutPanicOrLeak exercises concurrent
// armRolloutSubagentNotificationTail (both direct and via collabAsyncWG's
// registerChildMailboxTail) racing Session.Close(). Under -race, an unlatched
// rolloutObserverWG.Add(1) or waiting rolloutObserverWG before collabAsyncWG
// panics with WaitGroup reuse or triggers a data race.
func TestRolloutObserverArmRacesCloseWithoutPanicOrLeak(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const rootID = "root-race-thread"
	const childID = "child-race-thread"
	rootRollout := filepath.Join(dir, "rollout-2026-08-25T00-00-00-"+rootID+".jsonl")
	childRollout := filepath.Join(dir, "rollout-2026-08-25T00-00-00-"+childID+".jsonl")
	if err := os.WriteFile(rootRollout, nil, 0o644); err != nil {
		t.Fatalf("write root rollout: %v", err)
	}
	if err := os.WriteFile(childRollout, nil, 0o644); err != nil {
		t.Fatalf("write child rollout: %v", err)
	}

	for range 40 {
		ctx, cancel := context.WithCancel(context.Background())
		s := &Session{
			threadID: testThread,
			ctx:      ctx,
			readDone: make(chan struct{}),
			onEvent:  func(provider.ProviderEvent) {},
		}
		id := rootID
		s.codexThreadID.Store(&id)
		s.prepareRolloutSubagentNotificationTail(rootRollout)
		s.mu.Lock()
		s.collab.childParentByThread = map[string]string{childID: "spawn-1"}
		s.mu.Unlock()

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			s.armRolloutSubagentNotificationTail("direct race")
		}()
		go func() {
			defer wg.Done()
			<-start
			s.startCollabAsync(func() {
				s.registerChildMailboxTail(childID, childRollout)
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = s.Close()
		}()
		close(start)

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("concurrent armRolloutSubagentNotificationTail / Session.Close did not complete")
		}
		cancel()
	}
}

// TestQueueReconcileJoinedByCloseAndSuppressesPostCloseEmit verifies that:
//  1. startQueueReconcile runs on the session's joined async group and is
//     cancelled via readDone when Close() runs (even on a shared Conn whose
//     context is not cancelled).
//  2. No foreign-queue notification is emitted after Close() begins/returns.
func TestQueueReconcileJoinedByCloseAndSuppressesPostCloseEmit(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-q-close"
	fx := newConnFixture(t)
	fx.conn.recordInitialize(json.RawMessage(`{"userAgent":"codex_cli_rs/0.149.0 (test)"}`))
	fx.answer("thread/backgroundTerminals/clean", `{}`)
	fx.answer("thread/unsubscribe", func(_ json.RawMessage) any {
		go fx.feed(mustJSONLine(t, map[string]any{
			"jsonrpc": "2.0",
			"method":  "thread/closed",
			"params":  map[string]any{"threadId": providerThreadID},
		}))
		return map[string]any{}
	})

	var closed atomic.Bool
	var postCloseEvents atomic.Int32
	s := fx.session(testThread, providerThreadID, func(evt provider.ProviderEvent) {
		if closed.Load() && evt.Kind == provider.EventNotification {
			postCloseEvents.Add(1)
		}
	})
	// Shared Conn mode: Close() runs closeShared() and leaves s.ctx live,
	// so cancelling an in-flight QueueList depends on watching s.readDone.
	s.ownsConn = false
	s.threadQueueNative.Store(true)

	s.startQueueReconcile()
	// Hold thread/queue/list unanswered while Close() runs.
	reqID := fx.claimRequest()

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Session.Close() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		fx.respond(reqID, `{"data":[{"id":"foreign-1","clientUserMessageId":""}]}`)
		t.Fatal("Session.Close() blocked waiting on in-flight startQueueReconcile")
	}
	closed.Store(true)
	// A late response after Close() must not cause any post-close emit.
	fx.respond(reqID, `{"data":[{"id":"foreign-1","clientUserMessageId":""}]}`)

	// Calling startQueueReconcile after Close must be a no-op and emit nothing.
	s.startQueueReconcile()
	s.collabAsyncWG.Wait()
	if got := postCloseEvents.Load(); got != 0 {
		t.Fatalf("emitted %d foreign-queue notifications after Close()", got)
	}
}

// TestQueueReconcileSuppressesNoticeAfterSharedDisconnect gates the ownership
// lookup right before emit while a shared-Conn Close() emits disconnect,
// proving zero foreign-queue notices can arrive after the disconnect event.
func TestQueueReconcileSuppressesNoticeAfterSharedDisconnect(t *testing.T) {
	t.Parallel()
	const providerThreadID = "codex-thread-q-disconnect-race"
	fx := newConnFixture(t)
	fx.conn.recordInitialize(json.RawMessage(`{"userAgent":"codex_cli_rs/0.149.0 (test)"}`))
	fx.answer("thread/backgroundTerminals/clean", `{}`)
	fx.answer("thread/unsubscribe", func(_ json.RawMessage) any {
		go fx.feed(mustJSONLine(t, map[string]any{
			"jsonrpc": "2.0",
			"method":  "thread/closed",
			"params":  map[string]any{"threadId": providerThreadID},
		}))
		return map[string]any{}
	})
	fx.answer("thread/queue/list", `{"data":[{"id":"foreign-after-disconnect","clientUserMessageId":"foreign-client-id"}]}`)

	ownsEntered := make(chan struct{})
	releaseOwns := make(chan struct{})
	disconnectSeen := make(chan struct{})
	var disconnected atomic.Bool
	var noticesAfterDisconnect atomic.Int32

	s := fx.session(testThread, providerThreadID, func(evt provider.ProviderEvent) {
		if evt.Kind == provider.EventSessionStatus && evt.Content == "disconnected" {
			if disconnected.CompareAndSwap(false, true) {
				close(disconnectSeen)
			}
			return
		}
		if disconnected.Load() && evt.Kind == provider.EventNotification {
			noticesAfterDisconnect.Add(1)
		}
	})
	s.ownsConn = false
	s.threadQueueNative.Store(true)
	var ownsOnce sync.Once
	s.ownsQueuedClient = func(string) bool {
		ownsOnce.Do(func() { close(ownsEntered) })
		<-releaseOwns
		return false
	}

	s.startQueueReconcile()
	select {
	case <-ownsEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("startQueueReconcile did not reach ownsQueuedClient")
	}

	// Start Close() on a shared Conn; wait until the disconnect event has been
	// delivered, then let the paused reconcile worker resume to emit.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()

	select {
	case <-disconnectSeen:
	case <-time.After(3 * time.Second):
		close(releaseOwns)
		t.Fatal("Close() did not emit disconnect while reconcile paused in ownsQueuedClient")
	}

	close(releaseOwns)

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Session.Close() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Session.Close() did not finish after releasing ownsQueuedClient")
	}

	if got := noticesAfterDisconnect.Load(); got != 0 {
		t.Fatalf("emitted %d foreign-queue notices after disconnect", got)
	}
}
