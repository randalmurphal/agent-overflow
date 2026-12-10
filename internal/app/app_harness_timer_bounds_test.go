package app

import (
	"errors"
	"testing"
	"time"
)

// At the longest value a harness boot may give each timer the App doubles
// or multiplies (main_harness.go harnessTimers), that arithmetic stays a
// positive Duration no longer than its cap; one step longer is refused at
// parse (TestParseHarnessTimingRefusesWhatTheDestinationCannotHold).
func TestHarnessTimerBoundsKeepTheirArithmeticInRange(t *testing.T) {
	t.Parallel()
	app := NewApp()

	app.wakeRetryBaseOverride = MaxThreadWakeRetryBase
	ceiling := MaxThreadWakeRetryBase * threadWakeRetryCeiling
	for attempts := int64(1); attempts <= threadWakeRetryAttempts+4; attempts++ {
		if delay := app.threadWakeRetryDelay(attempts); delay < MaxThreadWakeRetryBase || delay > ceiling {
			t.Fatalf("wake retry %d at the longest base = %v, want %v to %v", attempts, delay, MaxThreadWakeRetryBase, ceiling)
		}
	}
	if delay := app.threadWakeRetryDelay(threadWakeRetryAttempts + 4); delay != ceiling {
		t.Fatalf("a late wake retry at the longest base = %v, want the ceiling %v", delay, ceiling)
	}

	now := time.Now()
	var backoff mergedPRBackoff
	for range mergedPRPollBackoffDoublings + 2 {
		backoff.fail(now, MaxMergedPRPollInterval, errors.New("forge down"))
		if !backoff.next.After(now) {
			t.Fatalf("merged-PR backoff after %d failures at the longest poll = %v, before %v", backoff.failures, backoff.next, now)
		}
	}

	for attempts := range int64(4) {
		if delay := threadLatePollDelay(MaxThreadRequestPoll, attempts+1); delay != threadPollLateCap {
			t.Fatalf("late poll %d at the longest poll = %v, want the cap %v", attempts+1, delay, threadPollLateCap)
		}
	}
}
