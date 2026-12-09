package gitwatch

import (
	"context"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rjeczalik/notify"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/workgroup"
)

const (
	// debounceWindow coalesces filesystem events into one git status
	// check. A burst of writes from an agent or build tool collapses to
	// exactly one refresh.
	debounceWindow = 250 * time.Millisecond

	// debounceMaxWait caps how long a continuous stream of fs events
	// can keep deferring a refresh. Without this bound, a long-running
	// process that writes a file every <250ms (e.g. an agent dumping
	// many files, or a dependency install mid-turn) would reset the trailing
	// edge forever and the UI would see stale git status until the
	// activity stopped. Trade-off: a refresh during heavy activity is
	// the price of liveness.
	debounceMaxWait = 1500 * time.Millisecond

	// pollFallbackInterval is the cadence used when a recursive fs
	// watcher cannot be installed (e.g. Linux inotify limit exhausted).
	// Slow enough not to thrash, fast enough that an external commit
	// surfaces in the UI within a few seconds.
	pollFallbackInterval = 3 * time.Second

	// notifyChannelSize bounds the per-watcher event queue. notify
	// drops events when full; the trailing-edge debounce coalesces a
	// burst regardless, so we only need enough headroom that the
	// queue doesn't overflow between drains. Sized for ~250 events
	// per debounce window. Grow this proportionally if debounceWindow
	// grows.
	notifyChannelSize = 64

	// watchLivenessInterval is the cadence of the silent-death safety
	// probe. An FSEvents/inotify install can "succeed" and then never
	// deliver (observed 2026-08-01: streams installed during a macOS
	// dark-wake died when the machine re-slept), and every rebuild
	// trigger rides on fs events — a fully deaf watcher can never heal
	// itself. The probe tick is skipped whenever any fs event arrived
	// within the interval, so during active use it costs nothing; when
	// it does run it uses the fast (network-free) status fn, so the
	// idle cost is a handful of local git subprocesses per minute.
	watchLivenessInterval = 60 * time.Second

	// livenessQuietAfterEvent is how long the event stream must have
	// been silent before an observed status change counts as evidence
	// of missed events. Within this window a change may simply be
	// sitting in the debounce (event seen, refresh not yet run), so a
	// reinstall would be pure churn. Twice the max debounce deferral
	// leaves comfortable margin for kernel delivery latency.
	livenessQuietAfterEvent = 2 * debounceMaxWait
)

// Subscription is a handle to a per-cwd update stream. Updates() returns
// a channel that closes when Close is called or the Manager shuts down.
// Use Initial() for the value at subscribe time — the channel does not
// echo it.
type Subscription struct {
	cwd     string
	initial gitops.GitStatus
	updates chan gitops.GitStatus
	closer  func()
	once    sync.Once
}

// Cwd returns the canonical workspace path this subscription tracks.
func (s *Subscription) Cwd() string { return s.cwd }

// Initial returns the GitStatus computed when Subscribe was called.
func (s *Subscription) Initial() gitops.GitStatus { return s.initial }

// Updates returns a receive-only channel of subsequent status changes.
// The channel closes after Close (or Manager.Close).
func (s *Subscription) Updates() <-chan gitops.GitStatus { return s.updates }

// Close releases the subscription. Idempotent.
func (s *Subscription) Close() {
	s.once.Do(func() {
		if s.closer != nil {
			s.closer()
		}
	})
}

