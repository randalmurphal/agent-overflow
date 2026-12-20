package accountswitch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/workgroup"
)

const (
	// staleReading is the age after which an off-send-path target is read
	// again before a switch.
	staleReading         = 5 * time.Minute
	refreshTimeout       = 20 * time.Second
	defaultCheckInterval = time.Minute
)

type accountKey struct {
	provider, accountID string
}

// Coordinator applies the auto-switch contract. Its methods are safe for
// concurrent use. Background work runs on one worker goroutine between
// Start and Stop, plus one goroutine per continue being delivered; triggers
// that arrive before Start wait for it. Settle waits for that work.
type Coordinator struct {
	deps     Deps
	interval time.Duration

	mu          sync.Mutex
	marks       map[accountKey][]mark
	needsLogin  map[accountKey]bool
	lastFailure map[string]string // provider -> target and error of the last failed switch
	// switching is set while the coordinator's own Switch call for the
	// provider runs.
	switching map[string]bool
	waiting   map[string]*waiter
	// guessedContinues is when a continue after a guessed wait was queued,
	// by thread.
	guessedContinues map[string]time.Time
	// movedTurns is, by thread, the turns that were running when the
	// selection moved, until the thread's next send (or originWindow for
	// still-running background children).
	movedTurns map[string]movedTurn
	// revokedBefore is the highest revision RevokeWaitsBefore was given.
	revokedBefore uint64
	// unservableNoticed is the last "no account can run this model" notice
	// of each thread since its last send.
	unservableNoticed map[string]noticeMemo
	gen               uint64
	decideMu          map[string]*sync.Mutex

	// pending is the work queued for the worker.
	pending triggers
	// passFirst is the seq of the first trigger in the batch the worker is
	// deciding on, and settled the seq of the last trigger in the last batch
	// it finished deciding on.
	passFirst, settled uint64
	// deliveries are the continues being delivered.
	deliveries map[*deliveryRun]struct{}
	// progress is closed and replaced when settled or deliveries change.
	progress chan struct{}

	// work joins the worker and the continues it starts; Stop closes it.
	work    workgroup.Group
	wake    chan struct{}
	started bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// triggers is the work queued for the worker. Every add takes the next seq,
// so a batch knows which triggers it holds: first through seq.
type triggers struct {
	refusals []refusal
	readings map[accountKey]bool
	deliver  map[string]bool
	check    bool
	// first is the seq of the first add since the last take, 0 when there
	// is none; seq is the seq of the last add.
	first, seq uint64
}

func newTriggers(seq uint64) triggers {
	return triggers{readings: map[accountKey]bool{}, deliver: map[string]bool{}, seq: seq}
}

// next numbers one add.
func (t *triggers) next() {
	t.seq++
	if t.first == 0 {
		t.first = t.seq
	}
}

func (t *triggers) addRefusal(r refusal) {
	t.refusals = append(t.refusals, r)
	t.next()
}

func (t *triggers) addReading(k accountKey) {
	t.readings[k] = true
	t.deliver[k.provider] = true
	t.next()
}

func (t *triggers) addDeliver(prov string) {
	t.deliver[prov] = true
	t.next()
}

func (t *triggers) addCheck() {
	t.check = true
	t.next()
}

// take returns the queued work and leaves the queue empty.
func (t *triggers) take() triggers {
	batch := *t
	*t = newTriggers(t.seq)
	return batch
}

func (t *triggers) empty() bool {
	return len(t.refusals) == 0 && len(t.readings) == 0 && len(t.deliver) == 0 && !t.check
}

// New returns a coordinator. Call Start to run background work.
func New(deps Deps, opts ...Option) *Coordinator {
	c := &Coordinator{
		deps:              deps,
		interval:          defaultCheckInterval,
		marks:             map[accountKey][]mark{},
		needsLogin:        map[accountKey]bool{},
		lastFailure:       map[string]string{},
		switching:         map[string]bool{},
		waiting:           map[string]*waiter{},
		guessedContinues:  map[string]time.Time{},
		movedTurns:        map[string]movedTurn{},
		unservableNoticed: map[string]noticeMemo{},
		decideMu:          map[string]*sync.Mutex{},
		pending:           newTriggers(0),
		deliveries:        map[*deliveryRun]struct{}{},
		progress:          make(chan struct{}),
		wake:              make(chan struct{}, 1),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Start runs the worker until ctx ends or Stop is called. Only the first
// call has an effect.
func (c *Coordinator) Start(ctx context.Context) {
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return
	}
	c.started = true
	ctx, c.cancel = context.WithCancel(ctx)
	c.done = make(chan struct{})
	done := c.done
	// A Settle that began before Start now watches the worker's done.
	c.progressLocked()
	c.mu.Unlock()
	// Stop closes work only after a Start, and a second Start returns above,
	// so the worker is always admitted; done still closes if it is not.
	if !c.work.Go(func() { c.run(ctx, done) }) {
		close(done)
	}
}

// Stop cancels the worker and the deliveries in progress and waits for them
// to return.
func (c *Coordinator) Stop() {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	c.work.Close()
}

// Settle returns once the coordinator has decided on every trigger queued
// before the call: each reading, refusal, delivery request and waiting
// check has been through a worker pass that finished deciding, including
// any switch the pass made, and every continue started by a pass whose
// batch held one of those triggers has returned. Work queued during the
// call is not waited for unless it shares such a batch. Before Start it
// waits for Start. Every wait ends with ctx: it then returns an error
// naming what is still unsettled. It also returns an error when Stop ends
// the worker before those passes finished.
//
// Settle is the harness's and the tests' barrier before asserting what a
// trigger did or did not change. The product never waits on it.
func (c *Coordinator) Settle(ctx context.Context) error {
	c.mu.Lock()
	target := c.pending.seq
	c.mu.Unlock()
	return c.settleThrough(ctx, target)
}

// settleThrough is Settle for the triggers up to seq target.
func (c *Coordinator) settleThrough(ctx context.Context, target uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	stopped := false
	for {
		reason := c.unsettledLocked(target)
		if reason == "" {
			return nil
		}
		if stopped && c.settled < target {
			return errors.New("auto-switch stopped before deciding on its queued work")
		}
		// After a stop, the continues still running end with the worker's
		// context; only progress and ctx are watched.
		progress, done := c.progress, c.done
		if stopped {
			done = nil
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			c.mu.Lock()
			if reason := c.unsettledLocked(target); reason != "" {
				return fmt.Errorf("auto-switch did not settle: %s: %w", reason, ctx.Err())
			}
			return nil
		case <-done:
			stopped = true
		case <-progress:
		}
		c.mu.Lock()
	}
}

// unsettledLocked says what keeps the work up to seq target unsettled: the
// worker not started, a pass still deciding, or a continue started by a
// pass holding a trigger at or below target still running. It is empty when
// that work is settled.
func (c *Coordinator) unsettledLocked(target uint64) string {
	if c.settled < target {
		if !c.started {
			return "the worker has not started"
		}
		return fmt.Sprintf("the worker is still deciding on the work queued before the wait (decided through trigger %d of %d)", c.settled, target)
	}
	var threads []string
	for run := range c.deliveries {
		if run.passFirst <= target {
			threads = append(threads, run.threadID)
		}
	}
	if len(threads) == 0 {
		return ""
	}
	slices.Sort(threads)
	if len(threads) == 1 {
		return "the continue of thread " + threads[0] + " is still running"
	}
	return "the continues of threads " + strings.Join(threads, ", ") + " are still running"
}

// progressLocked wakes every Settle and Stop waiting for a change.
func (c *Coordinator) progressLocked() {
	close(c.progress)
	c.progress = make(chan struct{})
}

func (c *Coordinator) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	var ticker *time.Ticker
	var tick <-chan time.Time
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		c.runPending(ctx)
		// The check compares wall-clock times on each tick, so a suspended
		// machine catches up at its next tick.
		if c.hasWaiting() {
			if ticker == nil {
				ticker = time.NewTicker(c.interval)
				tick = ticker.C
			}
		} else if ticker != nil {
			ticker.Stop()
			ticker, tick = nil, nil
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-tick:
			c.mu.Lock()
			c.pending.addCheck()
			c.mu.Unlock()
		}
	}
}

