package git

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// RefreshOpenPR's branch and origin reads belong to its caller's context:
// the app's lifetime, which shutdown cancels while a stalled worktree may
// still hold git. A context already ended runs no git at all and returns at
// once, rather than after git's own timeout.
func TestRefreshOpenPRWithAnEndedContextRunsNoGit(t *testing.T) {
	logPath := installMockGit(t, fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> "$AO_GIT_LOG"
# A stalled worktree: hold until the test ends.
while [ -d %q ] && kill -0 %d 2>/dev/null; do sleep 0.05; done
exit 1
`, t.TempDir(), os.Getpid()))
	core := NewCore()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		core.RefreshOpenPR(ctx, t.TempDir())
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RefreshOpenPR with an ended context waited on git")
	}
	if ran, err := os.ReadFile(logPath); err == nil && len(ran) != 0 {
		t.Fatalf("RefreshOpenPR with an ended context ran git:\n%s", ran)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
