package waitfor

import (
	"testing"
	"time"
)

// Until waits for a condition until the test's wait budget expires.
func Until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	poll(t, Budget(t), what, cond)
}

// Within waits for a condition within a caller-specified assertion bound.
func Within(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	poll(t, timeout, what, cond)
}

func poll(t *testing.T, budget time.Duration, what string, cond func() bool) {
	t.Helper()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return
		}
		select {
		case <-timer.C:
			t.Fatalf("timed out waiting for %s after %s", what, budget)
		case <-ticker.C:
		}
	}
}
