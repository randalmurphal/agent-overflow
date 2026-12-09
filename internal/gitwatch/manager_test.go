package gitwatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rjeczalik/notify"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
)

// recvWithin reads one update from sub.Updates() or fails the test.
// All gitwatch behavior is async (debounce + watcher goroutine), so
// every assertion that expects an update needs a timeout — never a
// time.Sleep.
func recvWithin(t *testing.T, sub *Subscription, d time.Duration) gitops.GitStatus {
	t.Helper()
	select {
	case status, ok := <-sub.Updates():
		if !ok {
			t.Fatalf("subscription closed while expecting update")
		}
		return status
	case <-time.After(d):
		t.Fatalf("timed out waiting for update after %s", d)
		return gitops.GitStatus{}
	}
}

// expectNoUpdate asserts that no update arrives within d.
func expectNoUpdate(t *testing.T, sub *Subscription, d time.Duration) {
	t.Helper()
	select {
	case status, ok := <-sub.Updates():
		if !ok {
			t.Fatalf("subscription closed unexpectedly")
		}
		t.Fatalf("unexpected update arrived: %+v", status)
	case <-time.After(d):
	}
}

func waitForCompletedCallCount(t *testing.T, stub *stubStatus, want int, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if got := stub.completedCallCount(); got >= want {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("completed status calls = %d, want at least %d within %s", stub.completedCallCount(), want, d)
		case <-ticker.C:
		}
	}
}

// stubStatus is a thread-safe StatusFn that returns whatever was last
// set via setStatus. Useful for tests that want to control exactly what
// the watcher sees on each refresh, without shelling out to git.
type stubStatus struct {
	mu        sync.Mutex
	current   gitops.GitStatus
	calls     int32
	completed int32
	failNext  atomic.Bool
}

func newStubStatus(initial gitops.GitStatus) *stubStatus {
	return &stubStatus{current: initial}
}

func (s *stubStatus) fn() StatusFn {
	return func(_ context.Context, cwd string) (gitops.GitStatus, error) {
		atomic.AddInt32(&s.calls, 1)
		if s.failNext.CompareAndSwap(true, false) {
			return gitops.GitStatus{}, errors.New("stub: forced failure")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		status := s.current
		atomic.AddInt32(&s.completed, 1)
		return status, nil
	}
}

func (s *stubStatus) setStatus(next gitops.GitStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = next
}

func (s *stubStatus) callCount() int {
	return int(atomic.LoadInt32(&s.calls))
}

func (s *stubStatus) completedCallCount() int {
	return int(atomic.LoadInt32(&s.completed))
}

// makeRepoDir creates an empty directory under t.TempDir that callers
// can use as a workspace path. Real git status calls require a real
// repo; tests that stub StatusFn don't, so this is enough.
func makeRepoDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return dir
}

func TestSubscribeReturnsInitialStatus(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	if got := sub.Initial(); got.Branch != "main" {
		t.Fatalf("initial branch = %q, want main", got.Branch)
	}
}

func TestFsEventTriggersDedupedUpdate(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	// First write: the watcher debounces ~250ms then re-runs StatusFn,
	// which now reports a change.
	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true, FileCount: 1})
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := recvWithin(t, sub, 5*time.Second)
	if !got.HasChanges {
		t.Fatalf("expected HasChanges=true, got %+v", got)
	}

	// Second write while StatusFn returns the same value: dedup must
	// suppress the emit. We give it a debounce window plus margin and
	// expect nothing on the channel.
	if err := os.WriteFile(filepath.Join(dir, "file2.txt"), []byte("hi2"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	expectNoUpdate(t, sub, debounceWindow+200*time.Millisecond)
}

func TestMetadataRootEventTriggersUpdate(t *testing.T) {
	t.Parallel()
	workspace := makeRepoDir(t)
	metadataRoot := filepath.Join(t.TempDir(), "gitdir")
	if err := os.MkdirAll(metadataRoot, 0o755); err != nil {
		t.Fatalf("mkdir metadata root: %v", err)
	}

	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{
		StatusFn: stub.fn(),
		WatchRootsFn: func(cwd string) ([]gitops.WatchRoot, error) {
			return []gitops.WatchRoot{
				{Path: cwd, Recursive: true},
				{Path: metadataRoot, Recursive: true},
			}, nil
		},
	})
	t.Cleanup(mgr.Close)

	sub, err := mgr.Subscribe(t.Context(), workspace)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true})
	if err := os.WriteFile(filepath.Join(metadataRoot, "index"), []byte("updated"), 0o644); err != nil {
		t.Fatalf("write metadata trigger: %v", err)
	}

	got := recvWithin(t, sub, 5*time.Second)
	if !got.HasChanges {
		t.Fatalf("expected metadata-triggered dirty status, got %+v", got)
	}
}

