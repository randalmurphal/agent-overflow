package workspacefiles

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"agent-overflow/internal/testutil/waitfor"
)

func setupWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	dirs := []string{
		"src/components",
		"src/utils",
		"frontend/lib",
		".git/objects",
		"node_modules/fake-pkg",
		"dist/bundle",
		"build/output",
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	files := map[string]string{
		"README.md":                          "# Readme",
		"src/components/App.tsx":             "app",
		"src/components/Button.ts":           "button",
		"src/utils/helper.ts":                "helper",
		"frontend/lib/index.ts":              "index",
		".git/objects/abc":                   "ignored",
		"node_modules/fake-pkg/package.json": "ignored",
		"dist/bundle/app.js":                 "ignored",
		"build/output/main.bin":              "ignored",
	}
	for p, body := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", p, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	return root
}

func TestSearchIgnoresBuildDirs(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{})

	results, _, err := searcher.Search(root, "", 100)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	for _, r := range results {
		first := strings.SplitN(r.Path, "/", 2)[0]
		if _, ignored := IgnoredDirs[first]; ignored {
			t.Fatalf("result from ignored dir slipped through: %s", r.Path)
		}
	}
}

func TestSearchFuzzyMatchesFilename(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{})

	results, _, err := searcher.Search(root, "Button", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected Button match")
	}
	// The best match should be the exact filename, ranked first.
	if !strings.HasSuffix(results[0].Path, "Button.ts") {
		t.Fatalf("expected Button.ts first, got %q", results[0].Path)
	}
}

func TestSearchPrefixScoresHigherThanSubstring(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{})

	results, _, err := searcher.Search(root, "app", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected a match for 'app'")
	}
	if !strings.HasSuffix(results[0].Path, "App.tsx") {
		t.Fatalf("expected App.tsx ranked first, got %q", results[0].Path)
	}
}

func TestSearchReturnsDirectoriesToo(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{})

	results, _, err := searcher.Search(root, "components", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	foundDir := false
	for _, r := range results {
		if r.Path == "src/components" && r.Kind == "directory" {
			foundDir = true
			break
		}
	}
	if !foundDir {
		t.Fatalf("expected components directory in results, got %+v", results)
	}
}

func TestSearchIgnoresAtPrefixInQuery(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{})

	results, _, err := searcher.Search(root, "@README", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected @README to match README.md")
	}
	if results[0].Path != "README.md" {
		t.Fatalf("expected README.md first, got %q", results[0].Path)
	}
}

func TestSearchLimitCapsResults(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{})

	results, _, err := searcher.Search(root, "", 2)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected cap of 2, got %d", len(results))
	}
}

func TestSearchCachesResults(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{TTL: time.Hour})

	_, _, err := searcher.Search(root, "App", 10)
	if err != nil {
		t.Fatalf("first Search: %v", err)
	}

	// Delete the file: a fresh scan would miss it, but we should still see
	// the cached result because TTL is 1 hour.
	if err := os.Remove(filepath.Join(root, "src/components/App.tsx")); err != nil {
		t.Fatalf("remove App.tsx: %v", err)
	}

	results, _, err := searcher.Search(root, "App", 10)
	if err != nil {
		t.Fatalf("second Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected cached App match after delete")
	}
}

