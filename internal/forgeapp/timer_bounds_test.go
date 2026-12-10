package forgeapp

import (
	"testing"
	"time"

	"agent-overflow/internal/pump"
)

// At the longest PR update and CI live intervals a harness boot may give
// the pumps, the CI retry and the pump retry, which double a delay up to
// a cap, stay positive Durations within their caps.
func TestPumpRetriesStayInRangeAtTheLongestIntervals(t *testing.T) {
	t.Parallel()
	app := newTestApp()
	app.interval = MaxPRUpdateInterval
	app.ciLiveInterval = MaxPRCILiveInterval
	streams := false
	app.ciLogStreams = &streams
	phase := &ciPhase{repo: testPR.Repository(), ciFail: prForgeFailure{key: "down"}}
	for range 4 {
		if delay := app.ciInterval(phase); delay < MaxPRCILiveInterval || delay > MaxPRUpdateInterval {
			t.Fatalf("CI retry at the longest live and update intervals = %v, want %v to %v", delay, MaxPRCILiveInterval, MaxPRUpdateInterval)
		}
	}

	// Enough doublings from the product base to reach the cap and pass it.
	var delay time.Duration
	for range 64 {
		if delay = pump.NextDelay(delay, defaultPRUpdateRetryBase, MaxPRUpdateInterval); delay <= 0 {
			t.Fatalf("pump retry under the longest PR update interval = %v", delay)
		}
	}
}
