package providerlifecycleapp

import (
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	claudeprovider "agent-overflow/internal/provider/claude"
)

const rateLimitResetJitterTolerance = time.Minute

// RememberEvent observes the provider:usage channel before root publishes it.
// Persistence remains synchronous and precedes bus emission, matching the
// original event ordering. Deps.OnReading follows persistence, on the
// emitter's goroutine.
func (s *Service) RememberEvent(evt eventchan.Event) {
	if evt.Name() != eventchan.ProviderUsage {
		return
	}
	var usage provider.UsageEvent
	switch value := evt.Data().(type) {
	case provider.UsageEvent:
		usage = value
	case *provider.UsageEvent:
		if value == nil {
			return
		}
		usage = *value
	default:
		return
	}
	if usage.Action != "rate_limits" || usage.RateLimits == nil {
		return
	}
	incoming := CloneSnapshot(*usage.RateLimits)
	providerName := strings.TrimSpace(incoming.Provider)
	if providerName == "" || len(incoming.Limits) == 0 {
		return
	}
	incoming.Provider = providerName
	cacheKey := CacheKey(providerName, incoming.AccountID)
	s.cacheMu.Lock()
	merged, changed := MergeSnapshot(s.cache[cacheKey], incoming)
	if changed {
		s.cache[cacheKey] = merged
	}
	s.cacheMu.Unlock()
	// A dedicated account's reading is served from the cache alone; the
	// persisted readings and auto-switch are the pool's.
	dedicated := incoming.AccountID != "" && s.deps.Accounts.Dedicated != nil &&
		s.deps.Accounts.Dedicated(providerName, incoming.AccountID)
	if changed && incoming.AccountID != "" && !dedicated && s.deps.Accounts.RememberRateLimit != nil {
		if err := s.deps.Accounts.RememberRateLimit(providerName, incoming.AccountID, merged); err != nil {
			log.Printf("rate limits: persist %s account %s: %v", providerName, incoming.AccountID, err)
		}
	}
	if s.deps.OnReading != nil && !dedicated {
		s.deps.OnReading(providerName, incoming.AccountID)
	}
}