func TestSearchInvalidateForcesRescan(t *testing.T) {
	root := setupWorkspace(t)
	searcher := NewSearcher(Config{TTL: time.Hour})

	if _, _, err := searcher.Search(root, "App", 10); err != nil {
		t.Fatalf("first Search: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "src/components/App.tsx")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	searcher.Invalidate(root)

	results, _, err := searcher.Search(root, "App", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	for _, r := range results {
		if strings.HasSuffix(r.Path, "App.tsx") {
			t.Fatalf("stale cache: %s should be gone", r.Path)
		}
	}
}

func TestSearchReleasesExpiredIndices(t *testing.T) {
	rootA := setupWorkspace(t)
	searcher := NewSearcher(Config{TTL: 10 * time.Millisecond})

	if _, _, err := searcher.Search(rootA, "App", 10); err != nil {
		t.Fatalf("Search rootA: %v", err)
	}
	resident := func() bool {
		searcher.mu.Lock()
		defer searcher.mu.Unlock()
		_, ok := searcher.indices[rootA]
		return ok
	}
	// No other search happens: the index is released when it expires.
	waitfor.Until(t, "rootA's expired index to be released", func() bool { return !resident() })

	// A fresh index stays resident until it expires: its release is
	// scheduled for the TTL, not sooner.
	rootB := setupWorkspace(t)
	fresh := NewSearcher(Config{TTL: time.Hour})
	var scheduled []time.Duration
	fresh.afterFunc = func(d time.Duration, fn func()) *time.Timer {
		scheduled = append(scheduled, d)
		return time.AfterFunc(d, fn)
	}
	t.Cleanup(fresh.Close)
	if _, _, err := fresh.Search(rootB, "App", 10); err != nil {
		t.Fatalf("Search rootB: %v", err)
	}
	fresh.mu.Lock()
	_, bResident := fresh.indices[rootB]
	fresh.mu.Unlock()
	if !bResident || len(scheduled) != 1 || scheduled[0] != time.Hour {
		t.Fatalf("rootB resident = %v, release scheduled after %v; want resident with one release after the 1h TTL", bResident, scheduled)
	}

	// Re-searching the evicted root rebuilds transparently.
	results, _, err := searcher.Search(rootA, "App", 10)
	if err != nil {
		t.Fatalf("Search rootA after eviction: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected results after transparent rebuild")
	}
}

// An index's expiry timer finds a newer build in the slot when the index
// was invalidated and rebuilt; the newer build must stay.
func TestReleaseExpiredKeepsANewerIndex(t *testing.T) {
	searcher := NewSearcher(Config{TTL: time.Hour})
	fresh := &workspaceIndex{scannedAt: time.Now()}
	searcher.indices["root"] = fresh
	searcher.releaseExpired("root")
	if searcher.indices["root"] != fresh {
		t.Fatal("an expiry released an index that has not expired")
	}
	searcher.indices["root"] = &workspaceIndex{scannedAt: time.Now().Add(-2 * time.Hour)}
	searcher.releaseExpired("root")
	if _, ok := searcher.indices["root"]; ok {
		t.Fatal("an expired index stayed resident")
	}
}

// The index keeps up to maxEntries paths of a listing that can be far
// larger; no kept string may point into the listing.
func TestGitIndexDoesNotPinTheListing(t *testing.T) {
	listing := "src/App.tsx\x00src/lib/util.ts\x00README.md\x00"
	start := uintptr(unsafe.Pointer(unsafe.StringData(listing)))
	end := start + uintptr(len(listing))
	idx := indexGitPaths(listing, 100)
	if len(idx.entries) != 5 {
		t.Fatalf("entries = %+v, want 2 directories and 3 files", idx.entries)
	}
	for _, entry := range idx.entries {
		for _, kept := range []string{entry.Path, entry.ParentPath, entry.normalizedPath, entry.normalizedName} {
			if kept == "" {
				continue
			}
			if at := uintptr(unsafe.Pointer(unsafe.StringData(kept))); at >= start && at < end {
				t.Fatalf("%q of entry %q points into the listing", kept, entry.Path)
			}
		}
	}
}

// rankEntriesReference is the pre-top-k implementation (full stable sort +
// truncate). The bounded selection must return byte-identical output.
func rankEntriesReference(entries []searchableEntry, query string, limit int) []rankedEntry {
	var ranked []rankedEntry
	for _, entry := range entries {
		score := scoreEntry(entry, query)
		if score < 0 {
			continue
		}
		ranked = append(ranked, rankedEntry{entry: entry, score: score})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score < ranked[j].score
		}
		return ranked[i].entry.Path < ranked[j].entry.Path
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return ranked
}

func TestRankEntriesMatchesFullSortRandomized(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	segments := []string{"src", "lib", "app", "cmp", "util", "btn", "idx", "main", "test"}
	queries := []string{"", "a", "src", "btn", "main.ts", "sb", "zzz", "srcmain"}

	for trial := 0; trial < 200; trial++ {
		// Unique paths (an index never holds duplicates), heavy score ties:
		// short segment alphabet means many entries share prefixes, and the
		// empty query scores every entry 0 or 1.
		n := rng.Intn(400)
		entries := make([]searchableEntry, 0, n)
		seen := make(map[string]struct{}, n)
		for len(entries) < n {
			depth := 1 + rng.Intn(3)
			parts := make([]string, depth)
			for i := range parts {
				parts[i] = segments[rng.Intn(len(segments))]
			}
			path := strings.Join(parts, "/") + fmt.Sprintf("%d.ts", rng.Intn(50))
			if _, dup := seen[path]; dup {
				continue
			}
			seen[path] = struct{}{}
			kind := "file"
			if rng.Intn(4) == 0 {
				kind = "directory"
			}
			entries = append(entries, makeEntry(path, kind))
		}

		query := normalizeQuery(queries[rng.Intn(len(queries))])
		limit := 1 + rng.Intn(60)

		got := rankEntries(entries, query, limit)
		want := rankEntriesReference(entries, query, limit)
		if len(got) != len(want) {
			t.Fatalf("trial %d (query=%q limit=%d): len %d, want %d", trial, query, limit, len(got), len(want))
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("trial %d (query=%q limit=%d): position %d = %+v, want %+v",
					trial, query, limit, i, got[i], want[i])
			}
		}
	}
}

func TestSearchRequiresRoot(t *testing.T) {
	for _, tc := range []struct{ name, root, query string }{
		{"missing root", "/no/such/path/for/test", ""},
		{"empty root", "", "foo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := NewSearcher(Config{}).Search(tc.root, tc.query, 10); err == nil {
				t.Fatalf("Search(%q) succeeded, want an error", tc.root)
			}
		})
	}
}

