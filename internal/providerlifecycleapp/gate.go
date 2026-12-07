package providerlifecycleapp

import (
	"context"
	"sync"
	"time"
)

type usageProbeGate struct {
	probe       func(context.Context) error
	ctxFn       func() context.Context
	minInterval time.Duration

	now      func() time.Time
	schedule func(time.Duration, func())

	mu        sync.Mutex
	lastStart time.Time
	inFlight  bool
	trailing  bool
	timerSet  bool
}

func (g *usageProbeGate) Request() { g.request(false) }

func (g *usageProbeGate) request(fromTimer bool) {
	g.mu.Lock()
	if fromTimer {
		g.timerSet = false
	}
	if g.inFlight {
		g.trailing = true
		g.mu.Unlock()
		return
	}
	if wait := g.holdLocked(g.now()); wait > 0 {
		g.scheduleLocked(wait)
		g.mu.Unlock()
		return
	}
	g.inFlight = true
	g.lastStart = g.now()
	g.mu.Unlock()

	_ = g.probe(g.ctxFn())

	g.mu.Lock()
	g.inFlight = false
	if g.trailing {
		g.trailing = false
		g.scheduleLocked(g.holdLocked(g.now()))
	}
	g.mu.Unlock()
}

func (g *usageProbeGate) holdLocked(now time.Time) time.Duration {
	return g.minInterval - now.Sub(g.lastStart)
}

func (g *usageProbeGate) scheduleLocked(wait time.Duration) {
	if g.timerSet {
		return
	}
	g.timerSet = true
	if wait < 0 {
		wait = 0
	}
	g.schedule(wait, func() { g.request(true) })
}

func (s *Service) claudeUsageGate() *usageProbeGate {
	s.claudeGateOnce.Do(func() {
		s.claudeGate = s.newGate(s.probeClaudeRateLimits)
	})
	return s.claudeGate
}

func (s *Service) codexUsageGate() *usageProbeGate {
	s.codexGateOnce.Do(func() {
		s.codexGate = s.newGate(s.probeCodexRateLimits)
	})
	return s.codexGate
}

func (s *Service) agyUsageGate() *usageProbeGate {
	s.agyGateOnce.Do(func() {
		s.agyGate = s.newGate(s.probeAgyRateLimits)
	})
	return s.agyGate
}

// newGate builds a gate whose trailing runs Close joins.
func (s *Service) newGate(probe func(context.Context) error) *usageProbeGate {
	minInterval := probeMinInterval
	if s.deps.ProbeMinInterval != nil {
		if gap := s.deps.ProbeMinInterval(); gap > 0 {
			minInterval = gap
		}
	}
	return &usageProbeGate{
		probe:       probe,
		ctxFn:       s.context,
		minInterval: minInterval,
		now:         time.Now,
		schedule:    s.scheduleTrailing,
	}
}

// scheduleTrailing runs a gate's trailing request after delay as a member of
// s.work, so Close waits for it and a run firing after Close does nothing.
func (s *Service) scheduleTrailing(delay time.Duration, callback func()) {
	run := func() {
		if leave, ok := s.work.Enter(); ok {
			defer leave()
			callback()
		}
	}
	if s.afterFunc != nil {
		s.afterFunc(delay, run)
		return
	}
	time.AfterFunc(delay, run)
}

func (s *Service) RequestClaudeUsage() { s.claudeUsageGate().Request() }

func (s *Service) RequestCodexUsage() { s.codexUsageGate().Request() }
func (s *Service) RequestAgyUsage()   { s.agyUsageGate().Request() }
