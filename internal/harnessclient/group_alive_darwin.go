//go:build darwin

package harnessclient

import (
	"agent-overflow/internal/harness/instanceinfo"
	"agent-overflow/internal/procutil"
)

// processGroupHasLiveMember reports whether group pgid has a member that has
// not exited, as instanceinfo.ProcessAlive reads a process: a member that is
// exiting or a zombie runs no work and cannot be identified. A group that
// cannot be listed keeps the signal-0 answer.
func processGroupHasLiveMember(pgid int) bool {
	members, err := procutil.RunningGroupMembers(pgid)
	if err != nil {
		return true
	}
	for _, pid := range members {
		proc, found, err := instanceinfo.ReadProcess(pid)
		if err != nil || (found && !proc.Exited) {
			return true
		}
	}
	return false
}
