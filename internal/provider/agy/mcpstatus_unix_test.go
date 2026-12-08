//go:build !windows

package agy

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

func canonicalHomeSource(context.Context) (Home, error) { return CanonicalHome("", false) }

// A timed-out `agy mcp list` stops what the CLI started, including a child
// that ignores SIGTERM, and returns once the grace has passed.
func TestMCPStatusFetcherTimeoutStopsGrandchildren(t *testing.T) {
	inheritOtherAgyStore(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	binary := mockexec.Write(t, filepath.Join(dir, "mock-agy"), `#!/bin/bash
bash -c 'trap "" TERM; sleep 30' &
echo $! > '`+pidFile+`'
sleep 30
`)
	fetcher := &MCPStatusFetcher{Binary: binary, Home: canonicalHomeSource, Timeout: 500 * time.Millisecond}
	if _, err := fetcher.Fetch(context.Background(), ""); err == nil {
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
	waitfor.Within(t, 5*time.Second, "the child the probe started to exit", func() bool {
		return syscall.Kill(pid, 0) != nil
	})
}

// Output past the limit keeps its tail, so a long listing still yields the
// rows at its end without unbounded memory.
func TestMCPStatusFetcherBoundsOutput(t *testing.T) {
	inheritOtherAgyStore(t)
	dir := t.TempDir()
	binary := mockexec.Write(t, filepath.Join(dir, "mock-agy"), `#!/bin/bash
head -c 1048576 /dev/zero | tr '\0' 'x'
echo
echo 'demo  http  enabled  https://example.com/mcp'
`)
	fetcher := &MCPStatusFetcher{Binary: binary, Home: canonicalHomeSource, Timeout: 5 * time.Second}
	got, err := fetcher.Fetch(context.Background(), "")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(got) != 1 || got[0].Name != "demo" {
		t.Fatalf("Fetch = %+v, want the demo row from the kept tail", got)
	}
}
