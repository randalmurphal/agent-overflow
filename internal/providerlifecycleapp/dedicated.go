package providerlifecycleapp

import (
	"context"
	"errors"
	"log"
	"time"

	"agent-overflow/internal/provider"
)

// A dedicated account's usage is read at the pool's cadence, on its own
// marks: once when a session on it starts, then on a poll tick after one of
// its turns completed or while it has work open, through a gate of its own
// with the pool's shortest gap. A turn on a dedicated account marks only
// that account, so it neither wakes the pool's read nor is woken by the
// pool's. Only a provider whose capability ReadsDedicatedUsage holds is read.

type dedicatedKey struct {
	provider  string
	accountID string
}

// dedicatedUsage paces one dedicated account's reads. turn and polled are
// guarded by Service.dedicatedMu.
type dedicatedUsage struct {
	gate   *usageProbeGate
	turn   time.Time
	polled time.Time
}

// dedicatedUsageFor returns the pacing of providerName's dedicated account
// accountID, made on first use, or nil for a provider whose dedicated usage
// is not read.
func (s *Service) dedicatedUsageFor(providerName, accountID string) (dedicatedKey, *dedicatedUsage) {
	key := dedicatedKey{provider.UsageProviderFamily(providerName), accountID}
	if accountID == "" || !provider.CapabilitiesForProvider(key.provider).ReadsDedicatedUsage {
		return key, nil
	}
	s.dedicatedMu.Lock()
	defer s.dedicatedMu.Unlock()
	usage := s.dedicated[key]
	if usage == nil {
		usage = &dedicatedUsage{}
		usage.gate = s.newGate(func(ctx context.Context) error { return s.readDedicated(ctx, key, usage) })
		s.dedicated[key] = usage
	}
	return key, usage
}

// NoteDedicatedTurnActivity records a completed turn of a session on
// providerName's dedicated account accountID without reading: the
// dedicated poll reads the account on its next tick.
func (s *Service) NoteDedicatedTurnActivity(providerName, accountID string) {
	if _, usage := s.dedicatedUsageFor(providerName, accountID); usage != nil {
		s.dedicatedMu.Lock()
		usage.turn = time.Now()
		s.dedicatedMu.Unlock()
	}
}

// RequestDedicatedReading asks for a reading of providerName's dedicated
// account accountID without waiting for it, through the account's gate.
// Requests after Close are ignored.
func (s *Service) RequestDedicatedReading(providerName, accountID string) {
	if _, usage := s.dedicatedUsageFor(providerName, accountID); usage != nil {
		s.work.Go(usage.gate.Request)
	}
}

// ForgetDedicated drops everything kept of providerName's dedicated account
// accountID: its pacing, its usage hold and its reading, whose removal is
// published. A read its gate still runs or schedules finds the pacing gone
// and does nothing.
func (s *Service) ForgetDedicated(providerName, accountID string) {
	key := dedicatedKey{provider.UsageProviderFamily(providerName), accountID}
	s.dedicatedMu.Lock()
	delete(s.dedicated, key)
	s.dedicatedMu.Unlock()
	s.backoff.Forget(key.provider, accountID)
	s.Forget(key.provider, accountID)
}

// readDedicated is a dedicated account's gated read. A pacing that was
// forgotten, or replaced since, reads nothing.
func (s *Service) readDedicated(ctx context.Context, key dedicatedKey, usage *dedicatedUsage) error {
	if s.shuttingDown() {
		return nil
	}
	s.dedicatedMu.Lock()
	current := s.dedicated[key] == usage
	s.dedicatedMu.Unlock()
	if !current {
		return nil
	}
	if s.deps.Accounts.ReadDedicatedUsage == nil {
		return errors.New("dedicated usage read unavailable")
	}
	err := s.deps.Accounts.ReadDedicatedUsage(ctx, key.provider, key.accountID, s.EmitSnapshot)
	if err != nil {
		log.Printf("%s: dedicated account %s usage: %v", key.provider, key.accountID, err)
	}
	return err
}

// StartDedicatedPoll starts the activity-gated cadence of the dedicated
// accounts' reads. Close joins it.
func (s *Service) StartDedicatedPoll() { s.startDedicatedPoll(nil) }

// startDedicatedPoll is StartDedicatedPoll; ticks replaces the ticker when
// non-nil, so a test ticks the loop itself.
func (s *Service) startDedicatedPoll(ticks <-chan time.Time) {
	interval := defaultProbeInterval
	if s.deps.PollInterval != nil {
		if tick := s.deps.PollInterval(); tick > 0 {
			interval = tick
		}
	}
	ctx := s.context()
	s.work.Go(func() {
		if ticks == nil {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				s.pollDedicated()
			}
		}
	})
}

// pollDedicated requests a read of each dedicated account that completed a
// turn since its last poll or has work open now, as the pool's tick does.
func (s *Service) pollDedicated() {
	type candidate struct {
		key   dedicatedKey
		usage *dedicatedUsage
		turn  bool
	}
	s.dedicatedMu.Lock()
	// A turn noted after this instant waits for the next tick.
	now := time.Now()
	candidates := make([]candidate, 0, len(s.dedicated))
	for key, usage := range s.dedicated {
		candidates = append(candidates, candidate{key, usage, usage.turn.After(usage.polled)})
	}
	s.dedicatedMu.Unlock()
	for _, c := range candidates {
		if !c.turn && (s.deps.Sessions.DedicatedActiveWork == nil || !s.deps.Sessions.DedicatedActiveWork(c.key.provider, c.key.accountID)) {
			continue
		}
		s.dedicatedMu.Lock()
		c.usage.polled = now
		s.dedicatedMu.Unlock()
		s.work.Go(c.usage.gate.Request)
	}
}