// workspaceWatcher serializes git status checks and subscriber fan-out
// for one cwd. lastStatus is the published status: start sets the
// initial one before the run loop begins, and after that it and
// subscribers' Updates() channels are written only by publishLocked.
type workspaceWatcher struct {
	cwd      string
	statusFn StatusFn
	// seq is the Manager's: every status this watcher reads to publish
	// takes its position there before the read begins.
	seq *sequence

	// fastStatusFn backs the liveness probe: same shape as statusFn but
	// guaranteed network-free (cache-only PR lookup), so probing an idle
	// workspace never spawns gh/glab. Nil falls back to statusFn.
	fastStatusFn StatusFn

	// livenessInterval, livenessQuiet and pollInterval are
	// watchLivenessInterval, livenessQuietAfterEvent and
	// pollFallbackInterval in production; tests shrink them before
	// start() to drive the probe, miss-detection and polling fallback
	// deterministically.
	livenessInterval time.Duration
	livenessQuiet    time.Duration
	pollInterval     time.Duration
	// now is the clock the run loop dates events by for the quiet and
	// liveness windows: time.Now in production; a test advances it to
	// stand for a slow read.
	now func() time.Time

	ctx    context.Context
	cancel context.CancelFunc

	eventsCh  chan notify.EventInfo
	refreshCh chan struct{}
	// loop joins the run goroutine; stop closes it.
	loop workgroup.Group

	// fallbackPolling is set in start() before the run goroutine begins
	// and never written after — safe to read from the run goroutine
	// without sync. A rebuild-time install failure switches to polling
	// via run-loop-local state instead (see run).
	fallbackPolling bool

	// rootsFn recomputes the normalized watch roots (nil disables
	// rebuilds — polling fallback and tests that inject static roots).
	// installFn is captured in start so rebuilds reuse the same seam
	// tests inject. stopFn unregisters eventsCh from notify (seamed so
	// tests can pin the teardown ordering); set once at construction,
	// never mutated, so all goroutines read it without sync.
	rootsFn   func() ([]gitops.WatchRoot, error)
	installFn func(roots []gitops.WatchRoot, ch chan<- notify.EventInfo) error
	stopFn    func(ch chan<- notify.EventInfo)

	// needsRebuild and forceReinstall are run-goroutine-local state,
	// set while draining events and consumed at the next refresh edge.
	// needsRebuild means the root set may be stale (ignore-rule or git
	// index/config edit, new directory under an ancestor root, or an
	// install whose roots were computed before its watches existed) and
	// must be recomputed. forceReinstall additionally bypasses the
	// roots-unchanged short-circuit: it is set when a current root's
	// directory was recreated (its notify watchpoint died with the
	// deletion and is never resurrected) or when the event queue was
	// full (drops may have hidden such an event) — identical roots
	// still need a fresh install to re-arm dead watchpoints.
	needsRebuild   bool
	forceReinstall bool

	mu          sync.Mutex
	subscribers []*Subscription
	lastStatus  gitops.GitStatus
	watchRoots  []gitops.WatchRoot
	// suppressed counts the outstanding Manager.Suppress holds. While it is
	// non-zero no status is computed or broadcast; it dies with the watcher.
	suppressed int
	// offeredChange is set when an offer published an on-disk change and
	// cleared by the run loop's next requested refresh, which counts it as
	// a change that refresh observed.
	offeredChange bool
	// unpublishedAnswerSeq is the highest Seq of an offer answered during a
	// hold, a status some client holds that was never published; zero when
	// none. Until a broadcast passes it, publishLocked broadcasts equal
	// content too.
	unpublishedAnswerSeq uint64
}

// newWorkspaceWatcher builds a watcher whose lifetime derives from parent.
// The watcher outlives the request that creates it, so its caller passes a
// context without that request's cancellation; stop cancels it.
func newWorkspaceWatcher(parent context.Context, cwd string, statusFn, fastStatusFn StatusFn, watchRoots []gitops.WatchRoot, rootsFn func() ([]gitops.WatchRoot, error), seq *sequence) *workspaceWatcher {
	ctx, cancel := context.WithCancel(parent)
	return &workspaceWatcher{
		cwd:              cwd,
		statusFn:         statusFn,
		seq:              seq,
		fastStatusFn:     fastStatusFn,
		livenessInterval: watchLivenessInterval,
		livenessQuiet:    livenessQuietAfterEvent,
		pollInterval:     pollFallbackInterval,
		now:              time.Now,
		ctx:              ctx,
		cancel:           cancel,
		eventsCh:         make(chan notify.EventInfo, notifyChannelSize),
		refreshCh:        make(chan struct{}, 1),
		watchRoots:       append([]gitops.WatchRoot(nil), watchRoots...),
		rootsFn:          rootsFn,
		stopFn:           func(ch chan<- notify.EventInfo) { notify.Stop(ch) },
	}
}

