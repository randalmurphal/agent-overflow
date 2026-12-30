//go:build (!darwin || !cgo) && !windows

package osidle

import "time"

func platformSupported() bool { return false }

func platformIdleDuration() (time.Duration, bool) {
	return 0, false
}

func platformScreenLocked() bool {
	return false
}
