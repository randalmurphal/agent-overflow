package worktreewatch

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
)

// recorder counts OnChange calls per project, keeps the removals each call
// reported, and lets a test wait for the next one.
type recorder struct {
	mu      sync.Mutex
	calls   map[string]int
	removed map[string][][]string
	wake    chan struct{}
}

func newRecorder() *recorder {
	return &recorder{calls: make(map[string]int), removed: make(map[string][][]string), wake: make(chan struct{}, 64)}
}

func (r *recorder) onChange(project string, removed []string) {
	r.mu.Lock()
	r.calls[project]++
	r.removed[project] = append(r.removed[project], removed)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// removals returns the removed list of every call for project, in order.
func (r *recorder) removals(project string) [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.removed[project]...)
}

func (r *recorder) count(project string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[project]
}

// waitCount blocks until project has been reported at least n times.
func (r *recorder) waitCount(t *testing.T, project string, n int, within time.Duration) {
	t.Helper()
	deadline := time.After(within)
	for r.count(project) < n {
		select {
		case <-r.wake:
		case <-deadline:
			t.Fatalf("project %s reported %d times, want at least %d within %s", project, r.count(project), n, within)
		}
	}
}

// assertNoMore proves nothing further is reported for project during quiet.
// It is a negative window: it checks that timed reads of an unchanged
// registry (liveness, polling) report nothing, and those reads leave no
// state a test can wait on.
func (r *recorder) assertNoMore(t *testing.T, project string, quiet time.Duration) {
	t.Helper()
	before := r.count(project)
	time.Sleep(quiet)
	if after := r.count(project); after != before {
		t.Fatalf("project %s reported %d more times during a quiet window", project, after-before)
	}
}

// assertSettled waits until the manager's last read of project matches the
// registry on disk and no OnChange call for it runs or is owed, then
// requires the report count to be want. With the disk unchanged from then
// on, no later read can report again.
func assertSettled(t *testing.T, m *Manager, rec *recorder, project string, want int) {
	t.Helper()
	waitfor.Within(t, 5*time.Second, "the manager to settle on "+project, func() bool {
		current, err := snapshot(project)
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		pw := m.projects[project]
		return pw != nil && pw.initialized && !pw.running && !pw.rerun && slices.Equal(pw.last, current)
	})
	if got := rec.count(project); got != want {
		t.Fatalf("project %s reported %d times once settled, want %d", project, got, want)
	}
}

// projectState runs read under m.mu with project's watch state.
func projectState[T any](m *Manager, project string, read func(*projectWatch) T) T {
	m.mu.Lock()
	defer m.mu.Unlock()
	return read(m.projects[project])
}

func newTestManager(t *testing.T, rec *recorder, cfg Config) *Manager {
	t.Helper()
	cfg.OnChange = rec.onChange
	if cfg.Debounce == 0 {
		cfg.Debounce = 20 * time.Millisecond
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 50 * time.Millisecond
	}
	if cfg.LivenessInterval == 0 {
		// Long enough that no test below relies on it unless it says so.
		cfg.LivenessInterval = time.Hour
	}
	m := NewManager(cfg)
	t.Cleanup(m.Close)
	return m
}

// resolvedTempDir is a temp dir spelled the way git records worktree paths,
// symlinks resolved (macOS temp dirs live behind /var -> /private/var).
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

func addWorktree(t *testing.T, repo, name string) string {
	t.Helper()
	path := filepath.Join(resolvedTempDir(t), name)
	testutil.RunGit(t, repo, "worktree", "add", "-b", name, path)
	return path
}

