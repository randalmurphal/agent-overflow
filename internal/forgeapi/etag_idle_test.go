package forgeapi

import (
	"fmt"
	"testing"
)

// An idle trim keeps the most recently used bodies up to etagIdleBytes.
func TestETagStoreIdleTrimKeepsTheWarmFloor(t *testing.T) {
	t.Parallel()
	s := newETagStore()
	s.trimIdle() // empty: nothing to do
	body := make([]byte, 1<<20)
	keys := make([]etagKey, 2*etagIdleBytes/len(body)+1)
	for i := range keys {
		keys[i] = etagKey{host: "github.com", url: fmt.Sprintf("https://api.github.com/r/%d", i)}
		s.store(keys[i], `"tag"`, body, nil)
	}
	s.trimIdle()
	s.mu.Lock()
	bytes := s.lru.Bytes()
	s.mu.Unlock()
	if bytes > etagIdleBytes || bytes < etagIdleBytes-int64(len(body))-1024 {
		t.Fatalf("after the trim %d bytes remain, want within one entry under %d", bytes, etagIdleBytes)
	}
	if _, ok := s.lookup(keys[len(keys)-1]); !ok {
		t.Fatal("the most recently stored body was evicted")
	}
	if _, ok := s.lookup(keys[0]); ok {
		t.Fatal("the least recently used body survived the trim")
	}
}
