package app

import (
	"context"
	"log"
	"time"

	"agent-overflow/internal/sysstat"
)

// systemStatsInterval is how often the sampler emits a fresh
// system:stats event. 2s feels alive without burning cycles: the
// sidebar panel is glanceable, not a live profiler.
const systemStatsInterval = 2 * time.Second

// SystemStats is the wire shape pushed on the `system:stats` event
// channel. The sidebar SystemStatsFooter consumes it directly. Memory
// is in bytes; the frontend converts to GB for display so the
// precision stays on the producer side.
//
// system:stats is a latest-only replay channel (see its row in
// transport/event_channels.go): every frame is complete current
// state, so the bus retains and replays only the newest one.
//
// Its row is AudienceAny rather than loopback-only:
// coarse host CPU% + memory totals plus a single boolean OS-runtime
// hint (`isWsl`) are operational data a remote `--connect` operator
// would want to see, and disclose neither identity nor user content.
// Revisit if the channel ever grows per-process detail or anything
// tied to user identity.
type SystemStats struct {
	IsWSL         bool    `json:"isWsl"`
	CPUPercent    float64 `json:"cpuPercent"`
	MemUsedBytes  uint64  `json:"memUsedBytes"`
	MemTotalBytes uint64  `json:"memTotalBytes"`
}

func (a *App) primeSystemStats(ctx context.Context) {
	if a.systemStatsPrimeFn != nil {
		a.systemStatsPrimeFn(ctx)
		return
	}
	sysstat.Prime(ctx)
}

func (a *App) sampleSystemStats(ctx context.Context) (sysstat.Reading, error) {
	if a.systemStatsSampleFn != nil {
		return a.systemStatsSampleFn(ctx)
	}
	return sysstat.Sample(ctx)
}

// startSystemStatsSampler runs the sidebar's CPU+memory sampler.
// Starts at app boot, exits when the lifeCtx is cancelled (Shutdown
// step 1b). Read-only: no FS writes, no subprocesses, no settings
// mutation. Mirrors the loop shape of `providerlifecycleapp.StartProbeLoop`.
//
// The first emit is deliberately at t = systemStatsInterval, not t=0:
// gopsutil computes CPU% as a delta against the prior `cpu.Percent`
// call, so emitting immediately after Prime would push a microsecond-
// window value (essentially noise rounding to 0). The frontend shows
// a waiting row until the first real sample arrives rather than a 2s
// "0%" followed by the real number.
//
// The 2s heartbeat is emitted while at least one client is connected
// (rather than suppressed on steady readings) so cold connections, reconnects
// (which clear the sidebar display), and overflowed event-bus subscribers
// recover within one tick; frontend/src/lib/stores/systemStats.svelte.ts
// deduplicates unchanged display values before triggering reactive updates.
// When no client is subscribed, ticks are skipped so an idle headless server
// does not poll OS stats every 2s. Returning from an idle gap re-primes
// gopsutil before emitting so the first CPU reading measures one interval
// rather than the entire disconnected period.
func (a *App) startSystemStatsSampler() {
	ctx := a.lifeCtx()
	a.bgLoops.Go(func() {
		// Prime seeds gopsutil's per-process delta state so the first
		// ticker emit has a meaningful window to compute against.
		a.primeSystemStats(ctx)
		primed := true

		ticker := time.NewTicker(systemStatsInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				primed = a.tickSystemStats(ctx, primed)
			}
		}
	})
}

func (a *App) tickSystemStats(ctx context.Context, primed bool) bool {
	if !a.clientConnected() {
		return false
	}
	if !primed {
		if a.shuttingDown.Load() {
			return false
		}
		a.primeSystemStats(ctx)
		return true
	}
	a.emitSystemStats(ctx)
	return true
}

func (a *App) emitSystemStats(ctx context.Context) {
	if a.shuttingDown.Load() {
		return
	}
	reading, err := a.sampleSystemStats(ctx)
	if err != nil {
		// Sampler errors are rare in practice; gopsutil typically only
		// fails on exotic platforms or kernel/library mismatches. Log
		// at the standard level so a persistently-broken sampler is
		// diagnosable (matching the providerlifecycleapp probe pattern),
		// then skip the tick.
		log.Printf("sysstat: sample: %v", err)
		return
	}
	a.emit(systemStatsChannel.With(SystemStats{
		IsWSL:         a.wslIsWSL(),
		CPUPercent:    reading.CPUPercent,
		MemUsedBytes:  reading.MemUsedBytes,
		MemTotalBytes: reading.MemTotalBytes,
	}))
}
