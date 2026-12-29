//go:build (!darwin || !cgo) && !windows

package osidle

import "time"

func platformIdleDuration() (time.Duration, bool) {
	return 0, false
}

func platformScreenLocked() bool {
	return false
}