// install installs the fs watches. Falls back transparently to polling
// on installation failure (the most common cause is the user's inotify
// watch limit being exhausted on Linux). The fallback uses the same
// Updates() channel, so callers see a uniform interface.
//
// The caller reads the watcher's initial status after install returns
// and passes it to start: a change made after that read raises an event
// the installed watches queue for the run loop. A status read before
// install would leave a change between the two unreported.
func (w *workspaceWatcher) install(installFn func(roots []gitops.WatchRoot, ch chan<- notify.EventInfo) error) {
	if installFn == nil {
		installFn = installNotifyWatcher
	}
	w.installFn = installFn
	if err := w.installWatches(w.currentWatchRoots()); err != nil {
		log.Printf("gitwatch: fs watch unavailable for %s roots=%v (%v); falling back to %s polling",
			w.cwd, w.watchRoots, err, w.pollInterval)
		w.fallbackPolling = true
	}
}

// installWatches registers roots on eventsCh through installFn. The roots
// were computed before their watches existed, and a directory created in
// between raised no event, so a successful install leaves needsRebuild
// set: the run loop recomputes the roots after it (maybeRebuildWatches),
// before its first wait for the initial install. Callers run before start
// or on the run goroutine.
func (w *workspaceWatcher) installWatches(roots []gitops.WatchRoot) error {
	if err := w.installFn(roots, w.eventsCh); err != nil {
		return err
	}
	w.needsRebuild = true
	return nil
}

// start spawns the run loop of an installed watcher whose subscribers
// hold `initial`, the status read after install, which becomes the
// published status.
func (w *workspaceWatcher) start(initial gitops.GitStatus) {
	w.lastStatus = initial
	if !w.loop.Go(w.run) {
		// Stopped before it started: end it as a stopped run loop would.
		w.stopFn(w.eventsCh)
		w.broadcastClose()
	}
}

// discard releases an installed watcher that was never started.
func (w *workspaceWatcher) discard() {
	w.cancel()
	w.stopFn(w.eventsCh)
}

// currentWatchRoots returns the live roots slice. Callers must treat it
// as immutable: setWatchRoots replaces the slice wholesale (and stores
// its own copy), so a returned snapshot is never mutated under a reader.
func (w *workspaceWatcher) currentWatchRoots() []gitops.WatchRoot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.watchRoots
}

func (w *workspaceWatcher) setWatchRoots(roots []gitops.WatchRoot) {
	roots = slices.Clone(roots)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.watchRoots = roots
}

// installNotifyWatcher attaches watchers rooted at each path. rjeczalik/notify
// uses the path/... glob suffix for recursive watches on Linux/Darwin/Windows.
//
// Roots are installed deepest-first because notify's darwin (FSEvents)
// watchpoint tree silently drops a recursive watch registered under an
// already-watched non-recursive ancestor: the recursive root install
// "succeeds" but never delivers an event (verified against notify v0.9.3
// on macOS 26 — a fresh `.git` + `.git/refs/...` install misses every refs
// write). Installing children before their ancestors sidesteps the merge
// bug; on Linux inotify the order never mattered.
func installNotifyWatcher(roots []gitops.WatchRoot, ch chan<- notify.EventInfo) error {
	roots = slices.Clone(roots)
	slices.SortStableFunc(roots, func(a, b gitops.WatchRoot) int {
		return strings.Count(b.Path, string(filepath.Separator)) - strings.Count(a.Path, string(filepath.Separator))
	})
	for _, root := range roots {
		path := root.Path
		if root.Recursive {
			path = filepath.Join(path, "...")
		}
		if err := notify.Watch(path, ch, notify.All); err != nil {
			notify.Stop(ch)
			return err
		}
	}
	return nil
}

// stop cancels the run loop and unregisters the fs watcher. Blocks
// until run exits so callers can rely on no further channel sends.
func (w *workspaceWatcher) stop() {
	w.cancel()
	// notify.Stop on an unregistered channel is a no-op, so we can call
	// it unconditionally — including in the polling-fallback path.
	w.stopFn(w.eventsCh)
	w.loop.Close()
}