func TestRegistryChangesAreReported(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	rec := newRecorder()
	m := newTestManager(t, rec, Config{})
	m.SetProjects([]string{repo})

	// The first watch reports the project once.
	rec.waitCount(t, repo, 1, 5*time.Second)
	assertSettled(t, m, rec, repo, 1)
	if got := m.Projects(); len(got) != 1 || got[0] != repo {
		t.Fatalf("Projects() = %v, want [%s]", got, repo)
	}

	// `worktrees/` did not exist when the project was first watched: the
	// common-dir watch is what sees it appear.
	worktree := addWorktree(t, repo, "feature-add")
	rec.waitCount(t, repo, 2, 5*time.Second)
	assertSettled(t, m, rec, repo, 2)

	// A removal in a terminal: the registration and the directory both go.
	testutil.RunGit(t, repo, "worktree", "remove", "--force", worktree)
	rec.waitCount(t, repo, 3, 5*time.Second)
	assertSettled(t, m, rec, repo, 3)
	if m.Polling() {
		t.Fatal("manager fell back to polling on a filesystem where watches install")
	}
}

// A registered worktree deleted with rm -rf keeps its registration; the
// change is the directory's presence, seen through the extra directory when
// the checkout lives there.
func TestDeletedCheckoutUnderExtraDirIsReported(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	extra := t.TempDir()
	worktree := filepath.Join(extra, "feature-rm")
	testutil.RunGit(t, repo, "worktree", "add", "-b", "feature-rm", worktree)

	rec := newRecorder()
	m := newTestManager(t, rec, Config{ExtraDir: func(string) string { return extra }})
	m.SetProjects([]string{repo})
	rec.waitCount(t, repo, 1, 5*time.Second)

	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove worktree dir: %v", err)
	}
	rec.waitCount(t, repo, 2, 5*time.Second)
	// The registration is intact, so the snapshot now holds an absent entry.
	snap, err := snapshot(repo)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap) != 1 || snap[0].Present {
		t.Fatalf("snapshot = %+v, want one absent registration", snap)
	}
}

// The liveness read catches a deletion nothing watches: a checkout at an
// arbitrary path removed with rm -rf.
func TestLivenessReadCatchesUnwatchedDeletion(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	worktree := addWorktree(t, repo, "feature-far")
	rec := newRecorder()
	m := newTestManager(t, rec, Config{LivenessInterval: 60 * time.Millisecond})
	m.SetProjects([]string{repo})
	rec.waitCount(t, repo, 1, 5*time.Second)
	rec.assertNoMore(t, repo, 200*time.Millisecond)

	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove worktree dir: %v", err)
	}
	rec.waitCount(t, repo, 2, 5*time.Second)
}

func TestPollingFallbackObservesTheSameChanges(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	rec := newRecorder()
	m := newTestManager(t, rec, Config{disableFSWatch: true})
	if !m.Polling() {
		t.Fatal("Polling() = false with fs watch disabled")
	}
	m.SetProjects([]string{repo})
	rec.waitCount(t, repo, 1, 5*time.Second)

	worktree := addWorktree(t, repo, "feature-poll")
	rec.waitCount(t, repo, 2, 5*time.Second)
	testutil.RunGit(t, repo, "worktree", "remove", "--force", worktree)
	rec.waitCount(t, repo, 3, 5*time.Second)
}

func TestRemovedProjectStopsReporting(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	other := testutil.InitGitRepo(t)
	rec := newRecorder()
	m := newTestManager(t, rec, Config{})
	m.SetProjects([]string{repo, other})
	rec.waitCount(t, repo, 1, 5*time.Second)
	rec.waitCount(t, other, 1, 5*time.Second)

	m.SetProjects([]string{other})
	if got := m.Projects(); len(got) != 1 || got[0] != other {
		t.Fatalf("Projects() = %v, want [%s]", got, other)
	}
	// The dropped project's change comes first, so any read it could cause
	// is no later than the one that reports the kept project's change.
	addWorktree(t, repo, "feature-gone")
	addWorktree(t, other, "feature-kept")
	rec.waitCount(t, other, 2, 5*time.Second)
	assertSettled(t, m, rec, other, 2)
	if n := rec.count(repo); n != 1 {
		t.Fatalf("project %s reported %d times after it was dropped, want 1", repo, n)
	}
}