func TestLinkedWorktreeCommitEmitsCleanStatus(t *testing.T) {
	t.Parallel()
	repo := testutil.InitGitRepo(t)
	testutil.RunGit(t, repo, "branch", "feature/gitwatch-worktree")
	worktreePath := filepath.Join(t.TempDir(), "feature-gitwatch-worktree")
	testutil.RunGit(t, repo, "worktree", "add", worktreePath, "feature/gitwatch-worktree")

	readme := filepath.Join(worktreePath, "README.txt")
	if err := os.WriteFile(readme, []byte("hello\nchanged in worktree\n"), 0o644); err != nil {
		t.Fatalf("write worktree change: %v", err)
	}

	core := gitops.NewCore()
	mgr := NewManager(ManagerConfig{StatusFn: core.Status, FastStatusFn: func(_ context.Context, cwd string) (gitops.GitStatus, error) { return core.StatusFast(cwd) }, WatchRootsFn: core.WatchRoots})
	t.Cleanup(mgr.Close)

	sub, err := mgr.Subscribe(t.Context(), worktreePath)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()
	if !sub.Initial().HasChanges {
		t.Fatalf("initial status HasChanges = false, want dirty worktree")
	}

	testutil.RunGit(t, worktreePath, "add", "README.txt")
	testutil.RunGit(t, worktreePath, "commit", "-m", "commit from linked worktree")

	deadline := time.After(5 * time.Second)
	for {
		select {
		case got, ok := <-sub.Updates():
			if !ok {
				t.Fatalf("subscription closed while waiting for clean post-commit status")
			}
			if !got.HasChanges {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for clean post-commit status")
		}
	}
}

// A second Subscribe to the same cwd shares the watcher and does not
// re-run statusFn: the existing watcher's lastStatus is already fresh.
func TestMultipleSubscribersShareWatcher(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	subA, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	defer subA.Close()
	callsAfterA := stub.callCount()
	subB, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}
	defer subB.Close()
	if got := stub.callCount(); got != callsAfterA {
		t.Fatalf("Subscribe to shared cwd ran statusFn again: calls before=%d after=%d", callsAfterA, got)
	}
	if subB.Initial().Branch != "main" {
		t.Fatalf("shared subscriber did not get a useful initial: %+v", subB.Initial())
	}

	mgr.mu.Lock()
	count := len(mgr.watchers)
	mgr.mu.Unlock()
	if count != 1 {
		t.Fatalf("watchers = %d, want 1 (refcount sharing)", count)
	}

	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true})
	if err := os.WriteFile(filepath.Join(dir, "trigger.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	gotA := recvWithin(t, subA, 5*time.Second)
	gotB := recvWithin(t, subB, 5*time.Second)
	if !gotA.HasChanges || !gotB.HasChanges {
		t.Fatalf("both subscribers should see HasChanges=true; got A=%+v B=%+v", gotA, gotB)
	}
}

func TestLastUnsubscribeStopsWatcher(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	subA, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	subB, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}

	subA.Close()

	mgr.mu.Lock()
	count := len(mgr.watchers)
	mgr.mu.Unlock()
	if count != 1 {
		t.Fatalf("after one Close, watchers = %d, want 1", count)
	}

	subB.Close()

	mgr.mu.Lock()
	count = len(mgr.watchers)
	mgr.mu.Unlock()
	if count != 0 {
		t.Fatalf("after both Close, watchers = %d, want 0", count)
	}

	// Channel is closed after Close.
	select {
	case _, ok := <-subB.Updates():
		if ok {
			t.Fatalf("expected closed channel after Close")
		}
	case <-time.After(time.Second):
		t.Fatalf("Updates() did not close after final Close")
	}
}

