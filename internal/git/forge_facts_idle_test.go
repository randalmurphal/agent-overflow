package git

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// An idle release drops every fact cache's expired entries and keeps the
// valid ones, however cold, and the ones that never expire, while they fit
// the cache's idle floor.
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

// An idle release trims each fact cache to its idle floor, least recently
// used first, so a busy session's facts do not stay resident at the full
// budget while the process idles.
func TestCoreReleaseIdleMemoryTrimsFactsToTheirIdleFloors(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_800_000_000, 0)
	core := NewCore()
	core.nowFn = func() time.Time { return at }
	valid := at.Add(time.Hour)

	type trimmed struct {
		name  string
		held  func() (int, int64)
		fill  func(i int)
		hot   func() bool
		floor int64
	}
	// Entries well under each cache's per-entry cap, filled past the
	// floor and within the budget, the last one put the most recent.
	forgeFill := func(c *factCache[ForgeFact]) func(int) {
		return func(i int) { c.put(fmt.Sprintf("k%d", i), ForgeFact{Text: strings.Repeat("x", 1<<10)}, valid) }
	}
	forgeHot := func(c *factCache[ForgeFact], last *int) func() bool {
		return func() bool { _, ok := c.lru.Peek(fmt.Sprintf("k%d", *last)); return ok }
	}
	github := core.forges["github"].(*githubForge).facts
	gitlab := core.forges["gitlab"].(*gitlabForge).facts
	lasts := make([]int, 4)
	cases := []trimmed{
		{"local", core.localFacts.held, forgeFill(core.localFacts), forgeHot(core.localFacts, &lasts[0]), localFactIdleBytes},
		{"github", github.held, forgeFill(github), forgeHot(github, &lasts[1]), forgeFactIdleBytes},
		{"gitlab", gitlab.held, forgeFill(gitlab), forgeHot(gitlab, &lasts[2]), forgeFactIdleBytes},
		{"blob images", core.blobImages.held, func(i int) {
			core.blobImages.put(fmt.Sprintf("b%d", i), BlobImage{OID: strings.Repeat("o", 1<<10)}, time.Time{})
		}, func() bool { _, ok := core.blobImages.lru.Peek(fmt.Sprintf("b%d", lasts[3])); return ok }, blobImageIdleBytes},
	}
	for i, tc := range cases {
		for n := 0; ; n++ {
			if _, bytes := tc.held(); bytes > 2*tc.floor {
				lasts[i] = n - 1
				break
			}
			if n == 100_000 {
				t.Fatalf("%s: could not fill past twice its idle floor", tc.name)
			}
			tc.fill(n)
		}
	}

	core.ReleaseIdleMemory()

	for _, tc := range cases {
		entries, bytes := tc.held()
		if bytes > tc.floor || entries == 0 {
			t.Errorf("%s: %d entries, %d bytes held after the release, want some and at most %d bytes", tc.name, entries, bytes, tc.floor)
		}
		if !tc.hot() {
			t.Errorf("%s: the release dropped the most recently used entry", tc.name)
		}
	}
}

// An idle release drops the status memos of workspaces no scan has
// touched for workspaceMemoTTL, which otherwise stay until another
// workspace's scan stores.
func TestCoreReleaseIdleMemoryDropsStaleWorkspaceMemos(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_800_000_000, 0)
	core := NewCore()
	core.nowFn = func() time.Time { return at }
	core.untrackedLines.store("/stale", map[string]untrackedLineEntry{"a": {lines: 1}}, at.Add(-workspaceMemoTTL-time.Second))
	core.untrackedLines.store("/fresh", map[string]untrackedLineEntry{"a": {lines: 1}}, at.Add(-time.Second))
	core.trackedChurnMemos.store("/stale", trackedChurnMemo{warm: true}, at.Add(-workspaceMemoTTL-time.Second))
	core.trackedChurnMemos.store("/fresh", trackedChurnMemo{warm: true}, at.Add(-time.Second))

	core.ReleaseIdleMemory()

	for _, check := range []struct {
		name     string
		snapshot func(string) bool
	}{
		{"untracked lines", func(cwd string) bool { _, ok := core.untrackedLines.snapshot(cwd); return ok }},
		{"tracked churn", func(cwd string) bool { _, ok := core.trackedChurnMemos.snapshot(cwd); return ok }},
	} {
		if check.snapshot("/stale") {
			t.Errorf("%s: the release kept a workspace untouched for over %v", check.name, workspaceMemoTTL)
		}
		if !check.snapshot("/fresh") {
			t.Errorf("%s: the release dropped a workspace scanned a second ago", check.name)
		}
	}
}
