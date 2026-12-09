package providerlifecycleapp

import (
	"time"

	"agent-overflow/internal/provider"
)

type ProbeLoop struct {
	ProbeImmediately   bool
	TurnCompletedSince func(time.Time) bool
	// ActiveWork, when set, makes a tick probe while a turn or background
	// agent is running even though no turn completed since the last poll.
	ActiveWork func() bool
	Probe      func()
	Interval   time.Duration
	// ticks replaces the ticker when non-nil; a test ticks the loop itself.
	ticks <-chan time.Time
}

// StartProbeLoop runs loop until the service context ends. Close joins it.
func (s *Service) StartProbeLoop(loop ProbeLoop) {
	interval := loop.Interval
	if interval <= 0 {
		interval = defaultProbeInterval
	}
	ctx := s.context()
	s.work.Go(func() {
		if loop.ProbeImmediately {
			loop.Probe()
		}
		ticks := loop.ticks
		if ticks == nil {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		var lastPoll time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				if !loop.TurnCompletedSince(lastPoll) && (loop.ActiveWork == nil || !loop.ActiveWork()) {
					continue
				}
				lastPoll = time.Now()
				loop.Probe()
			}
		}
	})
}

// NoteTurnActivity records a completed turn without probing synchronously.
// Activity is kept per usage family, so a claude-tui turn drives the Claude
// poll.
func (s *Service) NoteTurnActivity(providerName string) {
	family := provider.UsageProviderFamily(providerName)
	s.activityMu.Lock()
	s.activity[family] = time.Now()
	s.activityMu.Unlock()
}

// TurnCompletedSince reports whether a provider's usage family completed a
// turn after mark.
func (s *Service) TurnCompletedSince(providerName string, mark time.Time) bool {
	family := provider.UsageProviderFamily(providerName)
	s.activityMu.Lock()
	last, ok := s.activity[family]
	s.activityMu.Unlock()
	return ok && last.After(mark)
}

// StartClaudePoll starts the activity-gated Claude usage cadence.
func (s *Service) StartClaudePoll() {
	s.startPoll(stringProviderClaude, s.claudeUsageGate().Request)
}

// StartCodexPoll starts the activity-gated Codex usage cadence.
func (s *Service) StartCodexPoll() {
	s.startPoll(stringProviderCodex, s.codexUsageGate().Request)
}

// StartAgyPoll starts the activity-gated Antigravity usage cadence.
func (s *Service) StartAgyPoll() {
	s.startPoll(stringProviderAgy, s.agyUsageGate().Request)
}

func (s *Service) startPoll(providerName string, probe func()) {
	s.StartProbeLoop(s.pollLoop(providerName, probe))
}

// pollLoop probes on a tick when the provider completed a turn since the last
// poll or has active work (an open turn or running background agent) now.
func (s *Service) pollLoop(providerName string, probe func()) ProbeLoop {
	var interval time.Duration
	if s.deps.PollInterval != nil {
		interval = s.deps.PollInterval()
	}
	return ProbeLoop{
		Interval: interval,
		TurnCompletedSince: func(mark time.Time) bool {
			return s.TurnCompletedSince(providerName, mark)
		},
		ActiveWork: func() bool {
			return s.deps.Sessions.ActiveWork != nil && s.deps.Sessions.ActiveWork(providerName)
		},
		Probe: probe,
	}
}

// RequestReading asks for a reading of the selected account of providerName's
// usage family without waiting for it. The request goes through the same
// per-provider gate as the poll, so a burst of requests probes once plus at
// most one trailing run. Unknown providers and requests after Close are
// ignored.
func (s *Service) RequestReading(providerName string) {
	var gate *usageProbeGate
	switch provider.UsageProviderFamily(providerName) {
	case stringProviderClaude:
		gate = s.claudeUsageGate()
	case stringProviderCodex:
		gate = s.codexUsageGate()
	case stringProviderAgy:
		gate = s.agyUsageGate()
	default:
		return
	}
	s.work.Go(gate.Request)
}

const (
	stringProviderClaude = "claude"
	stringProviderCodex  = "codex"
	stringProviderAgy    = "agy"
)
