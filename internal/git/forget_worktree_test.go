package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/testutil"
)

func TestForgetWorktreeEvictsAllPerWorktreeCachesAndAliases(t *testing.T) {
	t.Parallel()

	repo, _ := testutil.InitGitRepoWithOrigin(t)
	sibling := filepath.Join(t.TempDir(), "sibling")
	testutil.RunGit(t, repo, "worktree", "add", "-b", "sib", sibling)

	alias := repo
	if runtime.GOOS != "windows" {
		alias = filepath.Join(t.TempDir(), "repo-alias")
		if err := os.Symlink(repo, alias); err != nil {
			t.Fatal(err)
		}
	}

	core := NewCore()
	// Warm every per-worktree cache on both alias and sibling.
	if _, err := core.CommonDir(alias); err != nil {
		t.Fatalf("CommonDir(alias): %v", err)
	}
	if _, err := core.CommonDir(sibling); err != nil {
		t.Fatalf("CommonDir(sibling): %v", err)
	}
	if core.resolveGitDir(alias) == "" || core.resolveGitDir(sibling) == "" {
		t.Fatal("resolveGitDir returned empty")
	}
	now := time.Now()
	core.recordOrigin(alias, originIdentity{known: true, url: "https://github.com/org/repo.git"}, now)
	core.recordOrigin(sibling, originIdentity{known: true, url: "https://github.com/org/repo.git"}, now)
	core.trackedChurnMemos.store(alias, trackedChurnMemo{warm: true}, now)
	core.trackedChurnMemos.store(sibling, trackedChurnMemo{warm: true}, now)
	core.untrackedLines.store(alias, map[string]untrackedLineEntry{"a": {lines: 1}}, now)
	core.untrackedLines.store(sibling, map[string]untrackedLineEntry{"b": {lines: 2}}, now)

	core.prCacheMu.Lock()
	core.prCache[prCacheKey(alias, "main")] = prCacheEntry{canonicalCwd: CanonicalPath(alias), url: "https://example/1", number: 1, storedAt: now, expiresAt: now.Add(time.Minute)}
	core.prCache[prCacheKey(sibling, "sib")] = prCacheEntry{canonicalCwd: CanonicalPath(sibling), url: "https://example/2", number: 2, storedAt: now, expiresAt: now.Add(time.Minute)}
	core.prCacheMu.Unlock()

	// Evict via canonical path; the symlink alias must also be cleared while sibling survives.
	core.ForgetWorktree(CanonicalPath(repo))

	core.commonDirCacheMu.RLock()
	_, aliasCommon := core.commonDirCache[alias]
	_, siblingCommon := core.commonDirCache[sibling]
	core.commonDirCacheMu.RUnlock()
	if aliasCommon || !siblingCommon {
		t.Fatalf("commonDirCache alias=%v sibling=%v, want false/true", aliasCommon, siblingCommon)
	}

	core.gitDirCacheMu.RLock()
	_, aliasGit := core.gitDirCache[alias]
	_, siblingGit := core.gitDirCache[sibling]
	core.gitDirCacheMu.RUnlock()
	if aliasGit || !siblingGit {
		t.Fatalf("gitDirCache alias=%v sibling=%v, want false/true", aliasGit, siblingGit)
	}

	core.forgeCacheMu.RLock()
	_, aliasForge := core.forgeCache[alias]
	_, siblingForge := core.forgeCache[sibling]
	core.forgeCacheMu.RUnlock()
	if aliasForge || !siblingForge {
		t.Fatalf("forgeCache alias=%v sibling=%v, want false/true", aliasForge, siblingForge)
	}

	core.prCacheMu.RLock()
	_, aliasPR := core.prCache[prCacheKey(alias, "main")]
	_, siblingPR := core.prCache[prCacheKey(sibling, "sib")]
	core.prCacheMu.RUnlock()
	if aliasPR || !siblingPR {
		t.Fatalf("prCache alias=%v sibling=%v, want false/true", aliasPR, siblingPR)
	}

	if _, ok := core.trackedChurnMemos.snapshot(alias); ok {
		t.Fatal("trackedChurnMemos retained alias")
	}
	if _, ok := core.trackedChurnMemos.snapshot(sibling); !ok {
		t.Fatal("trackedChurnMemos evicted sibling")
	}
	if _, ok := core.untrackedLines.snapshot(alias); ok {
		t.Fatal("untrackedLines retained alias")
	}
	if _, ok := core.untrackedLines.snapshot(sibling); !ok {
		t.Fatal("untrackedLines evicted sibling")
	}
}