// A change observed while OnChange runs yields exactly one more call, not
// one per event and never a concurrent one.
func TestChangesDuringACallCoalesceIntoOneMoreCall(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	var mu sync.Mutex
	calls, concurrent := 0, 0
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	m := NewManager(Config{
		Debounce:         20 * time.Millisecond,
		LivenessInterval: time.Hour,
		OnChange: func(string, []string) {
			mu.Lock()
			calls++
			concurrent++
			if concurrent > 1 {
				t.Errorf("OnChange ran concurrently for one project")
			}
			n := calls
			mu.Unlock()
			started <- struct{}{}
			if n == 1 {
				<-release
			}
			mu.Lock()
			concurrent--
			mu.Unlock()
		},
	})
	t.Cleanup(m.Close)

	m.SetProjects([]string{repo})
	<-started // the initial call, now blocked on release

	first := addWorktree(t, repo, "feature-one")
	addWorktree(t, repo, "feature-two")
	testutil.RunGit(t, repo, "worktree", "remove", "--force", first)
	final, err := snapshot(repo)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	// The loop has read the final registry while the first call still runs,
	// so the follow-up it owes is the only one: no later read differs.
	waitfor.Within(t, 5*time.Second, "the final registry read during the blocked call", func() bool {
		return projectState(m, repo, func(pw *projectWatch) bool {
			return pw.running && pw.rerun && slices.Equal(pw.last, final)
		})
	})
	close(release)

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no follow-up call after the blocked call returned")
	}
	waitfor.Within(t, 5*time.Second, "the follow-up call to return", func() bool {
		return projectState(m, repo, func(pw *projectWatch) bool { return !pw.running })
	})
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("OnChange calls = %d, want 2 (initial plus one coalesced follow-up)", calls)
	}
}

func TestProjectThatIsNotACheckoutIsWatchedOnceItBecomesOne(t *testing.T) {
	dir := t.TempDir()
	rec := newRecorder()
	m := newTestManager(t, rec, Config{LivenessInterval: 60 * time.Millisecond})
	m.SetProjects([]string{dir})
	rec.waitCount(t, dir, 1, 5*time.Second)

	testutil.RunGit(t, dir, "init", "-b", "main")
	// Nothing registered yet, so the snapshot is unchanged and nothing is
	// reported; the liveness read re-derives the registry dir and arms the
	// watches, under the same lock, so the first worktree is then seen
	// through them.
	waitfor.Within(t, 5*time.Second, "a liveness read to find the new registry", func() bool {
		return projectState(m, dir, func(pw *projectWatch) bool { return pw.registryDir != "" })
	})
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, dir, "add", "f")
	testutil.RunGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "init")
	addWorktree(t, dir, "feature-late")
	rec.waitCount(t, dir, 2, 5*time.Second)
}

func TestCloseWaitsForCallsInFlight(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	m := NewManager(Config{
		LivenessInterval: time.Hour,
		OnChange: func(string, []string) {
			close(entered)
			<-release
			close(finished)
		},
	})
	m.SetProjects([]string{repo})
	waitfor.Within(t, 5*time.Second, "the first OnChange call", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})

	closed := make(chan struct{})
	go func() {
		m.Close()
		close(closed)
	}()
	// The loop ends once Close begins, so the member Close still waits on
	// is the call itself; a Close that did not join it returns instead.
	waitfor.Within(t, 5*time.Second, "Close to wait on the OnChange call alone", func() bool {
		select {
		case <-closed:
			t.Fatal("Close returned while OnChange was still running")
		default:
		}
		return m.workers.Waiting() && m.workers.Members() == 1
	})
	close(release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after OnChange finished")
	}
	select {
	case <-finished:
	default:
		t.Fatal("OnChange did not finish before Close returned")
	}
	// Idempotent, and a later SetProjects is a no-op rather than a panic.
	m.Close()
	m.SetProjects([]string{repo})
}