func TestPollingFallbackEmitsUpdates(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	// Force watcher install to fail so the watcher uses the polling
	// fallback. This validates the inotify-exhaustion path without
	// actually running out of watches.
	mgr.installFn = func([]gitops.WatchRoot, chan<- notify.EventInfo) error {
		return errors.New("forced fallback")
	}
	mgr.pollInterval = 50 * time.Millisecond
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	mgr.mu.Lock()
	w := mgr.watchers[mustCanonical(t, dir)]
	mgr.mu.Unlock()
	if w == nil || !w.fallbackPolling {
		t.Fatalf("expected fallbackPolling=true, got watcher=%v", w)
	}

	// Update the stub status; the polling tick should pick it up
	// without any fs event being delivered.
	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true})
	got := recvWithin(t, sub, 3*time.Second)
	if !got.HasChanges {
		t.Fatalf("polling fallback did not emit; got %+v", got)
	}
}

func TestManagerCloseDrainsSubscribers(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	mgr.Close()

	select {
	case _, ok := <-sub.Updates():
		if ok {
			t.Fatalf("expected closed channel after Manager.Close")
		}
	case <-time.After(time.Second):
		t.Fatalf("Updates() did not close after Manager.Close")
	}

	// Subsequent Subscribe must fail.
	if _, err := mgr.Subscribe(t.Context(), dir); err == nil {
		t.Fatalf("Subscribe after Close must error")
	}
}

func TestStatusFnFailureDoesNotEmit(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	callsBefore := stub.callCount()
	stub.failNext.Store(true)
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("y"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	expectNoUpdate(t, sub, debounceWindow+500*time.Millisecond)
	if stub.callCount() <= callsBefore {
		t.Fatalf("StatusFn was never invoked after fs event; assertion is vacuous (calls before=%d, after=%d)",
			callsBefore, stub.callCount())
	}
	if stub.failNext.Load() {
		t.Fatalf("failNext flag never consumed; the watcher did not run StatusFn")
	}
}

// TestConcurrentRefreshAndUnsubscribe validates the channel-close
// race fix. Pre-fix: refresh's snapshot could send on a channel that
// removeSubscriber concurrently closed → panic recovered → watcher
// goroutine dead → cascade close of all peers' subs. Post-fix:
// refresh holds w.mu through the broadcast so removeSubscriber's
// close cannot interleave with a send. Run under -race for the full
// signal — the fix removes a Go memory model violation as well as
// the panic.
func TestConcurrentRefreshAndUnsubscribe(t *testing.T) {
	t.Parallel()
	current := atomic.Int64{}
	statusFn := func(context.Context, string) (gitops.GitStatus, error) {
		// Vary the returned value per-call so dedup never short-circuits
		// the broadcast — we want to drive the broadcast loop on every
		// fs event.
		n := current.Add(1)
		return gitops.GitStatus{IsRepo: true, Branch: "main", AheadCount: int(n)}, nil
	}
	mgr := NewManager(ManagerConfig{StatusFn: statusFn})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	const initialSubs = 8
	subs := make([]*Subscription, 0, initialSubs)
	for i := 0; i < initialSubs; i++ {
		s, err := mgr.Subscribe(t.Context(), dir)
		if err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		subs = append(subs, s)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var stopOnce sync.Once
	// halt stops and joins the goroutines below; the cleanup runs it when
	// a failed wait ends the test first, before the temp dir is removed.
	halt := func() {
		stopOnce.Do(func() { close(stop) })
		wg.Wait()
	}
	t.Cleanup(halt)
	var churns atomic.Int64
	// Drainer goroutines: empty Updates() so the run loop's
	// non-blocking send always succeeds (without consumers, the supersede
	// drain might be exercised but the test doesn't depend on it).
	for _, s := range subs {
		wg.Add(1)
		go func(s *Subscription) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-s.Updates():
				}
			}
		}(s)
	}
	// Trigger goroutine: file writes drive refresh().
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.WriteFile(filepath.Join(dir, "f"), []byte{byte(i)}, 0o644)
		}
	}()
	// Churn goroutine: cycles new subscribers in/out so removeSubscriber
	// runs concurrently with refresh().
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			s, err := mgr.Subscribe(t.Context(), dir)
			if err != nil {
				return
			}
			s.Close()
			churns.Add(1)
		}
	}()
	// Run until two refreshes have broadcast during the churn, then tear
	// down. -race + -count=1 is the real assertion; this test fails fast
	// (panic, deadlock, or race report) without the fix.
	reads := current.Load()
	waitfor.Until(t, "two refreshes during the churn", func() bool {
		return current.Load() >= reads+2 && churns.Load() > 0
	})
	halt()
	for _, s := range subs {
		s.Close()
	}
}