// run is the watcher's single goroutine: it owns the debounce timer,
// the polling tick (when active), and the subscriber fan-out.
func (w *workspaceWatcher) run() {
	// Runs before run returns: a stop() racing a rebuild can have its
	// notify.Stop land between the rebuild's Stop and reinstall, leaving
	// the reinstalled watches registered forever. stop() joins run, so by
	// the time it returns this final Stop has happened after any in-flight
	// reinstall completed.
	defer w.stopFn(w.eventsCh)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("gitwatch: panic in run loop for %s: %v", w.cwd, r)
		}
		w.broadcastClose()
	}()

	debounce := time.NewTimer(debounceWindow)
	if !debounce.Stop() {
		<-debounce.C
	}
	debounceArmed := false
	// firstEventAt anchors the start of the current event burst so the
	// debounce can be force-fired after debounceMaxWait, preventing
	// continuous fs activity from starving the refresh.
	var firstEventAt time.Time

	var pollTicker *time.Ticker
	var pollCh <-chan time.Time
	startPolling := func() {
		if pollTicker != nil {
			return
		}
		pollTicker = time.NewTicker(w.pollInterval)
		pollCh = pollTicker.C
	}
	stopPolling := func() {
		if pollTicker == nil {
			return
		}
		pollTicker.Stop()
		pollTicker = nil
		pollCh = nil
	}
	defer stopPolling()
	if w.fallbackPolling {
		startPolling()
	}

	// retry re-runs a refresh edge whose status fetch failed or whose
	// rebuild ended unfinished. Without it a transient failure leaves
	// subscribers on a stale status, and an unfinished rebuild leaves a
	// directory unwatched, until the next fs event or the liveness probe,
	// and the change that matters may raise no event. Both retry on the
	// polling cadence until a refresh succeeds and a rebuild finishes.
	retry := time.NewTimer(w.pollInterval)
	if !retry.Stop() {
		<-retry.C
	}
	retryArmed := false
	refreshFailed, rebuildUnfinished := false, false
	syncRetry := func() {
		want := refreshFailed || rebuildUnfinished
		switch {
		case !want && retryArmed:
			if !retry.Stop() {
				select {
				case <-retry.C:
				default:
				}
			}
			retryArmed = false
		case want && !retryArmed:
			retry.Reset(w.pollInterval)
			retryArmed = true
		}
	}
	settle := func(err error) {
		refreshFailed = err != nil
		syncRetry()
	}
	// applyRebuild runs a pending watch-root rebuild and folds its
	// outcome into the polling state. A rebuild whose reinstall fails
	// leaves the watcher blind, so it escalates to polling; a later
	// reinstall that succeeds proves the watches are live again, so the
	// now-redundant ticker stops. An unfinished rebuild is retried.
	applyRebuild := func() rebuildOutcome {
		outcome, unfinished := w.maybeRebuildWatches()
		switch outcome {
		case rebuildLostWatches:
			startPolling()
		case rebuildReinstalled:
			stopPolling()
		case rebuildNone:
		}
		rebuildUnfinished = unfinished
		syncRetry()
		return outcome
	}
	// prRecheck re-runs a refresh when a failed open-PR lookup is due to
	// be asked again (GitStatus.OpenPRRecheckAt). A forge that recovers
	// changes nothing on disk, so without it the PR fields keep the
	// failure until some unrelated local change. Each refresh replaces the
	// schedule; one with no failed lookup clears it.
	prRecheck := time.NewTimer(time.Hour)
	if !prRecheck.Stop() {
		<-prRecheck.C
	}
	prRecheckArmed := false
	schedulePRRecheck := func(at time.Time) {
		if prRecheckArmed && !prRecheck.Stop() {
			select {
			case <-prRecheck.C:
			default:
			}
		}
		prRecheckArmed = !at.IsZero()
		if prRecheckArmed {
			prRecheck.Reset(max(time.Until(at), 0))
		}
	}
	defer prRecheck.Stop()
	refresh := func() bool {
		changed, recheckAt, err := w.refresh()
		settle(err)
		if err == nil {
			schedulePRRecheck(recheckAt)
		}
		return changed
	}

	// refreshEdge is every path that runs statusFn off fs events: apply
	// a pending watch-root rebuild first so the refresh observes the
	// world the new roots describe.
	refreshEdge := func() {
		applyRebuild()
		refresh()
	}
	// rebuildThenRefresh is for a rebuild no refresh follows on its own:
	// a change made while the watches were out raised no event, so a
	// rebuild that took them out is followed by a refresh.
	rebuildThenRefresh := func() {
		if applyRebuild() != rebuildNone {
			refresh()
		}
	}

	// lastEventAt is when the loop last handled an fs event, the stream
	// proving itself alive. The liveness probe and the requestRefresh
	// miss-detection both key off it, read before their status read
	// begins: an event inside the quiet window before then, or one still
	// queued in eventsCh when the read ends, means an observed status
	// change is (or soon will be) explained by the debounced refresh, not
	// evidence of dead watchpoints. Zero value = never, so a watcher that
	// has yet to see a single event is eligible to probe.
	var lastEventAt time.Time

	liveness := time.NewTicker(w.livenessInterval)
	defer liveness.Stop()

	// The roots installed at start are revalidated now that events flow
	// (the install left needsRebuild set).
	rebuildThenRefresh()

	for {
		select {
		case <-w.ctx.Done():
			return
		case ev := <-w.eventsCh:
			lastEventAt = w.now()
			roots := w.currentWatchRoots()
			w.inspectEvent(ev, roots)
			// Drain any other events queued in this tick to avoid
			// repeatedly resetting the timer when a burst arrives.
			// drainNotify also watches for a (near-)full queue — the
			// dropped-events pessimism — sampling every dequeue so a
			// producer outpacing the drain itself can't slip past a
			// single top-of-loop check.
			w.drainNotify(roots)
			now := w.now()
			if !debounceArmed {
				firstEventAt = now
			}
			// Honor the max-wait ceiling: if the burst has already run
			// past debounceMaxWait, refresh now and rearm a fresh
			// debounce window for whatever comes next.
			if debounceArmed && now.Sub(firstEventAt) >= debounceMaxWait {
				if !debounce.Stop() {
					select {
					case <-debounce.C:
					default:
					}
				}
				debounceArmed = false
				refreshEdge()
				continue
			}
			if debounceArmed {
				if !debounce.Stop() {
					select {
					case <-debounce.C:
					default:
					}
				}
			}
			debounce.Reset(debounceWindow)
			debounceArmed = true
		case <-debounce.C:
			debounceArmed = false
			refreshEdge()
		case <-pollCh:
			refresh()
		case <-retry.C:
			retryArmed = false
			refreshEdge()
		case <-prRecheck.C:
			prRecheckArmed = false
			refresh()
		case <-w.refreshCh:
			// A refresh nothing on the fs side asked for (subscriber
			// attach, post-action refresh). If it observes real working-
			// tree changes while the event stream has been quiet, the
			// watches missed them — reinstall. Quiet means no event was
			// handled within livenessQuiet before the refresh began, which
			// can outlast that window in its forge lookup, and none is
			// queued when it ends. A change an offer already published
			// (Manager.Publish, which requested this refresh) was observed
			// for it. PR-field-only changes are excluded: the attach hook
			// exists precisely to warm the PR cache, and a remote PR
			// appearing says nothing about local watchpoints.
			quiet := w.now().Sub(lastEventAt) >= w.livenessQuiet
			observed := refresh()
			if w.takeOfferedChange() {
				observed = true
			}
			if observed && quiet && len(w.eventsCh) == 0 {
				log.Printf("gitwatch: refresh observed changes the fs watches never reported for %s; reinstalling watches", w.cwd)
				w.needsRebuild, w.forceReinstall = true, true
				rebuildThenRefresh()
			}
		case <-liveness.C:
			// Silent-death safety net. Skip while fallback polling owns
			// refreshes, and skip when any fs event arrived within the
			// interval — a live stream needs no probe, so this costs
			// nothing during active use. An event queued while the probe
			// ran explains the drift it found.
			if pollTicker != nil || w.now().Sub(lastEventAt) < w.livenessInterval {
				continue
			}
			if w.probeLiveness() && len(w.eventsCh) == 0 {
				log.Printf("gitwatch: liveness probe found changes the fs watches never reported for %s; reinstalling watches", w.cwd)
				w.needsRebuild, w.forceReinstall = true, true
				refreshEdge()
			}
		}
	}
}

