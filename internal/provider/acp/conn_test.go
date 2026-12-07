package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
)

// dialFakeACP dials the standard fake ACP server and closes the Conn when the
// test ends.
func dialFakeACP(t *testing.T, ctx context.Context) *Conn {
	t.Helper()
	conn, err := Dial(ctx, ConnConfig{
		Binary:       writeFakeACPServer(t, standardFakeACPServer),
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "acp",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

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
	return newConn(t.Context(), proc)
}

// The context given to Dial bounds the handshake only. Callers dial under a
// request deadline or the app lifetime, and the pooled Conn must outlive both.
func TestConnOutlivesDialContext(t *testing.T) {
	t.Parallel()
	dialCtx, cancel := context.WithCancel(t.Context())
	conn := dialFakeACP(t, dialCtx)
	cancel()

	if _, err := conn.ListSessions(t.Context(), ""); err != nil {
		t.Fatalf("ListSessions after the dial context ended: %v", err)
	}
	select {
	case <-conn.Done():
		t.Fatal("Conn ended with its dial context")
	default:
	}
}

func TestDialRejectsNilContext(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	if _, err := Dial(nilCtx, ConnConfig{Binary: "unused"}); err == nil {
		t.Fatal("Dial(nil) succeeded")
	}
}

// After a crash, readLoop releases pooled sessions, and the pool may close
// the Conn synchronously on the reader goroutine. That Close must return.
func TestPooledReleaseClosesConnOnReaderAfterCrash(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	released := make(chan error, 1)
	sess, err := conn.OpenPooled(t.Context(), "thread-crash", SessionConfig{WorkDir: t.TempDir()},
		func(provider.ProviderEvent) {}, func() { released <- conn.Close() })
	if err != nil {
		t.Fatalf("OpenPooled: %v", err)
	}
	if err := sess.Send(t.Context(), "CRASH", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("Conn.Close from the pooled release on the reader goroutine did not return")
	}
	if conn.workers.Members() != 0 {
		t.Fatalf("Conn workers still running after Close: %d", conn.workers.Members())
	}
}

// Close returns only after every Conn worker has ended. Workers unwind on
// opCtx, which Close cancels once readLoop has finished.
func TestConnCloseJoinsWorkers(t *testing.T) {
	t.Parallel()
	conn := dialFakeACP(t, t.Context())
	release := make(chan struct{})
	var finished atomic.Bool
	if !conn.workers.Go(func() {
		<-conn.opCtx.Done()
		<-release
		finished.Store(true)
	}) {
		t.Fatal("worker refused before Close")
	}
	closed := make(chan error, 1)
	go func() { closed <- conn.Close() }()
	waitfor.Within(t, 10*time.Second, "Close to wait on the running worker", conn.workers.Waiting)
	close(release)
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return after the worker ended")
	}
	if !finished.Load() {
		t.Fatal("Close returned before its worker ended")
	}
	if conn.workers.Go(func() {}) {
		t.Fatal("worker admitted after Close")
	}
}

// A write that its context aborts partway through a frame corrupts stdin
// framing, so the subprocess is killed and readLoop reports the loss to
// every session on the Conn.
func TestAbortedPartialWriteKillsSubprocess(t *testing.T) {
	t.Parallel()
	proc, err := provider.Spawn(t.Context(), provider.Watched(procutiltest.Reaper()), provider.SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "exec sleep 60"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = proc.Kill() })
	conn := newTestConn(t, proc)

	// Larger than any pipe buffer, so the write blocks partway through.
	frame := bytes.Repeat([]byte("a"), 4<<20)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := conn.writeLine(ctx, frame); !errors.Is(err, provider.ErrStdinWriteAborted) {
		t.Fatalf("writeLine = %v, want ErrStdinWriteAborted", err)
	}
	select {
	case <-proc.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("subprocess still running after an aborted partial write")
	}
	conn.workers.Wait()
}

func TestACPPreWriteCancelledSessionNewDoesNotLeakPendingSessionOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	proc, err := provider.Spawn(ctx, provider.Watched(procutiltest.Reaper()), provider.SpawnConfig{
		Binary: "sh",
		Args:   []string{"-c", "sleep 60"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = proc.Kill() }()

	conn := newTestConn(t, proc)
	conn.requestTimeout = time.Second

	canceledCtx, cancelReq := context.WithCancel(context.Background())
	cancelReq()

	if _, err := conn.NewRawSession(canceledCtx, SessionNewParams{CWD: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewRawSession(canceled) err = %v, want context.Canceled", err)
	}

	conn.pendingMu.Lock()
	leakedOpen := len(conn.pendingSessionOpen)
	leakedPending := len(conn.pending)
	conn.pendingMu.Unlock()
	if leakedOpen != 0 || leakedPending != 0 {
		t.Fatalf("pre-write cancelled session/new leaked map entries: pendingSessionOpen=%d pending=%d", leakedOpen, leakedPending)
	}
}