// The first read reports no removals: it has no earlier read to compare with.
// Later calls name exactly the worktrees that stopped being registered and
// present, whichever way they went.
func TestRemovedWorktreesAreReportedOnce(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	extra := resolvedTempDir(t)
	deleted := filepath.Join(extra, "feature-rm")
	testutil.RunGit(t, repo, "worktree", "add", "-b", "feature-rm", deleted)
	removed := addWorktree(t, repo, "feature-remove")
	kept := addWorktree(t, repo, "feature-kept")

	rec := newRecorder()
	m := newTestManager(t, rec, Config{ExtraDir: func(string) string { return extra }})
	m.SetProjects([]string{repo})
	rec.waitCount(t, repo, 1, 5*time.Second)
	if got := rec.removals(repo); len(got) != 1 || got[0] != nil {
		t.Fatalf("first read removals = %v, want none", got)
	}

	testutil.RunGit(t, repo, "worktree", "remove", "--force", removed)
	rec.waitCount(t, repo, 2, 5*time.Second)
	if got := rec.removals(repo)[1]; len(got) != 1 || got[0] != removed {
		t.Fatalf("removals after git worktree remove = %v, want [%s]", got, removed)
	}

	// rm -rf keeps the registration; losing the directory is the removal.
	if err := os.RemoveAll(deleted); err != nil {
		t.Fatalf("remove worktree dir: %v", err)
	}
	rec.waitCount(t, repo, 3, 5*time.Second)
	if got := rec.removals(repo)[2]; len(got) != 1 || got[0] != deleted {
		t.Fatalf("removals after rm -rf = %v, want [%s]", got, deleted)
	}

	// Pruning the stale registration is a change, but nothing present left.
	testutil.RunGit(t, repo, "worktree", "prune")
	rec.waitCount(t, repo, 4, 5*time.Second)
	if got := rec.removals(repo)[3]; got != nil {
		t.Fatalf("removals after prune = %v, want none", got)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("kept worktree: %v", err)
	}
}

// Removals seen while a call runs reach the next call instead of being lost
// to the coalescing.
func TestRemovalsDuringACallReachTheNextCall(t *testing.T) {
	repo := testutil.InitGitRepo(t)
	first := addWorktree(t, repo, "feature-one")
	second := addWorktree(t, repo, "feature-two")
	var mu sync.Mutex
	var reports [][]string
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	m := NewManager(Config{
		Debounce:         20 * time.Millisecond,
		LivenessInterval: time.Hour,
		OnChange: func(_ string, removed []string) {
			mu.Lock()
			reports = append(reports, removed)
			n := len(reports)
			mu.Unlock()
			started <- struct{}{}
			if n == 1 {
				<-release
			}
		},
	})
	t.Cleanup(m.Close)
	m.SetProjects([]string{repo})
	<-started

	// Each removal is read on its own while the first call runs.
	pendingRemovals := func(want ...string) func() bool {
		return func() bool {
			return projectState(m, repo, func(pw *projectWatch) bool {
				return slices.Equal(slices.Sorted(maps.Keys(pw.removed)), want)
			})
		}
	}
	testutil.RunGit(t, repo, "worktree", "remove", "--force", first)
	waitfor.Within(t, 5*time.Second, "the first removal's read", pendingRemovals(first))
	testutil.RunGit(t, repo, "worktree", "remove", "--force", second)
	both := []string{first, second}
	slices.Sort(both)
	waitfor.Within(t, 5*time.Second, "the second removal's read", pendingRemovals(both...))
	close(release)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no follow-up call after the blocked call returned")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{first, second}
	slices.Sort(want)
	if len(reports) != 2 || !slices.Equal(reports[1], want) {
		t.Fatalf("reports = %v, want a follow-up naming %v", reports, want)
	}
}