// MergeSnapshot applies per-limit/window freshness. A partial reading whose
// reset boundary is older than the cached one is discarded, and same-window
// jitter in the boundary keeps the cached value.
//
// Merging is per-entry because some readings are PARTIAL: a Codex wire event
// carries one bucket, Claude's header fallback carries two and can never see
// a model-scoped bucket. A reading that marks itself Complete is the whole
// answer for the account: every limit it names replaces the cached one
// whatever the boundaries say. A cached boundary can be wrong, and a wrong
// LATER boundary would otherwise reject every true reading until it passed.
// A Complete reading also DROPS cached limits it omits: a provider removes a
// bucket from its answer once the bucket has no usage, which is exactly what
// a mid-window reset produces, and an additive-only merge kept
// the pre-reset percentage for the rest of the window (2026-09-01: a Fable
// weekly row frozen at 90% while session and all-models correctly read 0%).
//
// Within the same window the NEWEST reading wins, even when its used-percent
// is lower. Every feed (the Codex wire, the HTTP/app-server probes)
// reports the server's current answer, and the server legitimately lowers
// same-window utilization — a limit increase, or an outright server-side
// usage reset under an unchanged boundary (2026-09-01: Anthropic manually
// reset weekly usage mid-window, 46%→4% with the same resetsAt, and a
// keep-the-max rule froze the stale figure until the window rolled,
// surviving refresh and restart alike).
// The only regression a max rule ever prevented was the sub-percent race of a
// probe observed just before a turn landing just after it, which the next
// reading corrects.
func MergeSnapshot(current, incoming provider.RateLimitsSnapshot) (provider.RateLimitsSnapshot, bool) {
	original := current
	if current.Provider == "" {
		current.Provider = incoming.Provider
	}
	current, normalizedCurrent := NormalizeSnapshot(current)
	incoming, _ = NormalizeSnapshot(incoming)
	merged := CloneSnapshot(current)
	if merged.Provider == "" {
		merged.Provider = incoming.Provider
	}
	if merged.AccountID == "" {
		merged.AccountID = incoming.AccountID
	}
	indexByWindow := make(map[string]int, len(merged.Limits))
	for i, entry := range merged.Limits {
		indexByWindow[entryKey(entry)] = i
	}
	changed := normalizedCurrent
	for _, entry := range incoming.Limits {
		if strings.TrimSpace(entry.LimitID) == "" {
			continue
		}
		key := entryKey(entry)
		if index, exists := indexByWindow[key]; exists {
			prior := merged.Limits[index]
			resetOrder := compareResetBoundaries(prior.ResetsAt, entry.ResetsAt)
			if resetOrder < 0 && !incoming.Complete {
				continue
			}
			if resetOrder == 0 {
				entry.ResetsAt = prior.ResetsAt
			}
			if prior == entry {
				continue
			}
			merged.Limits[index] = entry
			changed = true
			continue
		}
		indexByWindow[key] = len(merged.Limits)
		merged.Limits = append(merged.Limits, entry)
		changed = true
	}
	if incoming.Complete {
		present := make(map[string]struct{}, len(incoming.Limits))
		for _, entry := range incoming.Limits {
			if strings.TrimSpace(entry.LimitID) == "" {
				continue
			}
			present[entryKey(entry)] = struct{}{}
		}
		kept := merged.Limits[:0]
		for _, entry := range merged.Limits {
			if _, ok := present[entryKey(entry)]; !ok {
				changed = true
				continue
			}
			kept = append(kept, entry)
		}
		merged.Limits = kept
	}
	if !changed {
		return original, false
	}
	// The cache is a union of readings, never a reading itself. Leaving
	// Complete set here would let the persisted snapshot prune a live one on
	// the next boot, which is the opposite of what this flag is for.
	merged.Complete = false
	if incoming.UpdatedAt > merged.UpdatedAt {
		merged.UpdatedAt = incoming.UpdatedAt
	}
	sort.Slice(merged.Limits, func(i, j int) bool {
		if merged.Limits[i].LimitID != merged.Limits[j].LimitID {
			return merged.Limits[i].LimitID < merged.Limits[j].LimitID
		}
		return merged.Limits[i].WindowMins < merged.Limits[j].WindowMins
	})
	return merged, true
}

func compareResetBoundaries(prior, candidate int64) int {
	toleranceSeconds := int64(rateLimitResetJitterTolerance / time.Second)
	switch {
	case candidate < prior-toleranceSeconds:
		return -1
	case candidate > prior+toleranceSeconds:
		return 1
	default:
		return 0
	}
}

func entryKey(entry provider.RateLimitEntry) string {
	return strings.ToLower(strings.TrimSpace(entry.LimitID)) + "\x00" + strconv.Itoa(entry.WindowMins)
}

func CacheKey(providerName, accountID string) string { return providerName + "\x00" + accountID }

func CloneSnapshot(snapshot provider.RateLimitsSnapshot) provider.RateLimitsSnapshot {
	snapshot.Limits = append([]provider.RateLimitEntry(nil), snapshot.Limits...)
	return snapshot
}

func NormalizeSnapshot(snapshot provider.RateLimitsSnapshot) (provider.RateLimitsSnapshot, bool) {
	if strings.EqualFold(strings.TrimSpace(snapshot.Provider), string(provider.Claude)) {
		return claudeprovider.NormalizeRateLimitsSnapshot(snapshot)
	}
	return snapshot, false
}

// Forget removes one account snapshot and publishes the removal after the
// cache mutation.
func (s *Service) Forget(providerName, accountID string) {
	s.cacheMu.Lock()
	delete(s.cache, CacheKey(providerName, accountID))
	s.cacheMu.Unlock()
	if s.deps.Emit != nil {
		s.deps.Emit(provider.UsageChannel.With(provider.UsageEvent{
			Action: "rate_limits_removed",
			RateLimits: &provider.RateLimitsSnapshot{
				Provider: providerName, AccountID: accountID,
			},
		}))
	}
}