// requestRefresh asks the run loop to do a full statusFn refresh on
// its next iteration. Non-blocking; coalesces with any pending request.
// Used by the Manager to trigger a follow-up refresh after the initial
// fast subscribe returns without PR info.
func (w *workspaceWatcher) requestRefresh() {
	select {
	case w.refreshCh <- struct{}{}:
	default:
	}
}

// refresh re-reads git status and publishes it (publishLocked). A status
// fetch error is logged and returned for the run loop to retry; the
// published status stays as-is so we don't mistake a transient error for
// a real change. Reports whether publishing changed the published status
// on disk (statusDiffersOnDisk), the run loop's miss-detection signal.
// prRecheckAt is the fetched status's
// OpenPRRecheckAt, whether or not it was published; zero when suppressed.
func (w *workspaceWatcher) refresh() (diskChanged bool, prRecheckAt time.Time, err error) {
	if w.isSuppressed() {
		return false, time.Time{}, nil
	}
	seq := w.seq.next()
	status, err := w.statusFn(w.ctx, w.cwd)
	if err != nil {
		log.Printf("gitwatch: status fetch for %s: %v", w.cwd, err)
		return false, time.Time{}, err
	}
	status.Seq = seq
	w.mu.Lock()
	defer w.mu.Unlock()
	diskChanged, held := w.publishLocked(status)
	if held {
		return false, time.Time{}, nil
	}
	return diskChanged, status.OpenPRRecheckAt, nil
}