func TestForgetProjectEvictsOutsideWorktreesRepoCachesAndActiveFetchFlight(t *testing.T) {
	t.Parallel()

	repoA, _ := testutil.InitGitRepoWithOrigin(t)
	outsideWtA := filepath.Join(t.TempDir(), "outside-wt-a")
	testutil.RunGit(t, repoA, "worktree", "add", "-b", "outside", outsideWtA)
	repoB, _ := testutil.InitGitRepoWithOrigin(t)

	core := NewCore()
	flightEntered := make(chan struct{})
	releaseFlight := make(chan struct{})
	core.fetchFn = func(_ context.Context, cwd string) error {
		if SameFilesystemPath(cwd, repoA) {
			close(flightEntered)
			<-releaseFlight
		}
		return nil
	}

	commonA, err := core.CommonDir(outsideWtA)
	if err != nil {
		t.Fatalf("CommonDir(outsideWtA): %v", err)
	}
	commonB, err := core.CommonDir(repoB)
	if err != nil {
		t.Fatalf("CommonDir(repoB): %v", err)
	}
	if core.resolveGitDir(outsideWtA) == "" {
		t.Fatal("resolveGitDir(outsideWtA) returned empty")
	}
	if !core.originRemote(outsideWtA).known {
		t.Fatal("originRemote(outsideWtA) did not resolve")
	}
	if !core.originRemote(repoB).known {
		t.Fatal("originRemote(repoB) did not resolve")
	}
	core.stampFetchCache(commonB)

	// Start an in-flight background fetch for repoA; ForgetProject while it is
	// paused must detach the flight and prevent its completion from stamping
	// fetchCache for commonA.
	fetchDone := make(chan struct{})
	go func() {
		defer close(fetchDone)
		_, _ = core.FetchRemotesBackground(context.Background(), repoA)
	}()
	<-flightEntered

	core.ForgetProject(repoA)
	close(releaseFlight)
	<-fetchDone

	core.commonDirCacheMu.RLock()
	_, hasOutsideA := core.commonDirCache[outsideWtA]
	_, hasB := core.commonDirCache[repoB]
	core.commonDirCacheMu.RUnlock()
	if hasOutsideA || !hasB {
		t.Fatalf("commonDirCache outsideA=%v repoB=%v, want false/true", hasOutsideA, hasB)
	}

	core.gitDirCacheMu.RLock()
	_, hasGitDirA := core.gitDirCache[outsideWtA]
	core.gitDirCacheMu.RUnlock()
	if hasGitDirA {
		t.Fatal("gitDirCache retained outside linked worktree of repoA")
	}

	core.repoMetaMu.RLock()
	_, hasMetaA := core.originCache[commonA]
	_, hasMetaB := core.originCache[commonB]
	core.repoMetaMu.RUnlock()
	if hasMetaA || !hasMetaB {
		t.Fatalf("originCache A=%v B=%v, want false/true", hasMetaA, hasMetaB)
	}

	core.fetchCacheMu.RLock()
	_, hasFetchA := core.fetchCache[commonA]
	_, hasFetchB := core.fetchCache[commonB]
	inFlightA, epochCountA := core.fetchEpochs.activeCounts()
	core.fetchCacheMu.RUnlock()
	if hasFetchA || !hasFetchB {
		t.Fatalf("fetchCache A=%v B=%v, want false/true", hasFetchA, hasFetchB)
	}
	if inFlightA != 0 || epochCountA != 0 {
		t.Fatalf("fetchEpochs not empty at rest: inFlight=%d epochs=%d", inFlightA, epochCountA)
	}
}

