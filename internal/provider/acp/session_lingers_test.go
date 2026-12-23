package acp

import (
	"context"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
)

// A session's end is trusted only when the server confirmed it: anything
// else leaves the id lingering on the Conn until a close is confirmed.
func TestSessionLingersUntilItsCloseIsConfirmed(t *testing.T) {
	bin := writeFakeACPServer(t, `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":false}}}\n' "$id" ;;
    *'"method":"session/resume"'*'"mute"'*) ;;
    *'"method":"session/resume"'*'"refused"'*)
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"no"}}\n' "$id" ;;
    *'"method":"session/close"'*'"gone"'*)
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"unknown session"}}\n' "$id" ;;
    *'"method":"session/close"'*'"unsupported"'*)
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}\n' "$id" ;;
    *'"method":"session/close"'*'"failed"'*)
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"busy"}}\n' "$id" ;;
    *'"id":'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
  esac
done
`)
	conn, err := Dial(context.Background(), ConnConfig{Binary: bin, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper(), ProviderName: "acp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	resume := func(ctx context.Context, id string) (*Session, error) {
		return conn.OpenPooled(ctx, "thread", SessionConfig{WorkDir: t.TempDir(), ResumeSessionID: id}, func(provider.ProviderEvent) {}, nil)
	}
	for id, lingers := range map[string]bool{"closed": false, "gone": false, "unsupported": true, "failed": true} {
		sess, err := resume(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if conn.SessionLingers(id) {
			t.Errorf("%s lingers while it is open", id)
		}
		_ = sess.Close()
		if got := conn.SessionLingers(id); got != lingers {
			t.Errorf("%s lingers = %v after its close, want %v", id, got, lingers)
		}
	}
	if _, err := resume(context.Background(), "refused"); err == nil || conn.SessionLingers("refused") {
		t.Errorf("a refused resume (%v) left the session lingering", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := resume(ctx, "mute"); err == nil || !conn.SessionLingers("mute") {
		t.Errorf("an unanswered resume (%v) did not leave the session lingering", err)
	}
	// A confirmed close clears it.
	conn.discardRemoteSession("mute")
	if conn.SessionLingers("mute") {
		t.Error("a confirmed close left the session lingering")
	}
}