// TestSupersedeOnOverflow exercises the drain-then-send pattern in
// refresh(): when a subscriber is slow and a second status arrives
// before they read, the newer value supersedes the older one rather
// than queuing or dropping. Without this property, a slow consumer
// would see an arbitrarily old status while the watcher's lastStatus
// is fresh.
func TestSupersedeOnOverflow(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main", AheadCount: 1})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	// Wait until both refreshes have run; without reading sub.Updates()
	// the channel buffer (size 1) holds the latest value via supersede.
	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", AheadCount: 2})
	if err := os.WriteFile(filepath.Join(dir, "first"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	deadline := time.After(5 * time.Second)
	for stub.callCount() < 2 {
		select {
		case <-deadline:
			t.Fatalf("first refresh never ran; calls=%d", stub.callCount())
		case <-time.After(20 * time.Millisecond):
		}
	}
	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", AheadCount: 7})
	if err := os.WriteFile(filepath.Join(dir, "second"), []byte("y"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	for stub.callCount() < 3 {
		select {
		case <-deadline:
			t.Fatalf("second refresh never ran; calls=%d", stub.callCount())
		case <-time.After(20 * time.Millisecond):
		}
	}

	got := recvWithin(t, sub, 2*time.Second)
	if got.AheadCount != 7 {
		t.Fatalf("supersede failed: got AheadCount=%d, want 7 (newest)", got.AheadCount)
	}
}

// TestWatcherPanicRecovery confirms the run-goroutine's defer recover
// catches a panic in StatusFn (or anywhere downstream) and tears the
// watcher down cleanly. Without recover the goroutine would crash the
// process; with it, subscribers see their Updates() channel close and
// can resubscribe.
func TestWatcherPanicRecovery(t *testing.T) {
	t.Parallel()
	var fired atomic.Bool
	statusFn := func(context.Context, string) (gitops.GitStatus, error) {
		if fired.CompareAndSwap(false, true) {
			return gitops.GitStatus{IsRepo: true, Branch: "main"}, nil
		}
		panic("simulated statusFn panic")
	}
	mgr := NewManager(ManagerConfig{StatusFn: statusFn})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "boom"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Updates() should close because the run loop's defer recovers
	// then broadcastClose drops everyone.
	select {
	case _, ok := <-sub.Updates():
		if ok {
			t.Fatalf("expected channel close after panic")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Updates() did not close after panic")
	}
}

// TestManagerCloseBlocksUntilWatchersExit pins the contract that
// Manager.Close blocks until run goroutines have actually exited.
// Without this guarantee a caller running `mgr.Close(); writeToChan()`
// would race the still-emitting pump goroutines.
func TestManagerCloseBlocksUntilWatchersExit(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	statusFn := func(context.Context, string) (gitops.GitStatus, error) {
		<-release
		return gitops.GitStatus{IsRepo: true, Branch: "main"}, nil
	}
	mgr := NewManager(ManagerConfig{StatusFn: statusFn})

	dir := makeRepoDir(t)
	subDone := make(chan struct{})
	go func() {
		_, _ = mgr.Subscribe(t.Context(), dir)
		close(subDone)
	}()

	// Subscribe is blocked in statusFn. Until released, no watcher
	// exists, so close should be quick. Release after kicking off
	// Close to drive the contended path.
	closeDone := make(chan struct{})
	go func() {
		mgr.Close()
		close(closeDone)
	}()

	// Close must NOT have returned yet; statusFn is still blocked.
	select {
	case <-closeDone:
		// Acceptable if Close races and finds no watchers (Subscribe
		// hasn't installed one yet). Either order is correct, but
		// once we release, both must finish.
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case <-subDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Subscribe did not return after release")
	}
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Manager.Close did not return after release")
	}
}

// TestSubscribeRejectsEmptyCwd / TestSubscribeRejectsNonexistentPath /
// TestSubscribeRejectsSystemPath cover the three reject paths in
// Subscribe: argument validation, canonicalize() on a missing path,
// and the system-path defense-in-depth backstop.
func TestSubscribeRejectsEmptyCwd(t *testing.T) {
	t.Parallel()
	mgr := NewManager(ManagerConfig{StatusFn: newStubStatus(gitops.GitStatus{}).fn()})
	t.Cleanup(mgr.Close)
	if _, err := mgr.Subscribe(t.Context(), ""); err == nil {
		t.Fatalf("Subscribe(\"\") must error")
	}
}

func TestSubscribeRejectsNonexistentPath(t *testing.T) {
	t.Parallel()
	mgr := NewManager(ManagerConfig{StatusFn: newStubStatus(gitops.GitStatus{}).fn()})
	t.Cleanup(mgr.Close)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := mgr.Subscribe(t.Context(), missing); err == nil {
		t.Fatalf("Subscribe(missing) must error")
	}
	mgr.mu.Lock()
	count := len(mgr.watchers)
	mgr.mu.Unlock()
	if count != 0 {
		t.Fatalf("watcher leaked on rejected Subscribe: %d active", count)
	}
}

func TestSubscribeRejectsSystemPath(t *testing.T) {
	t.Parallel()
	mgr := NewManager(ManagerConfig{StatusFn: newStubStatus(gitops.GitStatus{}).fn()})
	t.Cleanup(mgr.Close)
	for _, p := range []string{"/", "/etc", "/var"} {
		if _, err := os.Stat(p); err != nil {
			continue // not present on this OS
		}
		if _, err := mgr.Subscribe(t.Context(), p); err == nil {
			t.Fatalf("Subscribe(%q) must be refused", p)
		}
	}
}

// A failed initial fetch is returned from Subscribe and must not leave
// a watcher in m.watchers.
func TestSubscribeSurfacesInitialFetchFailureWithoutLeak(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{})
	stub.failNext.Store(true)
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	if _, err := mgr.Subscribe(t.Context(), dir); err == nil {
		t.Fatalf("expected initial fetch error to propagate")
	}
	mgr.mu.Lock()
	count := len(mgr.watchers)
	mgr.mu.Unlock()
	if count != 0 {
		t.Fatalf("watcher leaked after failed Subscribe: %d active", count)
	}
}

// A change made right after the initial status is read, before Subscribe
// returns, reaches the subscriber: the watches are installed before the
// read, so the change raises an event.
func TestChangeAfterTheInitialReadReachesTheSubscriber(t *testing.T) {
	t.Parallel()
	dir := makeRepoDir(t)
	var reads atomic.Int32
	statusFn := func(context.Context, string) (gitops.GitStatus, error) {
		if reads.Add(1) > 1 {
			return gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true, FileCount: 1}, nil
		}
		// The initial read: the tree changes once it has been taken.
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hi"), 0o644); err != nil {
			return gitops.GitStatus{}, err
		}
		return gitops.GitStatus{IsRepo: true, Branch: "main"}, nil
	}
	mgr := NewManager(ManagerConfig{StatusFn: statusFn})
	t.Cleanup(mgr.Close)

	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()
	if sub.Initial().HasChanges {
		t.Fatalf("initial = %+v, want the status read before the change", sub.Initial())
	}
	if got := recvWithin(t, sub, 5*time.Second); !got.HasChanges {
		t.Fatalf("update = %+v, want the change made after the initial read", got)
	}
}

// watchedChannels records the channel of every watch install, so a test
// can see whether a channel still receives events (len works on a
// send-only channel).
type watchedChannels struct {
	mu       sync.Mutex
	channels []chan<- notify.EventInfo
}

func (c *watchedChannels) install(roots []gitops.WatchRoot, ch chan<- notify.EventInfo) error {
	c.mu.Lock()
	c.channels = append(c.channels, ch)
	c.mu.Unlock()
	return installNotifyWatcher(roots, ch)
}

// queued reports how many events wait on the installed channels.
func (c *watchedChannels) queued() (channels, events int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.channels {
		events += len(ch)
	}
	return len(c.channels), events
}

// A Subscribe whose initial fetch fails removes the watches it installed.
func TestFailedInitialFetchRemovesItsWatches(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{})
	stub.failNext.Store(true)
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	var watched watchedChannels
	mgr.installFn = watched.install
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	if _, err := mgr.Subscribe(t.Context(), dir); err == nil {
		t.Fatalf("expected initial fetch error to propagate")
	}
	// Baseline any event already queued before notify.Stop ran (for example an
	// initial macOS FSEvents root-create event) so the check tests only
	// post-failure delivery.
	_, beforeEvents := watched.queued()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitDeliveryPast(t, dir)
	if channels, events := watched.queued(); channels != 1 || events != beforeEvents {
		t.Fatalf("%d installs gained %d events after a failed Subscribe (before=%d after=%d), want 1 install and no new event", channels, events-beforeEvents, beforeEvents, events)
	}
}

