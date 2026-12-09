package workflowapp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
)

// CloseEngine joins a notification and a digest upgrade in flight, and
// both are refused once it has run, the upgrade's slot released.
func TestCloseEngineJoinsDetachedWorkAndRefusesLaterWork(t *testing.T) {
	t.Parallel()
	notifying, release := make(chan struct{}), make(chan struct{})
	generating := make(chan struct{})
	var mu sync.Mutex
	var notified, generated int
	var logs []string
	service := New(Deps{
		Context: t.Context,
		Attention: AttentionPorts{Notify: func(string, string, string) error {
			mu.Lock()
			notified++
			mu.Unlock()
			notifying <- struct{}{}
			<-release
			return nil
		}},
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
	service.queueWorkflowItemNotification(item, Digest{WhatItNeeds: "attention"})
	service.queueDigestUpgrade(item, Digest{}, nil)
	for _, entered := range []chan struct{}{notifying, generating} {
		select {
		case <-entered:
		case <-bound.Done():
			t.Fatal("detached work did not start")
		}
	}

	closed := make(chan error, 1)
	go func() { closed <- service.CloseEngine() }()
	waitfor.Until(t, "CloseEngine to wait on the detached work", service.detached.Waiting)
	select {
	case err := <-closed:
		t.Fatalf("CloseEngine returned %v while detached work ran", err)
	default:
	}
	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-bound.Done():
		t.Fatal("CloseEngine did not return once the detached work ended")
	}
	if !service.DigestUpgradesIdle() {
		t.Fatal("a joined upgrade kept its generator slot")
	}

	service.queueWorkflowItemNotification(item, Digest{WhatItNeeds: "attention"})
	service.queueDigestUpgrade(item, Digest{}, nil)
	mu.Lock()
	defer mu.Unlock()
	if notified != 1 || generated != 1 {
		t.Fatalf("notified %d, generated %d after close; want the one of each from before it", notified, generated)
	}
	if !service.DigestUpgradesIdle() {
		t.Fatal("a refused upgrade kept its generator slot")
	}
	joined := strings.Join(logs, "\n")
	for _, want := range []string{"notification item run: not sent, the workflow runtime is closed", "async upgrade skipped because the workflow runtime is closed"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("logs %q lack %q", joined, want)
		}
	}
}