// Reset forgets every cached reading, the turn activity that paces polling
// and every server hold, as a fresh process would start, and publishes each
// reading's removal after the cache mutation. The harness reset is its
// caller: one spec's readings must not be the next spec's.
func (s *Service) Reset() {
	s.cacheMu.Lock()
	cleared := make([]provider.RateLimitsSnapshot, 0, len(s.cache))
	for _, snapshot := range s.cache {
		cleared = append(cleared, provider.RateLimitsSnapshot{Provider: snapshot.Provider, AccountID: snapshot.AccountID})
	}
	clear(s.cache)
	s.cacheMu.Unlock()
	s.activityMu.Lock()
	clear(s.activity)
	s.activityMu.Unlock()
	s.dedicatedMu.Lock()
	clear(s.dedicated)
	s.dedicatedMu.Unlock()
	s.backoff.Clear()
	if s.deps.Emit == nil {
		return
	}
	for i := range cleared {
		s.deps.Emit(provider.UsageChannel.With(provider.UsageEvent{Action: "rate_limits_removed", RateLimits: &cleared[i]}))
	}
}

// Snapshot returns a copy of the cached snapshot for one account.
func (s *Service) Snapshot(providerName, accountID string) (provider.RateLimitsSnapshot, bool) {
	providerName = provider.UsageProviderFamily(providerName)
	s.cacheMu.RLock()
	snapshot, ok := s.cache[CacheKey(providerName, accountID)]
	s.cacheMu.RUnlock()
	if !ok {
		return provider.RateLimitsSnapshot{}, false
	}
	return CloneSnapshot(snapshot), true
}

// Snapshots returns a sorted defensive copy for the Wails façade.
func (s *Service) Snapshots() []provider.RateLimitsSnapshot {
	s.cacheMu.RLock()
	snapshots := make([]provider.RateLimitsSnapshot, 0, len(s.cache))
	for _, snapshot := range s.cache {
		snapshots = append(snapshots, CloneSnapshot(snapshot))
	}
	s.cacheMu.RUnlock()
	sort.Slice(snapshots, func(i, j int) bool {
		if snapshots[i].Provider != snapshots[j].Provider {
			return snapshots[i].Provider < snapshots[j].Provider
		}
		return snapshots[i].AccountID < snapshots[j].AccountID
	})
	return snapshots
}

// Hydrate loads persisted account snapshots and repairs normalized Claude rows.
func (s *Service) Hydrate() {
	if s.deps.Accounts.List == nil {
		return
	}
	type repair struct {
		providerName string
		accountID    string
		snapshot     provider.RateLimitsSnapshot
	}
	var repairs []repair
	s.cacheMu.Lock()
	for _, kind := range provider.StandaloneProviders() {
		providerName := string(kind)
		for _, account := range s.deps.Accounts.List(providerName) {
			if account.RateLimits == nil {
				continue
			}
			snapshot := CloneSnapshot(*account.RateLimits)
			snapshot.Provider = providerName
			snapshot.AccountID = account.ID
			if normalized, changed := NormalizeSnapshot(snapshot); changed {
				snapshot = normalized
				repairs = append(repairs, repair{providerName, account.ID, snapshot})
			}
			s.cache[CacheKey(providerName, account.ID)] = snapshot
		}
	}
	s.cacheMu.Unlock()
	for _, repair := range repairs {
		if s.deps.Accounts.RememberRateLimit != nil {
			if err := s.deps.Accounts.RememberRateLimit(repair.providerName, repair.accountID, repair.snapshot); err != nil {
				log.Printf("rate limits: repair cached %s account %s: %v", repair.providerName, repair.accountID, err)
			}
		}
	}
}