func TestForgetProjectDoesNotEvictEnclosingRepoOrUnrelatedExtraWorktree(t *testing.T) {
	t.Parallel()

	parentRepo, _ := testutil.InitGitRepoWithOrigin(t)
	nestedDir := filepath.Join(parentRepo, "nested-project")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repoB, _ := testutil.InitGitRepoWithOrigin(t)

	core := NewCore()
	parentCommon, err := core.CommonDir(parentRepo)
	if err != nil {
		t.Fatalf("CommonDir(parentRepo): %v", err)
	}
	commonB, err := core.CommonDir(repoB)
	if err != nil {
		t.Fatalf("CommonDir(repoB): %v", err)
	}
	core.stampFetchCache(parentCommon)
	core.stampFetchCache(commonB)

	// nestedDir has no .git of its own inside parentRepo; ForgetProject(nestedDir)
	// must NOT resolve up to parentRepo and evict parentCommon.
	core.ForgetProject(nestedDir)
	if !core.fetchIsFresh(parentCommon) {
		t.Fatal("ForgetProject(nestedDir) evicted enclosing parent repository fetch cache")
	}

	// Passing an unrelated repo B in extraWorktrees must NOT evict repo B.
	core.ForgetProject(parentRepo, repoB)
	if core.fetchIsFresh(parentCommon) {
		t.Fatal("ForgetProject(parentRepo) did not evict parentRepo")
	}
	if !core.fetchIsFresh(commonB) {
		t.Fatal("ForgetProject(parentRepo, repoB) evicted unrelated repoB")
	}
}

func TestRemoveWorktreeForceEvictsAllPerWorktreeCaches(t *testing.T) {
	t.Parallel()

	repo := initGitRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	testutil.RunGit(t, repo, "worktree", "add", "-b", "topic", wt)

	core := NewCore()
	now := time.Now()
	if _, err := core.CommonDir(wt); err != nil {
		t.Fatalf("CommonDir: %v", err)
	}
	if core.resolveGitDir(wt) == "" {
		t.Fatal("resolveGitDir returned empty")
	}
	core.recordOrigin(wt, originIdentity{known: true, url: "https://github.com/org/repo.git"}, now)
	core.trackedChurnMemos.store(wt, trackedChurnMemo{warm: true}, now)
	core.untrackedLines.store(wt, map[string]untrackedLineEntry{"f": {lines: 1}}, now)

	if err := core.RemoveWorktreeForce(repo, wt, true); err != nil {
		t.Fatalf("RemoveWorktreeForce: %v", err)
	}

	core.forgeCacheMu.RLock()
	_, hasForge := core.forgeCache[wt]
	core.forgeCacheMu.RUnlock()
	if hasForge {
		t.Fatal("RemoveWorktreeForce left forgeCache entry behind")
	}
	if _, ok := core.trackedChurnMemos.snapshot(wt); ok {
		t.Fatal("RemoveWorktreeForce left trackedChurnMemos entry behind")
	}
	if _, ok := core.untrackedLines.snapshot(wt); ok {
		t.Fatal("RemoveWorktreeForce left untrackedLines entry behind")
	}
}

