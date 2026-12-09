package acp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
)

// secondBeforePromptGate blocks the second BeforePrompt (the steer's) until
// released; the first (the turn's own prompt) passes.
type secondBeforePromptGate struct {
	*DefaultFlavor
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (f *secondBeforePromptGate) BeforePrompt(_ context.Context, _ string) any {
	if f.calls.Add(1) == 2 {
		close(f.entered)
		<-f.release
	}
	return nil
}

// A steer checks for an open turn, then does BeforePrompt's I/O. A turn that
// ends during that I/O must not be reopened by the steer: Steer answers
// ErrNoActiveTurn and writes no session/prompt, so no turn the caller did not
// ask for runs.
func TestACPSteerRefusesATurnThatEndedDuringBeforePrompt(t *testing.T) {
	dir := t.TempDir()
	prompts := filepath.Join(dir, "prompts")
	releaseFirst := filepath.Join(dir, "release-first")
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"test","version":"1.0"},"agentCapabilities":{"loadSession":false}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-steer-race"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      echo prompt >> "` + prompts + `"
      while [ ! -f "` + releaseFirst + `" ]; do sleep 0.01; done
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}\n' "$id"
      ;;
    *'"id":'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	bin := writeFakeACPServer(t, script)
	flavor := &secondBeforePromptGate{
		DefaultFlavor: &DefaultFlavor{Kind: provider.Agy},
		entered:       make(chan struct{}), release: make(chan struct{}),
	}
	conn, err := Dial(context.Background(), ConnConfig{
		Binary: bin, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper(), ProviderName: "acp", Flavor: flavor,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	var mu sync.Mutex
	turnsCompleted, turnsStarted := 0, 0
	sess, err := conn.OpenPooled(context.Background(), "thread-steer-race", SessionConfig{WorkDir: t.TempDir()},
		func(event provider.ProviderEvent) {
			mu.Lock()
			defer mu.Unlock()
			if event.Kind == provider.EventTurnComplete {
				turnsCompleted++
			}
			if event.Kind == provider.EventTurnStart {
				turnsStarted++
			}
		}, nil)
	if err != nil {
		t.Fatalf("OpenPooled: %v", err)
	}

	if err := sess.Send(context.Background(), "the phase prompt", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	steerDone := make(chan error, 1)
	go func() { steerDone <- sess.Steer(context.Background(), "narrower", provider.SendOptions{}) }()
	select {
	case <-flavor.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the steer never reached BeforePrompt")
	}

	// The turn ends while the steer is inside BeforePrompt.
	if err := os.WriteFile(releaseFirst, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Within(t, 5*time.Second, "the phase turn to complete", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return turnsCompleted == 1
	})
	close(flavor.release)

	select {
	case err := <-steerDone:
		if !errors.Is(err, ErrNoActiveTurn) {
			t.Fatalf("Steer = %v, want ErrNoActiveTurn for the turn that ended", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Steer did not return")
	}
	raw, err := os.ReadFile(prompts)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(raw), "prompt"); count != 1 {
		t.Fatalf("session/prompt written %d times, want only the phase prompt", count)
	}
	sess.mu.Lock()
	open := sess.turnOpen
	sess.mu.Unlock()
	mu.Lock()
	started := turnsStarted
	mu.Unlock()
	if open || started != 1 {
		t.Fatalf("turn open = %v, turns started = %d: the steer opened a turn of its own", open, started)
	}
}

// A steer admitted into an open turn holds that turn open until the steer's
// own prompt ends, even when the agent answers the turn's first prompt first
// (it read the steer just after finishing it). The turn completes once, after
// the steer, so a caller settling on that completion never leaves the steered
// work running behind it.
func TestACPSteerHoldsTheTurnOpenUntilItsPromptEnds(t *testing.T) {
	dir := t.TempDir()
	releaseSteer := filepath.Join(dir, "release-steer")
	script := `#!/bin/sh
first=""
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"test","version":"1.0"},"agentCapabilities":{"loadSession":false}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-steer-hold"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      if [ -z "$first" ]; then first="$id"; continue; fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$first"
      while [ ! -f "` + releaseSteer + `" ]; do sleep 0.01; done
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}\n' "$id"
      ;;
    *'"id":'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	bin := writeFakeACPServer(t, script)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary: bin, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper(), ProviderName: "acp",
		Flavor: &DefaultFlavor{Kind: provider.Agy},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	var mu sync.Mutex
	completed := 0
	sess, err := conn.OpenPooled(context.Background(), "thread-steer-hold", SessionConfig{WorkDir: t.TempDir()},
		func(event provider.ProviderEvent) {
			if event.Kind == provider.EventTurnComplete {
				mu.Lock()
				completed++
				mu.Unlock()
			}
		}, nil)
	if err != nil {
		t.Fatalf("OpenPooled: %v", err)
	}
	if err := sess.Send(context.Background(), "the phase prompt", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := sess.Steer(context.Background(), "narrower", provider.SendOptions{}); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	// The first prompt's answer has been taken in: only the steer is left.
	waitfor.Within(t, 5*time.Second, "the phase prompt to finish", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.inFlightPrompts == 1
	})
	sess.mu.Lock()
	open := sess.turnOpen
	sess.mu.Unlock()
	mu.Lock()
	early := completed
	mu.Unlock()
	if !open || early != 0 {
		t.Fatalf("turn open = %v, completions = %d while the steer's prompt runs; want the turn held open", open, early)
	}
	if err := os.WriteFile(releaseSteer, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Within(t, 5*time.Second, "the turn to complete once", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return completed == 1
	})
}
