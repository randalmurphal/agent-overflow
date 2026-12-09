package git

import (
	"sync"
	"time"
)

// workspaceMemoTTL bounds how long a workspace's memo survives without a
// status scan touching it. Closed workspaces stop scanning, so their
// values age out on the next store's sweep instead of pinning one per
// historical cwd for the process lifetime.
const workspaceMemoTTL = 30 * time.Minute

// workspaceMemo holds what one status scan of a workspace leaves for the
// next, keyed by cwd. A value is immutable once stored: every scan builds
// a fresh one and replaces the last wholesale, so a snapshot handed to a
// concurrent scan is always safe to read. Concurrent scans of one cwd (a
// watcher refresh racing an RPC Status call) both store complete values
// and the last writer wins. The zero value is ready to use.
type workspaceMemo[T any] struct {
	mu      sync.Mutex
	epochs  keyEpochs
	entries map[string]workspaceMemoEntry[T]
}

type workspaceMemoEntry[T any] struct {
	canonical string
	lastUsed  time.Time
	value     T
}

// snapshot returns cwd's stored value.
func (m *workspaceMemo[T]) snapshot(cwd string) (T, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[cwd]
	return entry.value, ok
}

// beginRead snapshots cwd's stored value, captures its live canonical path
// outside the lock, and registers an active per-key epoch so ForgetWorktree
// rejects stale writebacks for cwd without disturbing sibling workspaces.
func (m *workspaceMemo[T]) beginRead(cwd string) (T, bool, string, uint64, func()) {
	canonical := CanonicalPath(cwd)
	m.mu.Lock()
	entry, ok := m.entries[cwd]
	epoch := m.epochs.begin(cwd, canonical)
	m.mu.Unlock()
	return entry.value, ok, canonical, epoch, func() {
		m.mu.Lock()
		m.epochs.end(cwd, canonical)
		m.mu.Unlock()
	}
}

// store replaces cwd's value and drops workspaces whose last store is
// past workspaceMemoTTL.
func (m *workspaceMemo[T]) store(cwd string, value T, now time.Time) {
	canonical := CanonicalPath(cwd)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storeLocked(cwd, canonical, value, now)
}

// storeIfEpoch replaces cwd's value only when no eviction bumped cwd's epoch
// since the scan started.
func (m *workspaceMemo[T]) storeIfEpoch(cwd, canonical string, value T, now time.Time, epoch uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.epochs.current(cwd, epoch) {
		return
	}
	m.storeLocked(cwd, canonical, value, now)
}

func (m *workspaceMemo[T]) storeLocked(cwd, canonical string, value T, now time.Time) {
	if m.entries == nil {
		m.entries = make(map[string]workspaceMemoEntry[T])
	}
	m.entries[cwd] = workspaceMemoEntry[T]{canonical: canonical, lastUsed: now, value: value}
	m.pruneExpiredLocked(now)
}

// pruneExpired drops workspaces whose last store is past workspaceMemoTTL
// at now, which the next store would drop anyway, so an idle process does
// not keep them until another scan.
func (m *workspaceMemo[T]) pruneExpired(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(now)
}

func (m *workspaceMemo[T]) pruneExpiredLocked(now time.Time) {
	for key, entry := range m.entries {
		if now.Sub(entry.lastUsed) > workspaceMemoTTL {
			delete(m.entries, key)
		}
	}
}

func (m *workspaceMemo[T]) discoverMatching(seen map[string]struct{}, add func(string)) {
	m.mu.Lock()
	for k, entry := range m.entries {
		if matchesPathSet(seen, k, entry.canonical) {
			add(k)
			add(entry.canonical)
		}
	}
	m.epochs.discoverMatching(seen, add)
	m.mu.Unlock()
}

func (m *workspaceMemo[T]) deleteMatching(seen map[string]struct{}) {
	m.mu.Lock()
	for k, entry := range m.entries {
		if matchesPathSet(seen, k, entry.canonical) {
			delete(m.entries, k)
		}
	}
	m.epochs.bumpMatching(seen)
	m.mu.Unlock()
}
