package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"
)

// ProbeCacheKey identifies one probe answer. Every dimension a probe's
// result can legitimately depend on belongs here, because the cost of
// omitting one is serving another environment's identity:
//
//   - Binary — a second CLI install can be a different version, or point
//     at a different backend entirely.
//   - AccountID — the managed account whose credentials are installed.
//     "" means unmanaged (no account store attached).
//   - WorkDir — the directory the probe subprocess runs in. Both CLIs
//     discover project-scoped configuration by walking up from their cwd,
//     and a project `.claude/settings.json` env block can redirect the CLI
//     to an entirely different backend (CLAUDE_CODE_USE_BEDROCK and
//     friends). A cwd-blind key would let one project's answer stand in
//     for every other project's, and for the canonical home.
//   - EnvFingerprint — a digest of the user's custom environment for the
//     provider (settings.ProviderEnvVars). ANTHROPIC_BASE_URL and a proxy
//     configuration decide which backend answers "who am I", which is the
//     same class of dimension as WorkDir: without it, editing the base URL
//     would keep serving the previous backend's identity for the rest of the
//     TTL while sessions already ran against the new one. A digest rather
//     than the values because the encoded key is a long-lived in-memory map
//     key and a custom environment may hold a credential.
//
// Field-tagged struct rather than a hand-rolled string: adding a dimension
// later is one edit here plus a compile error at any site still building
// the old encoding, instead of a silent key collision.
type ProbeCacheKey struct {
	Binary         string
	AccountID      string
	WorkDir        string
	EnvFingerprint string
}

// WithAccount is the same probe's identity filed under accountID. The
// account a probe adopts is the one dimension that may differ from the one it
// started under; every other dimension is what produced the answer, so a key
// rebuilt from settings after the probe could name an environment that never
// answered.
func (k ProbeCacheKey) WithAccount(accountID string) ProbeCacheKey {
	k.AccountID = accountID
	return k
}

// EnvFingerprint digests an override environment into the stable, secret-free
// value ProbeCacheKey carries. Sorted so map iteration order can't produce two
// fingerprints for one environment, and length-prefixed so no pair of
// name/value splits can encode to the same bytes. An empty or nil environment
// fingerprints as "" so keys built before this dimension existed keep their
// encoding.
func EnvFingerprint(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	slices.Sort(names)
	var encoded []byte
	for _, name := range names {
		encoded = fmt.Appendf(encoded, "%d:%s=%d:%s\n", len(name), name, len(env[name]), env[name])
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// ProbeCache stores recent AccountInfo results keyed by ProbeCacheKey.
// Results older than TTL are considered stale. Safe for concurrent use.
//
// Provider-agnostic: values are the shared `AccountInfo` shape. Both
// Claude and Codex probes instantiate one to memoize zero-token startup
// probes — the cache itself has no provider-specific behavior, so a single
// implementation here keeps the two probe packages in sync as the cache
// contract evolves (eviction hooks, observability, error caching).
type ProbeCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	entries map[ProbeCacheKey]probeCacheEntry
}

type probeCacheEntry struct {
	info    AccountInfo
	storeAt time.Time
}

// NewProbeCache returns a fresh cache with the given entry lifetime.
func NewProbeCache(ttl time.Duration) *ProbeCache {
	return &ProbeCache{
		ttl:     ttl,
		now:     time.Now,
		entries: make(map[ProbeCacheKey]probeCacheEntry),
	}
}

// Get returns a cached AccountInfo for the key, if present and not expired.
// Stale entries are deleted on read and pruned on Set.
func (c *ProbeCache) Get(key ProbeCacheKey) (AccountInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[key]
	if !ok {
		return AccountInfo{}, false
	}
	if c.now().Sub(entry.storeAt) > c.ttl {
		delete(c.entries, key)
		return AccountInfo{}, false
	}
	return entry.info, true
}

// Set stores an AccountInfo under the given key and prunes expired entries.
func (c *ProbeCache) Set(key ProbeCacheKey, info AccountInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	for k, e := range c.entries {
		if now.Sub(e.storeAt) > c.ttl {
			delete(c.entries, k)
		}
	}
	c.entries[key] = probeCacheEntry{info: info, storeAt: now}
}

// Invalidate removes the entry for a single key. Called from
// user-initiated recheck paths (e.g. the auth banner's "Recheck Auth"
// button) so the next probe sees fresh authentication state instead
// of the cached pre-login zero-value. No-op when the key is absent.
func (c *ProbeCache) Invalidate(key ProbeCacheKey) {
	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.entries, key)
}
