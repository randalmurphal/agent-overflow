//go:build !windows

package claude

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
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// A probe that times out stops the stdio servers the CLI started, not only
// the CLI: a server that ignores the deadline's TERM is killed after the
// grace instead of outliving the probe.
func TestMCPStatusFetcher_Fetch_TimeoutStopsGrandchildren(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "claude")
	pidFile := filepath.Join(dir, "server.pid")
	mockexec.Write(t, binPath, `#!/usr/bin/env bash
bash -c 'trap "" TERM; sleep 30' &
echo $! > `+pidFile+`
sleep 30
`)
	prevWaitDelay := mcpStatusWaitDelay
	mcpStatusWaitDelay = 300 * time.Millisecond
	t.Cleanup(func() { mcpStatusWaitDelay = prevWaitDelay })
	f := &MCPStatusFetcher{Binary: binPath, Timeout: 500 * time.Millisecond}
	if _, err := f.Fetch(context.Background(), mcpstatus.ProviderClaude); err == nil {
		t.Fatal("expected timeout error")
	}
	pid := readPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitfor.Within(t, 5*time.Second, "the stdio server the probe started to exit", func() bool {
		return syscall.Kill(pid, 0) != nil
	})
}

// A listing past the output limit is an error: the kept tail has lost the
// servers listed before it.
func TestMCPStatusFetcher_Fetch_OutputPastTheLimitIsAnError(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "claude")
	mockexec.Write(t, binPath, `#!/usr/bin/env bash
echo "github: ./gh - ✓ Connected"
head -c 1048576 /dev/zero | tr '\0' 'x'
echo
`)
	f := &MCPStatusFetcher{Binary: binPath, Timeout: 5 * time.Second}
	results, err := f.Fetch(context.Background(), mcpstatus.ProviderClaude)
	if err == nil || !strings.Contains(err.Error(), "output exceeds") {
		t.Fatalf("Fetch = %+v, %v, want an error for output past the limit", results, err)
	}
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("pid file %q: %v", data, err)
	}
	return pid
}