func TestSubsequenceScore(t *testing.T) {
	if s := subsequenceScore("src/components/button.ts", "scbtn"); s < 0 {
		t.Fatalf("expected subsequence match, got %d", s)
	}
	if s := subsequenceScore("helper.ts", "zzz"); s >= 0 {
		t.Fatalf("expected no match, got %d", s)
	}
}

// TestGitCommandCannotAskForCredentials: the listing git runs with the
// prompt policy over whatever the user configured.
func TestGitCommandCannotAskForCredentials(t *testing.T) {
	t.Setenv("GCM_INTERACTIVE", "auto")
	t.Setenv("GIT_ASKPASS", "/usr/lib/ssh/user-askpass")
	cmd := gitCommand(t.Context(), t.TempDir(), "ls-files")
	last := map[string]string{}
	for _, entry := range cmd.Env {
		if name, value, ok := strings.Cut(entry, "="); ok {
			last[name] = value
		}
	}
	if last["GCM_INTERACTIVE"] != "never" || last["GIT_ASKPASS"] != "" || last["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("listing git can still prompt: GCM_INTERACTIVE=%q GIT_ASKPASS=%q GIT_TERMINAL_PROMPT=%q",
			last["GCM_INTERACTIVE"], last["GIT_ASKPASS"], last["GIT_TERMINAL_PROMPT"])
	}
}

func TestBuildIndexRespectsMaxEntries(t *testing.T) {
	root := setupWorkspace(t)
	idx, err := buildIndex(root, 3)
	if err != nil {
		t.Fatalf("buildIndex: %v", err)
	}
	if len(idx.entries) != 3 {
		t.Fatalf("expected exactly 3 entries, got %d", len(idx.entries))
	}
	if !idx.truncated {
		t.Fatal("expected truncated flag")
	}
}

func TestInvalidateOnlyDropsMatchingRootInFlight(t *testing.T) {
	rootA := setupWorkspace(t)
	rootB := setupWorkspace(t)

	origGit := gitCommand
	t.Cleanup(func() { gitCommand = origGit })

	enteredA := make(chan struct{})
	enteredB := make(chan struct{})
	release := make(chan struct{})
	var onceA, onceB sync.Once

	gitCommand = func(ctx context.Context, cwd string, args ...string) *exec.Cmd {
		switch cwd {
		case rootA:
			onceA.Do(func() { close(enteredA) })
			<-release
		case rootB:
			onceB.Do(func() { close(enteredB) })
			<-release
		}
		return exec.CommandContext(ctx, "printf", "src/components/App.tsx\\0")
	}

	s := NewSearcher(Config{TTL: time.Hour})
	errCh := make(chan error, 2)
	go func() {
		_, _, err := s.Search(rootA, "App", 10)
		errCh <- err
	}()
	go func() {
		_, _, err := s.Search(rootB, "App", 10)
		errCh <- err
	}()

	<-enteredA
	<-enteredB
	// Invalidating rootA while both builds are in flight must discard rootA's
	// stale build on completion without preventing rootB from caching.
	s.Invalidate(rootA)
	close(release)

	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("Search failed: %v", err)
		}
	}

	s.mu.Lock()
	_, hasA := s.indices[rootA]
	_, hasB := s.indices[rootB]
	s.mu.Unlock()
	if hasA {
		t.Fatal("invalidated in-flight build for rootA was cached")
	}
	if !hasB {
		t.Fatal("unrelated in-flight build for rootB was dropped by Invalidate(rootA)")
	}
}

