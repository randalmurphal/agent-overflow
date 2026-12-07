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

	now       func() time.Time
	afterFunc func(time.Duration, func())

	mu        sync.Mutex
	lastStart time.Time
	inFlight  bool
	trailing  bool
	timerSet  bool
}

func newUsageProbeGate(
	probe func(context.Context) error,
	ctxFn func() context.Context,
) *usageProbeGate {
	return &usageProbeGate{
		probe:       probe,
		ctxFn:       ctxFn,
		minInterval: probeMinInterval,
		now:         time.Now,
	}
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
	g.afterFunc(wait, func() { g.request(true) })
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
	gate := newUsageProbeGate(probe, s.context)
	if s.deps.ProbeMinInterval != nil {
		if gap := s.deps.ProbeMinInterval(); gap > 0 {
			gate.minInterval = gap
		}
	}
	after := s.afterFunc
	if after == nil {
		after = func(delay time.Duration, run func()) { time.AfterFunc(delay, run) }
	}
	gate.afterFunc = func(delay time.Duration, callback func()) {
		after(delay, func() {
			if leave, ok := s.work.Enter(); ok {
				defer leave()
				callback()
			}
		})
	}
	return gate
}

func (s *Service) RequestClaudeUsage() { s.claudeUsageGate().Request() }

func (s *Service) RequestCodexUsage() { s.codexUsageGate().Request() }
func (s *Service) RequestAgyUsage()   { s.agyUsageGate().Request() }