// offer publishes status, read outside the run loop, and requests a
// refresh. It returns the published status after the offer, or status
// itself while a hold keeps it from being published.
func (w *workspaceWatcher) offer(status gitops.GitStatus) gitops.GitStatus {
	w.mu.Lock()
	diskChanged, held := w.publishLocked(status)
	if diskChanged {
		w.offeredChange = true
	}
	answer := w.lastStatus
	if held {
		answer = status
		w.unpublishedAnswerSeq = max(w.unpublishedAnswerSeq, status.Seq)
	}
	w.mu.Unlock()
	w.requestRefresh()
	return answer
}

// takeOfferedChange reports and clears offeredChange. While a hold is
// taken it reports nothing and leaves it for the refresh the last resume
// requests: the workspace may be going, and its watches with it.
func (w *workspaceWatcher) takeOfferedChange() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.suppressed > 0 {
		return false
	}
	changed := w.offeredChange
	w.offeredChange = false
	return changed
}

// publishLocked makes status, whose reads began at status.Seq, the
// published status (lastStatus) and broadcasts it, with three exceptions.
// While a Suppress hold is taken nothing is published (held). A status
// whose Seq is not above the published one's is not published: a read
// that began later already was. A status equal in content (Equal) to the
// published one takes its place without a broadcast, so the published
// status carries the newer Seq, unless an answer handed out during a hold
// (unpublishedAnswerSeq) may differ from what subscribers hold: then it is
// broadcast, and one above that answer's Seq clears it. Reports whether
// the published status changed on disk (statusDiffersOnDisk). w.mu must be
// held.
//
// The broadcast runs UNDER w.mu so a concurrent removeSubscriber can't
// close(s.updates) on a sub we're about to send to — sending on a
// closed channel panics even from a non-blocking select. The sends are
// themselves non-blocking (buffer size 1, supersede-on-overflow), so
// the lock is held for microseconds bounded by len(subscribers).
func (w *workspaceWatcher) publishLocked(status gitops.GitStatus) (diskChanged, held bool) {
	if w.suppressed > 0 {
		return false, true
	}
	if status.Seq <= w.lastStatus.Seq {
		return false, false
	}
	previous := w.lastStatus
	w.lastStatus = status
	if status.Equal(previous) && w.unpublishedAnswerSeq == 0 {
		return false, false
	}
	if status.Seq > w.unpublishedAnswerSeq {
		w.unpublishedAnswerSeq = 0
	}
	for _, s := range w.subscribers {
		// Subscription channels are sized 1 with supersede-on-overflow:
		// the latest status is always more useful than a queued older
		// one, so we drain any pending value before sending. Both selects
		// are non-blocking, so no publisher stalls.
		select {
		case <-s.updates:
		default:
		}
		select {
		case s.updates <- status:
		default:
		}
	}
	return statusDiffersOnDisk(status, previous), false
}