// A repository reached through a symlink keeps the caller's project key, and
// its removals name the worktree as the registry records it: the resolved
// path, not the spelling the worktree was added under.
func TestRemovalUnderSymlinkedRootIsReportedInRegistrySpelling(t *testing.T) {
	real, err := filepath.EvalSymlinks(testutil.InitGitRepo(t))
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(real), link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	project := filepath.Join(link, filepath.Base(real))
	added := filepath.Join(link, "feature-linked")
	testutil.RunGit(t, project, "worktree", "add", "-b", "feature-linked", added)
	recorded := filepath.Join(filepath.Dir(real), "feature-linked")

	rec := newRecorder()
	m := newTestManager(t, rec, Config{})
	m.SetProjects([]string{project})
	rec.waitCount(t, project, 1, 5*time.Second)

	testutil.RunGit(t, project, "worktree", "remove", "--force", added)
	rec.waitCount(t, project, 2, 5*time.Second)
	if got := rec.removals(project)[1]; len(got) != 1 || got[0] != recorded {
		t.Fatalf("removals under a symlinked root = %v, want [%s]", got, recorded)
	}
}

func TestCloseContextBoundsBlockedExtraDirAndSharesCompletionSignal(t *testing.T) {
	extraEntered := make(chan struct{})
	releaseExtra := make(chan struct{})
	onChangeCalled := make(chan struct{}, 1)

	m := NewManager(Config{
		OnChange: func(string, []string) {
			select {
			case onChangeCalled <- struct{}{}:
			default:
			}
		},
		ExtraDir: func(string) string {
			close(extraEntered)
			<-releaseExtra
			return ""
		},
	})

	setDone := make(chan struct{})
	go func() {
		defer close(setDone)
		m.SetProjects([]string{t.TempDir()})
	}()

	select {
	case <-extraEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("SetProjects did not enter ExtraDir")
	}

	// Already-canceled context must return immediately even while SetProjects
	// holds m.mu inside ExtraDir.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 5 {
		if err := m.CloseContext(canceledCtx); !errors.Is(err, context.Canceled) {
			close(releaseExtra)
			<-setDone
			t.Fatalf("CloseContext(canceled) = %v, want context.Canceled", err)
		}
	}

	// Short timeout must also return promptly without spawning new close waiters.
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	if err := m.CloseContext(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		close(releaseExtra)
		<-setDone
		t.Fatalf("CloseContext(short) = %v, want context.DeadlineExceeded", err)
	}

	close(releaseExtra)
	<-setDone

	// Once ExtraDir returns, the single shared close finishes and repeated calls
	// return nil even with a canceled context.
	finishCtx, cancelFinish := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelFinish()
	if err := m.CloseContext(finishCtx); err != nil {
		t.Fatalf("CloseContext after unblock = %v, want nil", err)
	}
	if err := m.CloseContext(canceledCtx); err != nil {
		t.Fatalf("CloseContext(canceled) after completion = %v, want nil", err)
	}
	select {
	case <-onChangeCalled:
		t.Fatal("OnChange ran after CloseContext initiated close")
	default:
	}
}

func TestSetProjectsAsyncIfGenDropsStaleSnapshot(t *testing.T) {
	p1 := t.TempDir()
	p2 := t.TempDir()
	extraEntered := make(chan struct{})
	releaseExtra := make(chan struct{})
	var enterOnce sync.Once
	m := NewManager(Config{
		disableFSWatch: true,
		OnChange:       func(string, []string) {},
		ExtraDir: func(string) string {
			enterOnce.Do(func() { close(extraEntered) })
			<-releaseExtra
			return ""
		},
	})
	defer m.Close()

	staleGen := m.Generation()
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		m.SetProjects([]string{p1, p2})
	}()

	select {
	case <-extraEntered:
	case <-time.After(3 * time.Second):
		close(releaseExtra)
		t.Fatal("SetProjects did not enter ExtraDir")
	}

	// While synchronous SetProjects holds m.mu, staleGen is already obsolete.
	// Call setProjects directly on a goroutine too so we exercise both the
	// pre-spawn fast path and the post-lock generation guard.
	m.SetProjectsAsyncIfGen([]string{p1}, staleGen)
	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		m.setProjects([]string{p1}, true, staleGen)
	}()

	close(releaseExtra)
	<-syncDone
	<-staleDone

	got := m.Projects()
	want := []string{p1, p2}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("Projects() = %v, want %v", got, want)
	}
}
