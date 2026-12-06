package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"agent-overflow/internal/sysstat"
	"agent-overflow/internal/transport"
)

// TestEmitSystemStats_HappyPath confirms a successful sample lands on
// the `system:stats` channel with the sampler's reading copied across.
func TestEmitSystemStats_HappyPath(t *testing.T) {
	app := newTestAppWithStore(t)

	origSample := systemStatsSampleFn
	t.Cleanup(func() { systemStatsSampleFn = origSample })
	systemStatsSampleFn = func(context.Context) (sysstat.Reading, error) {
		return sysstat.Reading{
			CPUPercent:    42.5,
			MemUsedBytes:  4 << 30,
			MemTotalBytes: 16 << 30,
		}, nil
	}

	got := make(chan SystemStats, 1)
	app.setTestEmitHook(func(name string, data any) {
		if name != "system:stats" {
			return
		}
		s, ok := data.(SystemStats)
		if !ok {
			t.Errorf("system:stats payload type = %T, want SystemStats", data)
			return
		}
		select {
		case got <- s:
		default:
		}
	})

	app.emitSystemStats(context.Background())

	select {
	case s := <-got:
		if s.CPUPercent != 42.5 || s.MemUsedBytes != 4<<30 || s.MemTotalBytes != 16<<30 {
			t.Fatalf("payload = %+v, want fields copied from sampler reading", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no system:stats event emitted")
	}
}

// TestEmitSystemStats_SkipsOnShutdownOrSampleError pins the two skips. The shuttingDown
// guard stops a sample before it runs: a regression that drops it would push
// stats after Shutdown begins, racing the transport teardown. A sampler error
// skips the emit: gopsutil errors are rare but recoverable, and a zero-valued
// payload would push a misleading "0% / 0 GB" reading to the sidebar.
func TestEmitSystemStats_SkipsOnShutdownOrSampleError(t *testing.T) {
	origSample := systemStatsSampleFn
	t.Cleanup(func() { systemStatsSampleFn = origSample })
	for _, tc := range []struct {
		name         string
		shuttingDown bool
		sampleErr    error
		wantSampled  bool
	}{
		{name: "shutting down", shuttingDown: true},
		{name: "sample error", sampleErr: errors.New("gopsutil boom"), wantSampled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestAppWithStore(t)
			app.shuttingDown.Store(tc.shuttingDown)
			sampled := false
			systemStatsSampleFn = func(context.Context) (sysstat.Reading, error) {
				sampled = true
				return sysstat.Reading{}, tc.sampleErr
			}
			emitted := false
			app.setTestEmitHook(func(string, any) { emitted = true })

			app.emitSystemStats(context.Background())

			if sampled != tc.wantSampled {
				t.Errorf("sampled = %v, want %v", sampled, tc.wantSampled)
			}
			if emitted {
				t.Error("system stats were emitted")
			}
		})
	}
}

// TestStartSystemStatsSampler_ExitsOnAppCtxCancel pins Step 1b's
// wiring: a regression that swapped a.lifeCtx() back to
// context.Background() (or dropped the <-ctx.Done() select arm) would
// keep the goroutine alive after Shutdown returned. Mirrors
// TestStartRateLimitProbeLoop_ExitsOnAppCtxCancel.
func TestStartSystemStatsSampler_ExitsOnAppCtxCancel(t *testing.T) {
	app := newTestAppWithStore(t)

	origSample := systemStatsSampleFn
	origPrime := systemStatsPrimeFn
	t.Cleanup(func() {
		systemStatsSampleFn = origSample
		systemStatsPrimeFn = origPrime
	})

	primed := make(chan struct{}, 1)
	systemStatsPrimeFn = func(context.Context) {
		select {
		case primed <- struct{}{}:
		default:
		}
	}
	sampled := make(chan struct{}, 4)
	systemStatsSampleFn = func(context.Context) (sysstat.Reading, error) {
		select {
		case sampled <- struct{}{}:
		default:
		}
		return sysstat.Reading{}, nil
	}

	app.startSystemStatsSampler()

	// Confirm Prime ran so the goroutine reached its select-loop body.
	select {
	case <-primed:
	case <-time.After(10 * time.Second):
		t.Fatal("Prime never fired")
	}

	app.appCancel()

	// systemStatsInterval is 2s in production, so any sample inside
	// this window after appCancel is a spurious post-cancel call.
	select {
	case <-sampled:
		t.Fatal("Sample fired after appCancel — loop did not honour ctx.Done()")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTickSystemStats_GatesOnConnectedClient(t *testing.T) {
	app := newTestAppWithStore(t)
	bus := transport.NewEventBus(8)
	t.Cleanup(bus.Close)
	app.SetEventBus(bus)

	origSample := systemStatsSampleFn
	origPrime := systemStatsPrimeFn
	t.Cleanup(func() {
		systemStatsSampleFn = origSample
		systemStatsPrimeFn = origPrime
	})
	primes := 0
	systemStatsPrimeFn = func(context.Context) { primes++ }
	samples := 0
	systemStatsSampleFn = func(context.Context) (sysstat.Reading, error) {
		samples++
		return sysstat.Reading{CPUPercent: 12.5, MemUsedBytes: 2 << 30, MemTotalBytes: 8 << 30}, nil
	}

	// Connected right after boot prime -> samples immediately on first tick.
	sub0 := bus.Subscribe()
	primed := app.tickSystemStats(context.Background(), true)
	if !primed || primes != 0 || samples != 1 {
		t.Fatalf("connected boot tick: primed=%v primes=%d samples=%d, want true/0/1", primed, primes, samples)
	}

	// Last subscriber disconnects -> tick drops primed and skips sampling.
	sub0.Close()
	primed = app.tickSystemStats(context.Background(), primed)
	if primed || primes != 0 || samples != 1 {
		t.Fatalf("idle tick: primed=%v primes=%d samples=%d, want false/0/1", primed, primes, samples)
	}

	// Reconnecting after idle re-primes first, then samples fresh 2s windows.
	sub1 := bus.Subscribe()
	t.Cleanup(sub1.Close)
	primed = app.tickSystemStats(context.Background(), primed)
	if !primed || primes != 1 || samples != 1 {
		t.Fatalf("reconnect prime tick: primed=%v primes=%d samples=%d, want true/1/1", primed, primes, samples)
	}
	primed = app.tickSystemStats(context.Background(), primed)
	primed = app.tickSystemStats(context.Background(), primed)
	if !primed || primes != 1 || samples != 3 {
		t.Fatalf("post-prime ticks: primed=%v primes=%d samples=%d, want true/1/3", primed, primes, samples)
	}
}
