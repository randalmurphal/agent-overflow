package codex

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil"
)

// A turn the app-server starts as it answers thread/start reaches onEvent
// before NewSession returns, so before the app publishes the session: its
// first call to a thread tool can arrive while the app has no session to
// match it to (App.callThreadMCP).
func TestATurnCanStartBeforeNewSessionReturns(t *testing.T) {
	t.Parallel()
	const root = "codex-turn-before-return"
	line := func(method string, params map[string]any) string {
		params["threadId"] = root
		raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		// printf reads the template as its format: keep JSON's escapes.
		return strings.ReplaceAll(string(raw), `\`, `\\`) + "\n"
	}
	early := line("turn/started", map[string]any{"turn": map[string]any{"id": "t0", "status": "inProgress", "items": []any{}}})
	binary := testutil.WriteMockCodexSession(t, t.TempDir(), map[string]string{
		`"method":"initialize"`:   `{"jsonrpc":"2.0","id":%s,"result":{}}`,
		`"method":"thread/start"`: early + `{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"` + root + `"}}}`,
		"":                        `{"jsonrpc":"2.0","id":%s,"result":{}}`,
	})
	var (
		mu       sync.Mutex
		returned bool
		started  []bool
	)
	sess, err := NewSession(t.Context(), "thread-1", Config{
		Home: providertest.Home(), Reaper: procutiltest.Reaper(), Binary: binary, WorkDir: t.TempDir(),
	}, func(evt provider.ProviderEvent) {
		if evt.Kind != provider.EventTurnStart {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		started = append(started, returned)
	})
	mu.Lock()
	returned = true
	mu.Unlock()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	mu.Lock()
	defer mu.Unlock()
	if len(started) != 1 || started[0] {
		t.Fatalf("turn starts %v (true: after NewSession returned), want one before it returned", started)
	}
}
