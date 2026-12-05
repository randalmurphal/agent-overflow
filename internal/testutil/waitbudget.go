package testutil

import (
	"testing"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

// WaitBudget forwards to waitfor.Budget so existing testutil callers share
// the single budget implementation.
func WaitBudget(t *testing.T) time.Duration {
	t.Helper()
	return waitfor.Budget(t)
}

// StepBudget forwards to waitfor.StepBudget.
func StepBudget(t *testing.T) func() (time.Duration, error) {
	return waitfor.StepBudget(t)
}
