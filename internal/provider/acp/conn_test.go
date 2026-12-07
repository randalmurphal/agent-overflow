package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
)

// spawnStdinRecorder starts a child that copies its stdin to a file and
// returns the process and the file path. Closing the process flushes the file.
func spawnStdinRecorder(t *testing.T) (*provider.Process, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "stdin.log")
	proc, err := provider.Spawn(t.Context(), provider.Watched(procutiltest.Reaper()), provider.SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", `cat > "$0"`, out},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = proc.Kill() })
	return proc, out
}

// Client methods the ACP client does not implement get JSON-RPC
// MethodNotFound replies whose bytes servers already depend on.
func TestUnsupportedClientMethodRepliesAreStable(t *testing.T) {
	proc, out := spawnStdinRecorder(t)
	c := newTestConn(t, proc)

	c.handleServerRequest(json.RawMessage(`1`), "fs/read_text_file", json.RawMessage(`{}`))
	c.handleServerRequest(json.RawMessage(`2`), "fs/write_text_file", json.RawMessage(`{}`))
	c.handleServerRequest(json.RawMessage(`3`), "terminal/create", json.RawMessage(`{}`))
	if err := proc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read recorded stdin: %v", err)
	}
	want := `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"fs/read_text_file not enabled"}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"fs/write_text_file not enabled"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"error":{"code":-32601,"message":"unsupported client method: terminal/create"}}` + "\n"
	if string(got) != want {
		t.Fatalf("replies =\n%s\nwant\n%s", got, want)
	}
}

// newTestConn builds a Conn around proc without a read loop, for tests that
// drive request and reply paths directly.
func newTestConn(t *testing.T, proc *provider.Process) *Conn {
	t.Helper()
	return &Conn{
		proc:               proc,
		pending:            make(map[int64]chan json.RawMessage),
		pendingSessionOpen: make(map[int64]*pendingOpenEntry),
		pendingOnResponse:  make(map[int64]func([]byte)),
		sessions:           make(map[string]*Session),
		replays:            make(map[string]*replayCapture),
		requestTimeout:     defaultRequestTimeout,
		done:               make(chan struct{}),
	}
}