// Two Subscribes that race to create one workspace's watcher share the
// winner's; the loser's watches are removed.
func TestRacingSubscribesKeepOneSetOfWatches(t *testing.T) {
	t.Parallel()
	dir := makeRepoDir(t)
	var entered sync.WaitGroup
	entered.Add(2)
	release := make(chan struct{})
	var reads atomic.Int32
	statusFn := func(context.Context, string) (gitops.GitStatus, error) {
		// Both initial reads are in flight, each after its own install.
		if reads.Add(1) <= 2 {
			entered.Done()
			<-release
		}
		return gitops.GitStatus{IsRepo: true, Branch: "main"}, nil
	}
	mgr := NewManager(ManagerConfig{StatusFn: statusFn})
	var watched watchedChannels
	mgr.installFn = watched.install

	subs := make(chan *Subscription, 2)
	for range 2 {
		go func() {
			sub, err := mgr.Subscribe(context.Background(), dir)
			if err != nil {
				t.Errorf("subscribe: %v", err)
			}
			subs <- sub
		}()
	}
	entered.Wait()
	close(release)
	for range 2 {
		if sub := <-subs; sub != nil {
			defer sub.Close()
		}
	}
	mgr.mu.Lock()
	count := len(mgr.watchers)
	mgr.mu.Unlock()
	if count != 1 {
		t.Fatalf("%d watchers, want 1", count)
	}
	// With the winner stopped too, no channel may still be watched. Baseline
	// any event queued on the losing channel before notify.Stop ran (for
	// example an initial FSEvents root-create event on macOS) so the check
	// tests only post-Close delivery.
	mgr.Close()
	_, beforeEvents := watched.queued()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitDeliveryPast(t, dir)
	if channels, events := watched.queued(); channels != 2 || events != beforeEvents {
		t.Fatalf("%d installs gained %d events after both watchers ended (before=%d after=%d), want 2 installs and no new event", channels, events-beforeEvents, beforeEvents, events)
	}
}