func TestPRObservationFIFOOrderAndInvalidationPreservesLookupResult(t *testing.T) {
	t.Parallel()

	core := NewCore()
	blockFirst := make(chan struct{})
	firstEntered := make(chan struct{})
	var mu sync.Mutex
	var delivered []int
	core.SetOpenPRObserver(func(obs OpenPRObservation) {
		if obs.PR != nil && obs.PR.Number == 1 {
			close(firstEntered)
			<-blockFirst
		}
		mu.Lock()
		if obs.PR != nil {
			delivered = append(delivered, obs.PR.Number)
		}
		mu.Unlock()
	})

	now := time.Now()
	core.prCacheMu.Lock()
	ok1 := core.storePRLookupLocked("/wt", prCacheKey("/wt", "b1"), 0, now, prCacheEntry{
		canonicalCwd: "/wt", url: "https://example/1", number: 1, expiresAt: now.Add(time.Minute),
	})
	if ok1 {
		core.prObserveQueue = append(core.prObserveQueue, OpenPRObservation{Cwd: "/wt", CanonicalCwd: "/wt", Branch: "b1", PR: &GitPR{Number: 1}})
	}
	core.prCacheMu.Unlock()
	if !ok1 {
		t.Fatal("store #1 failed")
	}
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		core.flushOpenPRObservations()
	}()
	<-firstEntered

	// Enqueue #2 while #1 is in the observer callback: flush #2 must wait and
	// deliver strictly after #1 in FIFO commit order.
	core.prCacheMu.Lock()
	ok2 := core.storePRLookupLocked("/wt", prCacheKey("/wt", "b1"), 0, now.Add(time.Second), prCacheEntry{
		canonicalCwd: "/wt", url: "https://example/2", number: 2, expiresAt: now.Add(time.Minute),
	})
	if ok2 {
		core.prObserveQueue = append(core.prObserveQueue, OpenPRObservation{Cwd: "/wt", CanonicalCwd: "/wt", Branch: "b1", PR: &GitPR{Number: 2}})
	}
	core.prCacheMu.Unlock()
	if !ok2 {
		t.Fatal("store #2 failed")
	}
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		core.flushOpenPRObservations()
	}()

	close(blockFirst)
	<-done1
	<-done2

	mu.Lock()
	got := append([]int(nil), delivered...)
	mu.Unlock()
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("delivered order = %v, want [1 2]", got)
	}

	core.prCacheMu.RLock()
	queued := len(core.prObserveQueue)
	inFlight, epochs := core.prEpochs.activeCounts()
	core.prCacheMu.RUnlock()
	if queued != 0 || inFlight != 0 || epochs != 0 {
		t.Fatalf("PR observation state not empty at rest: queued=%d inFlight=%d epochs=%d", queued, inFlight, epochs)
	}
}

func TestFetchOriginRespectsCancelledContextOnColdProbe(t *testing.T) {
	t.Parallel()

	repo := initGitRepo(t)
	core := NewCore()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := core.FetchOrigin(ctx, repo); !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchOrigin(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := core.CommonDirContext(ctx, repo); !errors.Is(err, context.Canceled) {
		t.Fatalf("CommonDirContext(cancelled) = %v, want context.Canceled", err)
	}
}

type stubForge struct {
	nullForge
	listFn func(ctx context.Context, cwd, branch string) ([]GitPR, error)
}

func (f stubForge) ListOpenPRs(ctx context.Context, cwd, branch string) ([]GitPR, error) {
	return f.listFn(ctx, cwd, branch)
}

func TestLookupOpenPRInvalidatedMidFlightStillReturnsFetchedPRWithoutCaching(t *testing.T) {
	t.Parallel()

	repo, _ := testutil.InitGitRepoWithOrigin(t)
	testutil.RunGit(t, repo, "checkout", "-b", "feat/pr")
	testutil.RunGit(t, repo, "push", "-q", "origin", "feat/pr")
	testutil.RunGit(t, repo, "remote", "set-url", "origin", "https://github.com/org/repo.git")

	core := NewCore()
	var observed int
	core.SetOpenPRObserver(func(OpenPRObservation) { observed++ })
	core.forges["github"] = stubForge{
		listFn: func(_ context.Context, cwd, _ string) ([]GitPR, error) {
			// Invalidate mid-flight (e.g. second status subscriber attaches).
			core.InvalidatePRCache(cwd)
			return []GitPR{{URL: "https://github.com/org/repo/pull/42", Number: 42}}, nil
		},
	}

	url, number, lookupErr := core.lookupOpenPR(context.Background(), repo, "feat/pr")
	if lookupErr != "" || number != 42 || url != "https://github.com/org/repo/pull/42" {
		t.Fatalf("lookupOpenPR = (%q, %d, %q), want PR #42", url, number, lookupErr)
	}
	if observed != 0 {
		t.Fatalf("superseded lookup observed %d times, want 0", observed)
	}
	if _, _, _, current := core.lookupOpenPRCached(repo, "feat/pr"); current {
		t.Fatal("superseded lookup should not populate prCache as current")
	}
}