func (c *Coordinator) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// runPending processes queued triggers until none remain. Each batch is one
// pass; a pass that ctx ended is not settled.
func (c *Coordinator) runPending(ctx context.Context) {
	for ctx.Err() == nil {
		c.mu.Lock()
		batch := c.pending.take()
		c.passFirst = batch.first
		c.mu.Unlock()
		if batch.empty() {
			return
		}
		c.decidePass(ctx, batch)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.settled = batch.seq
		c.progressLocked()
		c.mu.Unlock()
	}
}

func (c *Coordinator) decidePass(ctx context.Context, batch triggers) {
	for _, r := range batch.refusals {
		c.handleRefusal(ctx, r)
	}
	decided := map[string]bool{}
	for k := range batch.readings {
		if decided[k.provider] || k.accountID != c.deps.Pool(k.provider).SelectedID || !c.deps.ReachesRunningTurns(k.provider) {
			continue
		}
		decided[k.provider] = true
		c.decideOffPath(ctx, k.provider, nil, nil)
	}
	if batch.check {
		c.checkWaiting(ctx)
	}
	for prov := range batch.deliver {
		c.deliver(ctx, prov)
	}
}

func (c *Coordinator) providerLock(prov string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.decideMu[prov]
	if m == nil {
		m = &sync.Mutex{}
		c.decideMu[prov] = m
	}
	return m
}