// awaitDeliveryPast writes a fence file in dir and waits until a channel
// of its own watching dir receives the fence's event. notify dispatches
// one event at a time to every channel registered for it, so by then
// any channel still watching dir has been sent the events of the writes
// made before the fence.
func awaitDeliveryPast(t *testing.T, dir string) {
	t.Helper()
	const name = "delivery-fence"
	fence := make(chan notify.EventInfo, notifyChannelSize)
	if err := notify.Watch(filepath.Join(dir, "..."), fence, notify.All); err != nil {
		t.Fatalf("watch the fence: %v", err)
	}
	defer notify.Stop(fence)
	if err := os.WriteFile(filepath.Join(dir, name), []byte("fence"), 0o644); err != nil {
		t.Fatalf("write the fence: %v", err)
	}
	waitfor.Until(t, "the fence's event", func() bool {
		for {
			select {
			case ev := <-fence:
				if filepath.Base(ev.Path()) == name {
					return true
				}
			default:
				return false
			}
		}
	})
}

func mustCanonical(t *testing.T, p string) string {
	t.Helper()
	_, c, err := canonicalize(p)
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}
	return c
}

// TestFastStatusFnSkipsPRThenRefreshDelivers verifies that when
// FastStatusFn is set, Subscribe returns immediately with the fast
// status (no PR info), and the follow-up async refresh delivers the
// full status via Updates().
func TestFastStatusFnSkipsPRThenRefreshDelivers(t *testing.T) {
	t.Parallel()
	fastStatus := gitops.GitStatus{
		IsRepo: true, Branch: "feat", Forge: "github",
	}
	fullStatus := gitops.GitStatus{
		IsRepo: true, Branch: "feat", Forge: "github",
		OpenPRURL: "https://github.com/o/r/pull/42", OpenPRNumber: 42,
	}

	fastStub := newStubStatus(fastStatus)
	fullStub := newStubStatus(fullStatus)
	mgr := NewManager(ManagerConfig{StatusFn: fullStub.fn(), FastStatusFn: fastStub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	if got := sub.Initial(); got.OpenPRURL != "" {
		t.Fatalf("Initial() should not have PR info, got OpenPRURL=%q", got.OpenPRURL)
	}
	if got := sub.Initial(); got.Branch != "feat" {
		t.Fatalf("Initial() branch = %q, want feat", got.Branch)
	}

	got := recvWithin(t, sub, 5*time.Second)
	if got.OpenPRURL != "https://github.com/o/r/pull/42" {
		t.Fatalf("follow-up update OpenPRURL = %q, want PR URL", got.OpenPRURL)
	}
	if got.OpenPRNumber != 42 {
		t.Fatalf("follow-up update OpenPRNumber = %d, want 42", got.OpenPRNumber)
	}
}

func TestSharedWatcherMissingPRRefreshesForNewSubscriber(t *testing.T) {
	t.Parallel()
	noPRStatus := gitops.GitStatus{
		IsRepo: true, Branch: "feat", Forge: "gitlab",
	}
	withPRStatus := gitops.GitStatus{
		IsRepo: true, Branch: "feat", Forge: "gitlab",
		OpenPRURL: "https://gitlab.com/o/r/-/merge_requests/130", OpenPRNumber: 130,
	}

	fastStub := newStubStatus(noPRStatus)
	fullStub := newStubStatus(noPRStatus)
	mgr := NewManager(ManagerConfig{StatusFn: fullStub.fn(), FastStatusFn: fastStub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	subA, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	defer subA.Close()
	if got := subA.Initial(); got.OpenPRURL != "" {
		t.Fatalf("subscriber A initial OpenPRURL = %q, want empty", got.OpenPRURL)
	}

	waitForCompletedCallCount(t, fullStub, 1, 5*time.Second)
	expectNoUpdate(t, subA, 100*time.Millisecond)

	fullStub.setStatus(withPRStatus)
	subB, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}
	defer subB.Close()
	if got := subB.Initial(); got.OpenPRURL != "" {
		t.Fatalf("subscriber B initial OpenPRURL = %q, want stale empty snapshot before refresh", got.OpenPRURL)
	}

	gotA := recvWithin(t, subA, 5*time.Second)
	if gotA.OpenPRURL != withPRStatus.OpenPRURL || gotA.OpenPRNumber != withPRStatus.OpenPRNumber {
		t.Fatalf("subscriber A update = (%q, %d), want MR !130", gotA.OpenPRURL, gotA.OpenPRNumber)
	}
	gotB := recvWithin(t, subB, 5*time.Second)
	if gotB.OpenPRURL != withPRStatus.OpenPRURL || gotB.OpenPRNumber != withPRStatus.OpenPRNumber {
		t.Fatalf("subscriber B update = (%q, %d), want MR !130", gotB.OpenPRURL, gotB.OpenPRNumber)
	}
}

// A fast status that carries the branch's last known PR while its lookup
// is pending still asks the forge: the PR fields are not an answer.
func TestPendingFastStatusWithLastKnownPRRefreshes(t *testing.T) {
	t.Parallel()
	const url = "https://gitlab.com/o/r/-/merge_requests/130"
	fastStub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "feat", Forge: "gitlab", OpenPRURL: url, OpenPRNumber: 130, OpenPRLookupPending: true})
	fullStub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "feat", Forge: "gitlab", OpenPRURL: url, OpenPRNumber: 130})
	mgr := NewManager(ManagerConfig{StatusFn: fullStub.fn(), FastStatusFn: fastStub.fn()})
	t.Cleanup(mgr.Close)

	sub, err := mgr.Subscribe(t.Context(), makeRepoDir(t))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()
	if got := sub.Initial(); !got.OpenPRLookupPending || got.OpenPRNumber != 130 {
		t.Fatalf("Initial() = pending %v MR %d, want pending with the last known MR", got.OpenPRLookupPending, got.OpenPRNumber)
	}
	if got := recvWithin(t, sub, 5*time.Second); got.OpenPRLookupPending || got.OpenPRNumber != 130 {
		t.Fatalf("follow-up = pending %v MR %d, want the settled answer", got.OpenPRLookupPending, got.OpenPRNumber)
	}
}