func TestSearcherCloseStopsExpiryTimersAndClearsIndices(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "alpha.go"), []byte("package alpha\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	var scheduled []*time.Timer
	var callbacks []func()
	s := NewSearcher(Config{TTL: time.Hour})
	s.afterFunc = func(d time.Duration, fn func()) *time.Timer {
		callbacks = append(callbacks, fn)
		tm := time.AfterFunc(d, fn)
		scheduled = append(scheduled, tm)
		return tm
	}

	files, _, err := s.Search(root, "alpha", 10)
	if err != nil || len(files) != 1 {
		t.Fatalf("Search = (%v, %v), want 1 match", files, err)
	}
	if len(scheduled) != 1 {
		t.Fatalf("scheduled timers = %d, want 1", len(scheduled))
	}

	// Simulate a replacement build (index #2) while old callback #1 starts
	// racing with Timer.Stop(). Even if index #2 is already TTL-old, old
	// callback #1 must NOT clear index #2 or drop timer #2.
	s.Invalidate(root)
	if _, _, err := s.Search(root, "alpha", 10); err != nil {
		t.Fatalf("second Search: %v", err)
	}
	if len(scheduled) != 2 {
		t.Fatalf("scheduled timers after rebuild = %d, want 2", len(scheduled))
	}
	s.mu.Lock()
	s.indices[root].scannedAt = time.Now().Add(-2 * time.Hour)
	s.mu.Unlock()
	callbacks[0]()
	s.mu.Lock()
	stillHasIndex := s.indices[root] != nil
	s.mu.Unlock()
	if !stillHasIndex {
		t.Fatal("stale callback clobbered replacement index")
	}

	// Close must actually stop timer #2 (Stop() returns false when already
	// stopped; if Close omitted Stop(), Stop() would return true here).
	s.Close()
	if scheduled[1].Stop() {
		t.Fatal("timer #2 was still armed after Close()")
	}
	s.mu.Lock()
	afterIndices := len(s.indices)
	s.mu.Unlock()
	if afterIndices != 0 {
		t.Fatalf("after Close: indices=%d, want 0", afterIndices)
	}
}

// A listing past the byte limit stops git, keeps only whole paths, and is
// an index marked truncated rather than an error that falls back to a walk.
func TestBuildIndexFromGitCapsTheListing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake git is a POSIX shell pipeline")
	}
	origGit := gitCommand
	t.Cleanup(func() { gitCommand = origGit })
	gitCommand = func(ctx context.Context, cwd string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", `seq 1 200000 | sed 's|.*|listed/file-&.go|' | tr '\n' '\0'`)
	}

	const limit = 64 << 10
	idx, err := buildIndexFromGitCapped(t.TempDir(), 1_000_000, limit)
	if err != nil {
		t.Fatalf("buildIndexFromGitCapped: %v", err)
	}
	if !idx.truncated {
		t.Fatal("a listing past the limit is not marked truncated")
	}
	files := 0
	for _, entry := range idx.entries {
		if entry.Kind != "file" {
			continue
		}
		files++
		if !strings.HasPrefix(entry.Path, "listed/file-") || !strings.HasSuffix(entry.Path, ".go") {
			t.Fatalf("entry %q is a cut path", entry.Path)
		}
	}
	if files == 0 || files*len("listed/file-1.go") > limit {
		t.Fatalf("indexed %d files from a %d-byte limit", files, limit)
	}
}
