//go:build !windows

package app

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/orphanreaper/orphanreapertest"
	"agent-overflow/internal/testutil/waitfor"
)

// Shutdown ends the hold of a Claude process that closed its output, left
// the registry, and still runs: stopping the orphan reaper ends it, and the
// join of the holds that follows returns without waiting out its timeout.
func TestShutdownEndsTheHoldOfAProcessThatClosedItsOutput(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	if err := app.startOrphanReaper(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	orphanreapertest.Require(t, app.orphanReaper.PID(), os.Getpid())
	t.Cleanup(func() { _ = app.orphanReaper.Close() })
	const holdsTimeout = 20 * time.Second
	app.sessionShutdownTimeoutForTest = holdsTimeout
	var mu sync.Mutex
	joined, holdsErr := false, error(nil)
	app.shutdownStepFn = func(step string, err error) {
		if step == "join dedicated account holds" {
			mu.Lock()
			joined, holdsErr = true, err
			mu.Unlock()
		}
	}
	binary, trigger, closed, _ := heldOpenClaude(t)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	thread := testThread("held")
	thread.Provider = "claude"
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := app.bindThreadAccount(t.Context(), thread.ID, rig.claudeID); err != nil {
		t.Fatal(err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trigger, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the process to close its output", func() bool {
		_, err := os.Stat(closed)
		return err == nil
	})
	waitfor.Until(t, "the session whose output closed to leave the registry", func() bool {
		return !app.sessionManager().liveOrStarting(thread.ID)
	})
	if held := app.sessionAccountHolds.Members(); held != 1 {
		t.Fatalf("holds once the session left the registry = %d, want its process's one", held)
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if held := app.sessionAccountHolds.Members(); held != 0 {
		t.Fatalf("holds after shutdown = %d, want the process's released", held)
	}
	mu.Lock()
	defer mu.Unlock()
	if !joined || holdsErr != nil {
		t.Fatalf("joining the holds = joined %v, %v; want the hold released before the %s timeout", joined, holdsErr, holdsTimeout)
	}
}
