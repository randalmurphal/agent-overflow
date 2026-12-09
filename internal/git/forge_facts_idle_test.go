package git

import (
	"testing"
	"time"
)

// An idle release drops every fact cache's expired entries and keeps the
// valid ones, however cold, and the ones that never expire.
func TestCoreReleaseIdleMemoryPrunesExpiredFacts(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_800_000_000, 0)
	core := NewCore()
	core.nowFn = func() time.Time { return at }
	core.ReleaseIdleMemory() // empty caches: nothing to do

	facts := map[string]*factCache[ForgeFact]{
		"local":  core.localFacts,
		"github": core.forges["github"].(*githubForge).facts,
		"gitlab": core.forges["gitlab"].(*gitlabForge).facts,
	}
	for _, cache := range facts {
		cache.put("expired", ForgeFact{Title: "old"}, at.Add(-time.Second))
		cache.put("due", ForgeFact{Title: "due"}, at)
		cache.put("valid", ForgeFact{Title: "valid"}, at.Add(time.Minute))
		cache.put("forever", ForgeFact{Title: "forever"}, time.Time{})
	}
	core.blobImages.put("expired", BlobImage{OID: "a"}, at.Add(-time.Second))
	core.blobImages.put("forever", BlobImage{OID: "b"}, time.Time{})

	core.ReleaseIdleMemory()

	for name, cache := range facts {
		if entries, _ := cache.held(); entries != 2 {
			t.Errorf("%s: %d entries held after the release, want the valid and the unexpiring", name, entries)
		}
		for _, key := range []string{"valid", "forever"} {
			if _, ok := cache.lru.Peek(key); !ok {
				t.Errorf("%s: the release dropped %q", name, key)
			}
		}
	}
	if entries, _ := core.blobImages.held(); entries != 1 {
		t.Errorf("blob images: %d entries held after the release, want 1", entries)
	}
}
