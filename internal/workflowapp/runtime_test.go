package workflowapp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/workflow/engine"
)

// CloseEngine joins a digest upgrade in flight, since it writes SQLite, and
// refuses later ones with their slot released.
func TestCloseEngineJoinsDigestUpgradesAndRefusesLaterOnes(t *testing.T) {
	t.Parallel()
	generating, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var generated int
	var logs []string
	service := New(Deps{
		Context: t.Context,
		GenerateDigest: func(context.Context, store.WorkItem, Digest) (Digest, error) {
			mu.Lock()
			generated++
			mu.Unlock()
			generating <- struct{}{}
			<-release
			return Digest{}, fmt.Errorf("generator stopped")
		},
		Logf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
	})
	bound, cancel := context.WithTimeout(t.Context(), waitfor.Budget(t))
	defer cancel()
	item := store.WorkItem{ID: "run", Goal: "goal"}
	service.queueDigestUpgrade(item, Digest{}, nil)
	select {
	case <-generating:
	case <-bound.Done():
		t.Fatal("the digest upgrade did not start")
	}

	closed := make(chan error, 1)
	go func() { closed <- service.CloseEngine() }()
	waitfor.Until(t, "CloseEngine to wait on the digest upgrade", service.detached.Waiting)
	select {
	case err := <-closed:
		t.Fatalf("CloseEngine returned %v while the digest upgrade ran", err)
	default:
	}
	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-bound.Done():
		t.Fatal("CloseEngine did not return once the digest upgrade ended")
	}
	if !service.DigestUpgradesIdle() {
		t.Fatal("a joined upgrade kept its generator slot")
	}

	service.queueDigestUpgrade(item, Digest{}, nil)
	mu.Lock()
	defer mu.Unlock()
	if generated != 1 {
		t.Fatalf("generated %d after close; want the one from before it", generated)
	}
	if !service.DigestUpgradesIdle() {
		t.Fatal("a refused upgrade kept its generator slot")
	}
	if joined := strings.Join(logs, "\n"); !strings.Contains(joined, "async upgrade skipped because the workflow runtime is closed") {
		t.Fatalf("logs %q lack the refused upgrade", joined)
	}
}

// CloseEngine does not wait on an OS notification send: the Linux notifier
// is an unbounded D-Bus call the shell can close only after App shutdown.
func TestCloseEngineDoesNotWaitOnANotificationSend(t *testing.T) {
	t.Parallel()
	notifying, release := make(chan struct{}), make(chan struct{})
	service := New(Deps{
		Context: t.Context,
		Attention: AttentionPorts{Notify: func(string, string, string) error {
			close(notifying)
			<-release
			return nil
		}},
	})
	defer close(release)
	bound, cancel := context.WithTimeout(t.Context(), waitfor.Budget(t))
	defer cancel()
	service.queueWorkflowItemNotification(store.WorkItem{ID: "run", Goal: "goal"}, "run", string(engine.StateNeedsHuman), string(engine.ReasonQuestion))
	select {
	case <-notifying:
	case <-bound.Done():
		t.Fatal("the notification send did not start")
	}
	closed := make(chan error, 1)
	go func() { closed <- service.CloseEngine() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-bound.Done():
		t.Fatal("CloseEngine waited on a stalled notification send")
	}
}
