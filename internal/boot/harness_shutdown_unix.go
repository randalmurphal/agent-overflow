//go:build !windows

package boot

import (
	"os"
	"syscall"
)

func terminateSelf() error {
	return syscall.Kill(os.Getpid(), syscall.SIGTERM)
}
