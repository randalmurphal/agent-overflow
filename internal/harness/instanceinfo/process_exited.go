//go:build linux || darwin

package instanceinfo

import (
	"fmt"
	"io/fs"
)

// exitedError is CaptureProcessIdentity's refusal of a process that has
// exited. It is fs.ErrNotExist, as for a pid that names no process: the
// kernel no longer holds the evidence an identity is made of.
func exitedError(pid int) error {
	return fmt.Errorf("process %d has exited: %w", pid, fs.ErrNotExist)
}
