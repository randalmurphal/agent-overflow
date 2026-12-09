package forgeapi

import (
	"net/http"
	"sync"

	"agent-overflow/internal/boundedcache"
)

// ETag store bounds from docs/architecture/forge-transport.md.
const (
	etagMaxEntries = 256
	etagMaxBytes   = 32 << 20
	// etagIdleBytes is what an idle trim keeps: the most recently
	// revalidated bodies, which the views on screen poll again first.
	etagIdleBytes = 4 << 20
)

type etagKey struct {
	host        string
	fingerprint string
	method      string
	url         string
}

// etagEntry is a validated answer: its ETag, body and the headers it came
// with (a 304 does not repeat pagination headers).
type etagEntry struct {
	etag   string
	body   []byte
	header http.Header
	size   int64
}

// etagStore holds the bodies conditional GETs revalidate, LRU-bounded by
// entry count and bytes. A host's entries go when its token changes.
type etagStore struct {
	mu  sync.Mutex
	lru *boundedcache.LRU[etagKey, *etagEntry]
}

func newETagStore() *etagStore {
	return newETagStoreWithBounds(etagMaxEntries, etagMaxBytes)
}

func newETagStoreWithBounds(maxEntries int, maxBytes int64) *etagStore {
	return &etagStore{
		lru: boundedcache.New(boundedcache.Config[etagKey, *etagEntry]{
			MaxEntries: maxEntries,
			MaxBytes:   maxBytes,
			Size:       func(_ etagKey, e *etagEntry) int64 { return e.size },
		}),
	}
}

// lookup returns the held entry and marks it used.
func (s *etagStore) lookup(key etagKey) (*etagEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lru.Get(key)
}

// store holds body under key, replacing any entry, and evicts the least
// recently used entries over either bound. A body larger than the byte
// bound is not held.
func (s *etagStore) store(key etagKey, etag string, body []byte, header http.Header) {
	size := int64(len(body) + headerSize(header) + len(key.url) + len(etag))
	s.mu.Lock()
	defer s.mu.Unlock()
	if size > s.lru.MaxBytes() {
		s.lru.Delete(key)
		return
	}
	entry := &etagEntry{etag: etag, body: append([]byte(nil), body...), header: header.Clone(), size: size}
	s.lru.Put(key, entry)
}

func (s *etagStore) remove(key etagKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lru.Delete(key)
}

// dropHost forgets every entry of host whose token is not keep ("" drops
// all of the host's entries).
func (s *etagStore) dropHost(host, keep string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lru.DeleteFunc(func(key etagKey, _ *etagEntry) bool {
		return key.host == host && key.fingerprint != keep
	})
}

// trimIdle evicts the least recently used entries until at most
// etagIdleBytes remain. An evicted body costs its next read one full
// response instead of a 304.
func (s *etagStore) trimIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lru.TrimToBytes(etagIdleBytes)
}

func (s *etagStore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lru.Clear()
}

func headerSize(h http.Header) int {
	n := 0
	for k, values := range h {
		for _, v := range values {
			n += len(k) + len(v)
		}
	}
	return n
}
