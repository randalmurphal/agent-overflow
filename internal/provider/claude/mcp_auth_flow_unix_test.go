//go:build unix

package claude

import (
	"context"
	"io/fs"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// With no credential rotation to wait for, the sign-in's process ends with
// the ctx it was started on, before the flow is closed.
func TestMCPAuthProcessEndsWithItsContext(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	binary := mockexec.Write(t, filepath.Join(dir, "mock-claude"), `#!/bin/sh
IFS= read -r line
reqid=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '%s' "$$" > '`+pidFile+`.tmp' && mv '`+pidFile+`.tmp' '`+pidFile+`'
printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"authUrl":"https://example.test/oauth","requiresUserAction":true}}}\n' "$reqid"
cat >/dev/null
`)
	ctx, cancel := context.WithCancel(t.Context())
	flow, _, err := StartMCPAuth(ctx, MCPAuthConfig{
		Config:         Config{Home: providertest.Home(), Reaper: procutiltest.Reaper(), Binary: binary, WorkDir: dir, Cleanup: CleanupDays(0)},
		ReadCredential: func() ([]byte, error) { return nil, fs.ErrNotExist },
		RequestTimeout: 5 * time.Second,
	}, "srv")
	if err != nil {
		t.Fatalf("StartMCPAuth: %v", err)
	}
	t.Cleanup(func() { _ = flow.Close() })
	pid := readPID(t, pidFile)
	cancel()
	waitfor.Until(t, "the sign-in's process to end with its context", func() bool {
		return syscall.Kill(pid, 0) != nil
	})
}