// probeLiveness checks whether the working tree drifted from lastStatus
// without the fs watches saying so. It publishes nothing, so it takes no
// Seq. Uses the fast status fn — probing an idle workspace must never
// spawn a network PR lookup — and compares with statusDiffersOnDisk for
// the same reason refresh's miss signal does.
// Errors are treated as "no evidence": a transient git failure must not
// trigger reinstall churn.
func (w *workspaceWatcher) probeLiveness() bool {
	if w.isSuppressed() {
		return false
	}
	fn := w.fastStatusFn
	if fn == nil {
		fn = w.statusFn
	}
	status, err := fn(w.ctx, w.cwd)
	if err != nil {
		return false
	}
	w.mu.Lock()
	last := w.lastStatus
	w.mu.Unlock()
	return statusDiffersOnDisk(status, last)
}

func (w *workspaceWatcher) isSuppressed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.suppressed > 0
}

// suppress takes one hold and returns its idempotent release, which
// requests a refresh once the last hold is gone.
func (w *workspaceWatcher) suppress() func() {
	w.mu.Lock()
	w.suppressed++
	w.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			w.mu.Lock()
			w.suppressed--
			resumed := w.suppressed == 0
			w.mu.Unlock()
			if resumed {
				w.requestRefresh()
			}
		})
	}
}

// statusDiffersOnDisk compares two statuses on the fields the repository
// on disk backs: everything except the open-PR lookup and the remote
// sign-in error, which change through a forge answer or a failed fetch
// and write nothing, so they prove nothing about watchpoint health.
// Zeroing copies and reusing Equal (rather than a second field list)
// keeps the comparison honest when GitStatus grows a field: Equal is the
// single place that must learn about it.
func statusDiffersOnDisk(a, b gitops.GitStatus) bool {
	return !onDisk(a).Equal(onDisk(b))
}

func onDisk(status gitops.GitStatus) gitops.GitStatus {
	status.OpenPRURL, status.OpenPRNumber, status.OpenPRLookupError, status.OpenPRLookupPending, status.OpenPRRecheckAt = "", 0, "", false, time.Time{}
	status.RemoteSignInError = ""
	return status
}

func (w *workspaceWatcher) addSubscriber(initial gitops.GitStatus) *Subscription {
	sub := &Subscription{
		cwd:     w.cwd,
		initial: initial,
		updates: make(chan gitops.GitStatus, 1),
	}
	w.mu.Lock()
	w.subscribers = append(w.subscribers, sub)
	w.mu.Unlock()
	return sub
}

// addSubscriberFromSnapshot seeds a subscriber with the watcher's latest
// status while holding w.mu, so a refresh cannot broadcast a newer status
// between the snapshot and registration.
func (w *workspaceWatcher) addSubscriberFromSnapshot() (*Subscription, gitops.GitStatus) {
	w.mu.Lock()
	defer w.mu.Unlock()
	initial := w.lastStatus
	sub := &Subscription{
		cwd:     w.cwd,
		initial: initial,
		updates: make(chan gitops.GitStatus, 1),
	}
	w.subscribers = append(w.subscribers, sub)
	return sub, initial
}

func (w *workspaceWatcher) removeSubscriber(target *Subscription) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, s := range w.subscribers {
		if s == target {
			w.subscribers = append(w.subscribers[:i], w.subscribers[i+1:]...)
			close(s.updates)
			break
		}
	}
	return len(w.subscribers)
}

func (w *workspaceWatcher) broadcastClose() {
	w.mu.Lock()
	subs := w.subscribers
	w.subscribers = nil
	w.mu.Unlock()
	for _, s := range subs {
		close(s.updates)
	}
}