// TestFastStatusFnNilFallsBackToStatusFn verifies that when
// FastStatusFn is nil, Subscribe uses statusFn for the initial fetch.
func TestFastStatusFnNilFallsBackToStatusFn(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{
		IsRepo: true, Branch: "main",
		OpenPRURL: "https://github.com/o/r/pull/1", OpenPRNumber: 1,
	})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	if got := sub.Initial(); got.OpenPRURL != "https://github.com/o/r/pull/1" {
		t.Fatalf("Initial() OpenPRURL = %q, want PR URL", got.OpenPRURL)
	}
}

// TestNoAsyncRefreshWithoutForge verifies that Subscribe does not
// request an async refresh when the initial status has no forge
// (no remote, or unsupported host). The watcher should not spawn
// a pointless PR lookup.
func TestNoAsyncRefreshWithoutForge(t *testing.T) {
	t.Parallel()
	fastStatus := gitops.GitStatus{
		IsRepo: true, Branch: "main", Forge: "",
	}
	var fullCalls atomic.Int32
	fullFn := func(_ context.Context, cwd string) (gitops.GitStatus, error) {
		fullCalls.Add(1)
		return fastStatus, nil
	}
	fastStub := newStubStatus(fastStatus)
	mgr := NewManager(ManagerConfig{StatusFn: fullFn, FastStatusFn: fastStub.fn()})
	// This case isolates Subscribe's attach decision. A real FSEvents install
	// may legitimately emit an initial root event, which exercises the separate
	// filesystem-refresh path and calls the full status function.
	mgr.installFn = func([]gitops.WatchRoot, chan<- notify.EventInfo) error { return nil }
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	// Give the watcher time to process a potential refresh.
	expectNoUpdate(t, sub, 500*time.Millisecond)
	if n := fullCalls.Load(); n != 0 {
		t.Fatalf("full statusFn called %d times, want 0 (no forge = no async refresh)", n)
	}
}

