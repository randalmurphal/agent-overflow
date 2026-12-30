package main

import (
	"sync"
	"time"
)

// windowLimiter is a bounded fixed-window counter per key. It protects the
// relay from challenge floods and per-grant/per-installation spam without
// adding external dependencies.
type windowLimiter struct {
	mu         sync.Mutex
	window     time.Duration
	limit      int
	maxEntries int
	buckets    map[string]rateBucket
}

type rateBucket struct {
	count   int
	resetAt time.Time
}

func newWindowLimiter(window time.Duration, limit, maxEntries int) *windowLimiter {
	return &windowLimiter{
		window:     window,
		limit:      limit,
		maxEntries: maxEntries,
		buckets:    make(map[string]rateBucket),
	}
}

func (l *windowLimiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok || !now.Before(b.resetAt) {
		if len(l.buckets) >= l.maxEntries {
			l.pruneLocked(now)
		}
		if len(l.buckets) >= l.maxEntries {
			// Hard ceiling reached under attack: fail closed for new keys.
			return false
		}
		l.buckets[key] = rateBucket{count: 1, resetAt: now.Add(l.window)}
		return true
	}
	if b.count >= l.limit {
		return false
	}
	b.count++
	l.buckets[key] = b
	return true
}

func (l *windowLimiter) pruneLocked(now time.Time) {
	for k, b := range l.buckets {
		if !now.Before(b.resetAt) {
			delete(l.buckets, k)
		}
	}
}