// BeforeSend runs on the send path under the thread's action lock. It ends
// the thread's wait and, when the thread has no turn of its own in flight,
// switches from cached readings if the selected account cannot cleanly serve
// the demand (model, any extraModels carried by the queued send, and active
// work). It makes no network call.
func (c *Coordinator) BeforeSend(prov, threadID, model string, ownTurnInFlight bool, extraModels ...string) {
	c.mu.Lock()
	delete(c.waiting, threadID)
	delete(c.unservableNoticed, threadID)
	c.mu.Unlock()
	if ownTurnInFlight {
		return
	}
	// The turn this send starts runs on the account selected when BeforeSend
	// returns, including one a switch below selects. Keep movedTurns marked
	// parentSent for originWindow so a still-running background child's late
	// refusal from the previous account does not falsely mark the new one.
	defer func() {
		c.mu.Lock()
		if turn, ok := c.movedTurns[threadID]; ok {
			turn.parentSent = true
			c.movedTurns[threadID] = turn
		}
		c.mu.Unlock()
	}()
	if !c.poolActive(prov, c.deps.Pool(prov)) {
		return
	}
	lock := c.providerLock(prov)
	lock.Lock()
	defer lock.Unlock()
	for range c.attemptLimit(prov) {
		inflight := c.deps.InFlight(prov)
		models := make([]string, 0, 1+len(extraModels)+len(inflight))
		models = append(models, model)
		models = append(models, extraModels...)
		models = append(models, threadModels(inflight)...)
		d := c.computeLocked(prov, models)
		if !d.switching() {
			return
		}
		if !c.switchLocked(prov, d, []string{threadID}) {
			return
		}
	}
}

// poolActive reports whether auto-switch can act for the provider: the
// selected account is in the pool and another usable pool account exists.
func (c *Coordinator) poolActive(prov string, pool Pool) bool {
	selectedInPool := false
	others := false
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range pool.Accounts {
		if !a.InPool {
			continue
		}
		if a.ID == pool.SelectedID {
			selectedInPool = true
		} else if a.Usable && !c.needsLogin[accountKey{prov, a.ID}] {
			others = true
		}
	}
	return selectedInPool && others
}

// ReadingUpdated notes a new reading and returns at once without calling
// any dependency. The worker makes a forced decision when the account is
// the selected one and running sessions follow a switch, and checks the
// waiting threads.
func (c *Coordinator) ReadingUpdated(prov, accountID string) {
	c.mu.Lock()
	c.pending.addReading(accountKey{prov, accountID})
	c.mu.Unlock()
	c.signal()
}

// LimitsReset forgets the account's refusal marks once a usage reset of it
// landed and the reading after it was recorded: the limits the marks stood
// for were refilled, and the reading now says what is left. Then it checks
// the waiting threads as a new reading does. A reset whose reading did not
// land is not reported, so its marks stay until they expire.
func (c *Coordinator) LimitsReset(prov, accountID string) {
	key := accountKey{prov, accountID}
	c.mu.Lock()
	delete(c.marks, key)
	c.pending.addReading(key)
	c.mu.Unlock()
	c.signal()
}

// RevokeWaitsBefore ends the waits admitted before a write to the
// auto-continue setting, given that write's revision. A wait admitted while
// the setting was on does not survive it being switched off, however soon it
// is switched on again and in whatever order the two writes are observed.
func (c *Coordinator) RevokeWaitsBefore(revision uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if revision > c.revokedBefore {
		c.revokedBefore = revision
	}
	for id, w := range c.waiting {
		if w.admitted < revision {
			delete(c.waiting, id)
		}
	}
	clear(c.guessedContinues)
}

// AccountsChanged forgets marks of accounts no longer listed and every
// needs-login result of the provider. The listing change a switch of the
// coordinator's own publishes keeps the needs-login results, so a signed-out
// account is not retried after every switch.
func (c *Coordinator) AccountsChanged(prov string) {
	listed := map[string]bool{}
	for _, a := range c.deps.Pool(prov).Accounts {
		listed[a.ID] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.marks {
		if k.provider == prov && !listed[k.accountID] {
			delete(c.marks, k)
		}
	}
	if c.switching[prov] {
		return
	}
	for k := range c.needsLogin {
		if k.provider == prov {
			delete(c.needsLogin, k)
		}
	}
}

func threadModels(ts []ThreadModel) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.Models...)
	}
	return out
}