// A held workspace neither computes nor broadcasts status, whatever the
// filesystem does; releasing the last hold refreshes and broadcasts the
// state as it stands then.
func TestSuppressHoldsBroadcastsUntilResume(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	first := mgr.Suppress(dir)
	second := mgr.Suppress(dir)
	calls := stub.callCount()
	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true, FileCount: 40})
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	mgr.RequestRefresh(dir)
	expectNoUpdate(t, sub, debounceWindow+200*time.Millisecond)
	if got := stub.callCount(); got != calls {
		t.Fatalf("status computed %d times while held, want 0", got-calls)
	}

	// One hold released, one outstanding: still quiet. A repeated release
	// of the same hold does not count as the other one.
	first()
	first()
	mgr.RequestRefresh(dir)
	expectNoUpdate(t, sub, debounceWindow+200*time.Millisecond)

	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true, FileCount: 1})
	second()
	got := recvWithin(t, sub, 5*time.Second)
	if got.FileCount != 1 {
		t.Fatalf("status after resume = %+v, want the state at resume", got)
	}
}

// The hold belongs to the watcher: once its last subscriber leaves, a new
// watcher for the same path broadcasts normally, and releasing the old
// hold is harmless.
func TestSuppressEndsWithTheWatcher(t *testing.T) {
	t.Parallel()
	stub := newStubStatus(gitops.GitStatus{IsRepo: true, Branch: "main"})
	mgr := NewManager(ManagerConfig{StatusFn: stub.fn()})
	t.Cleanup(mgr.Close)

	dir := makeRepoDir(t)
	sub, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	resume := mgr.Suppress(dir)
	sub.Close()

	next, err := mgr.Subscribe(t.Context(), dir)
	if err != nil {
		t.Fatalf("resubscribe: %v", err)
	}
	defer next.Close()
	stub.setStatus(gitops.GitStatus{IsRepo: true, Branch: "main", HasChanges: true, FileCount: 2})
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := recvWithin(t, next, 5*time.Second); got.FileCount != 2 {
		t.Fatalf("new watcher status = %+v, want FileCount 2", got)
	}
	resume()

	// No watcher at all: nothing to hold.
	mgr.Suppress(filepath.Join(t.TempDir(), "absent"))()
}
