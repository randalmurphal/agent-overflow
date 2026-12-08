//go:build !windows

package codex

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/testutil/waitfor"
)

// An app-server that answers an error and then ignores stdin EOF is stopped
// by the teardown, not left running until the deadline.
func TestMCPStatusFetcher_Fetch_EarlyErrorStopsTheServerAtOnce(t *testing.T) {
	t.Parallel()
	const script = `#!/usr/bin/env bash
IFS= read -r line
id=$(printf '%s' "$line" | grep -oE '"id"[[:space:]]*:[[:space:]]*[0-9]+' | grep -oE '[0-9]+')
printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"bootstrap failed"}}\n' "$id"
exec sleep 30
`
	binPath := writeMockCodexAppServer(t, t.TempDir(), script)
	f := &MCPStatusFetcher{Binary: binPath, Timeout: 20 * time.Second}
	start := time.Now()
	if _, err := f.Fetch(context.Background(), mcpstatus.ProviderCodex); err == nil {
		t.Fatal("expected the initialize error")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("teardown waited %v for a server that ignores stdin EOF; it waits for the deadline", elapsed)
	}
}

// A timed-out probe stops the stdio servers app-server started, including
// one that ignores SIGTERM.
func TestMCPStatusFetcher_Fetch_TimeoutStopsGrandchildren(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "server.pid")
	binPath := writeMockCodexAppServer(t, dir, `#!/usr/bin/env bash
bash -c 'trap "" TERM; sleep 30' &
echo $! > `+pidFile+`
sleep 30
`)
	f := &MCPStatusFetcher{Binary: binPath, Timeout: 500 * time.Millisecond}
	if _, err := f.Fetch(context.Background(), mcpstatus.ProviderCodex); err == nil {
		t.Fatal("expected timeout error")
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("pid file %q: %v", data, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitfor.Within(t, 5*time.Second, "the stdio server the probe started to exit", func() bool {
		return syscall.Kill(pid, 0) != nil
	})
}
