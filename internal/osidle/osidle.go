// Package osidle reports OS-level human input recency and screen-lock state
// for deciding whether the user is actively at a personal desktop.
//
// Invariant: unknown => not active. On platforms without an OS idle source
// (or when a query fails), ActiveNow returns false so phone push falls back to
// immediate delivery rather than silently holding alerts.
package osidle

import (
	"testing"
	"time"
)

// ActiveThreshold is the maximum time since the last OS-level keyboard or
// pointer event for a personal desktop to count as actively attended.
const ActiveThreshold = 2 * time.Minute

// Supported reports whether this build/platform has an OS-level idle and
// screen-lock source (macOS with cgo, or Windows). Platforms where Supported
// is false (such as Linux) must not install ActiveNow as an authoritative OS
// probe so they fall back to in-page activity reporting.
func Supported() bool {
	return platformSupported()
}

// IdleDuration returns the elapsed duration since the last OS-level human
// input event, or (0, false) when the platform does not expose one.
func IdleDuration() (time.Duration, bool) {
	return platformIdleDuration()
}

// ScreenLocked reports whether the OS desktop session is currently locked.
// Returns false when unknown.
func ScreenLocked() bool {
	return platformScreenLocked()
}

// ActiveNow reports whether the user has interacted with this desktop within
// ActiveThreshold and the session is not locked. Inside `go test` binaries it
// always returns false so developer activity never contaminates tests; tests
// inject a deterministic probe instead.
func ActiveNow() bool {
	if testing.Testing() {
		return false
	}
	if ScreenLocked() {
		return false
	}
	idle, ok := IdleDuration()
	return ok && idle < ActiveThreshold
}
