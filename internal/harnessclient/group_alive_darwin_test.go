//go:build darwin

package harnessclient

import (
	"fmt"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/testutil/waitfor"
)

// A group whose leader has exited unreaped is gone once no member runs, and
// alive while one does. macOS answers signal 0 to the exited group with
// EPERM, so the member check is what tells them apart.
func TestOwnedGroupAliveIgnoresExitedMembers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		alive  bool
	}{
		{"every member exited", "exit 0", false},
		{"a member outlived the leader", "sleep 30 & exit 0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", tc.script)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pgid := cmd.Process.Pid
			t.Cleanup(func() {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
				_ = cmd.Wait()
			})
			// The leader exits at once and stays unreaped until cleanup.
			waitfor.Within(t, 5*time.Second, fmt.Sprintf("leader %d to exit", pgid), func() bool {
				return !procutil.RunningInGroup(pgid, pgid)
			})
			if got := ownedGroupAliveOS(pgid); got != tc.alive {
				t.Fatalf("ownedGroupAliveOS(%d) = %v, want %v", pgid, got, tc.alive)
			}
		})
	}
}