func (c *Coordinator) attemptLimit(prov string) int {
	return 2*len(c.deps.Pool(prov).Accounts) + 2
}

// computeLocked decides from the current listing, readings and marks.
func (c *Coordinator) computeLocked(prov string, models []string) decision {
	cfg := c.deps.Settings()
	now := c.deps.Now()
	pool := c.deps.Pool(prov)
	return decide(decideInput{
		provider:   prov,
		selectedID: pool.SelectedID,
		accounts:   c.candidates(prov, pool),
		demand:     buildDemand(prov, models),
		strategy:   cfg.Strategy,
		thresholds: cfg.Thresholds,
		now:        now,
	})
}

// candidates pairs the listed accounts with their readings and marks.
func (c *Coordinator) candidates(prov string, pool Pool) []candidate {
	cands := make([]candidate, len(pool.Accounts))
	for i, a := range pool.Accounts {
		cands[i].Account = a
		if snap, ok := c.deps.Reading(prov, a.ID); ok {
			cands[i].limits = snap.Limits
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, a := range pool.Accounts {
		key := accountKey{prov, a.ID}
		cands[i].marks = append([]mark(nil), c.marks[key]...)
		cands[i].usable = a.Usable && !c.needsLogin[key]
	}
	return cands
}

// switchLocked performs d while the provider lock is held. It reports
// whether the caller should decide again.
func (c *Coordinator) switchLocked(prov string, d decision, noticeThreads []string) bool {
	c.mu.Lock()
	c.switching[prov] = true
	c.mu.Unlock()
	outcome, err := c.deps.Switch(prov, d.from.ID, d.to.ID)
	c.mu.Lock()
	delete(c.switching, prov)
	c.mu.Unlock()
	switch outcome {
	case Switched:
		// Report the result of the activation below.
	case SelectionMoved:
		return true
	case NeedsLogin:
		c.mu.Lock()
		c.needsLogin[accountKey{prov, d.to.ID}] = true
		c.mu.Unlock()
		return true
	}
	report := reportFor(prov, d)
	if err != nil {
		failure := d.to.ID + "\x00" + err.Error()
		c.mu.Lock()
		repeated := c.lastFailure[prov] == failure
		c.lastFailure[prov] = failure
		c.mu.Unlock()
		if !repeated {
			report.Error = err.Error()
			c.deps.Report(report)
		}
		return false
	}
	c.mu.Lock()
	delete(c.lastFailure, prov)
	c.pending.addDeliver(prov)
	c.mu.Unlock()
	c.deps.Report(report)
	text := switchNotice(prov, d)
	for _, id := range noticeThreads {
		c.deps.ThreadNotice(id, text)
	}
	c.signal()
	return false
}

// decideOffPath runs a forced decision with models plus the in-flight
// models. A stale target is read again first, at most once per call.
// Notices go to noticeThreads, or to every in-flight thread when it is nil.
func (c *Coordinator) decideOffPath(ctx context.Context, prov string, models []string, noticeThreads []string) {
	refreshed := map[string]bool{}
	lock := c.providerLock(prov)
	for range c.attemptLimit(prov) {
		if ctx.Err() != nil {
			return
		}
		lock.Lock()
		inflight := c.deps.InFlight(prov)
		d := c.computeLocked(prov, append(append([]string(nil), models...), threadModels(inflight)...))
		if !d.switching() {
			lock.Unlock()
			return
		}
		if !refreshed[d.to.ID] && c.targetStale(prov, d.to.ID) {
			lock.Unlock()
			refreshed[d.to.ID] = true
			c.refreshReading(ctx, prov, d.to.ID)
			continue
		}
		notices := noticeThreads
		if notices == nil {
			notices = make([]string, 0, len(inflight))
			for _, t := range inflight {
				notices = append(notices, t.ThreadID)
			}
		}
		again := c.switchLocked(prov, d, notices)
		lock.Unlock()
		if !again {
			return
		}
	}
}

// refreshReading reads one account's usage again. A failed read is logged
// and the decision uses the cached reading.
func (c *Coordinator) refreshReading(ctx context.Context, prov, accountID string) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	if err := c.deps.RefreshReading(ctx, prov, accountID); err != nil {
		log.Printf("accountswitch: read %s account %s: %v", prov, accountID, err)
	}
}

func (c *Coordinator) targetStale(prov, accountID string) bool {
	snap, ok := c.deps.Reading(prov, accountID)
	return !ok || c.deps.Now().Sub(time.UnixMilli(snap.UpdatedAt)) > staleReading
}
