package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/agentmeta"
	attachmentstore "agent-overflow/internal/attachment"
	"agent-overflow/internal/flushqueue"
	"agent-overflow/internal/itemmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
	"agent-overflow/internal/workgroup"

	"github.com/google/uuid"
)

// QueuedItem is the wire-side projection of a triage QueuedFlushItem.
// The canonical declaration (plus the JSON tag set) lives in
// internal/flushqueue alongside the projection logic; main keeps the
// alias so the Wails binding generator still emits it under the
// agent-overflow namespace the frontend imports from.
type QueuedItem = flushqueue.QueuedItem

// QueueStateChangedEvent is the payload of `provider:queue_state_changed`,
// emitted whenever the per-thread queue mutates (register / drained /
// dropped via session teardown). Carrying the full
// post-mutation snapshot (rather than a delta) lets the frontend
// reconcile state without keeping its own ordering log; the SvelteMap
// store assigns the `Items` slice to its per-thread entry and the
// reactive bindings update.
type QueueStateChangedEvent struct {
	ThreadID string       `json:"threadId"`
	Items    []QueuedItem `json:"items"`
}

type flushDispatchBatch struct {
	// items are the messages the batch has not finished writing: a group
	// leaves when it settles or goes back to the queue, and a message whose
	// row is gone at its group's commit point is dropped (commitFlushGroup).
	items      []triage.QueuedFlushItem
	generation uint64
	// writing are the ids of the group the worker committed to write and
	// has not settled or requeued yet: a withdrawal finds them dispatched.
	writing map[string]struct{}
}

// QueueFlushedEvent is emitted by `dispatchFlushWithGeneration` at the start of a
// successful per-item provider dispatch. It carries the
// (queueItemId → userItemId) mapping the frontend uses to keep the
// message in the above-composer pending area while waiting for the
// provider-visible wire echo.
//
// The userItemId is the opaque AO row identity allocated independently
// of placement for identified client sends. The frontend matches the
// id against incoming `provider:item_event` upserts: when the
// corresponding row's Meta carries a `provider_item_id`, the wire echo
// has arrived and the Zone 2 marker can drop.
type QueueFlushedEvent struct {
	ThreadID string             `json:"threadId"`
	Items    []QueueFlushedItem `json:"items"`
}

// QueueFlushedItem is one entry inside a QueueFlushedEvent. Carries
// the original frontend-allocated queueItemId, the backend-allocated
// userItemId (deterministic row id), and the message text so the
// frontend's Zone 2 overlay can render without re-reading the
// timeline.
type QueueFlushedItem struct {
	QueueItemID string `json:"queueItemId"`
	SendID      string `json:"sendId,omitempty"`
	UserItemID  string `json:"userItemId"`
	Message     string `json:"message"`
	// AgentMessage is agentmeta.IsAgentMessage of the row the message
	// became: an agent's message, which the queue preview leaves out.
	AgentMessage bool `json:"agentMessage,omitempty"`
}

type QueueRestoredEvent struct {
	ThreadID     string   `json:"threadId"`
	Reason       string   `json:"reason"`
	QueueItemIDs []string `json:"queueItemIds"`
	UserItemIDs  []string `json:"userItemIds"`
}

// triageRouterConfig is everything the App's triage router over st is
// built with: its emit funnel, the shared thread announcer, every
// observer and the flush-queue callbacks. Every router the App runs is
// built from it, so none can miss a dependency.
func (a *App) triageRouterConfig(st *store.Store) triage.RouterConfig {
	highlight := a.highlightService()
	return a.withTriageQueue(triage.RouterConfig{
		Store:                st,
		Emit:                 a.emitWithReplay(),
		Announcer:            a.threadAnnouncer(),
		AssistantTextDelta:   highlight.ObserveAssistantTextDelta,
		AssistantTextEnd:     highlight.EndAssistantText,
		DiffPayloadPersisted: a.observeDiffPayloadPersisted,
		CommandSettled:       a.observeCommandSettled,
		UnsavedRows:          unsavedRowSink{app: a},
		CodeSpans:            a.buildPersistedCodeSpans,
		GeneratedImages:      a.importCodexGeneratedImage,
		PromptRoute:          a.routeWorkerPrompt,
	})
}

// withTriageQueue returns cfg with the App's flush-queue callbacks: drain
// queued user messages at provider boundaries, record message anchors once
// the provider echo confirms a deferred user row, and follow what the
// provider delivered, consumed or cancelled.
func (a *App) withTriageQueue(cfg triage.RouterConfig) triage.RouterConfig {
	cfg.FlushDispatcher = a.enqueueFlushDispatch
	cfg.FlushUserTextConfirmed = func(_ string, item store.Item) { a.recordMessageAnchor(item) }
	cfg.FlushSendConsumed = a.confirmOwnedDeliveries
	cfg.SendDelivered = a.onSendDelivered
	cfg.SendsPendingChanged = a.markSendsPendingDirty
	// A turn opening is memory until its row commits: a decision on rest
	// under way learns of it at the mark.
	cfg.TurnOpening = a.noteThreadRestChange
	cfg.BackgroundWakeChanged = a.noteWorkerLiveness
	cfg.SessionScheduleChanged = a.noteSessionScheduleChanged
	cfg.SendUndelivered = func(threadID string) {
		// Off the provider event worker: the restore takes the thread
		// action lock, which an interrupt holds while it waits on this
		// worker for its ack. Tracked on flushDispatch.wg so shutdown
		// refuses new restores and joins in-flight ones before SQLite closes.
		a.flushDispatch.wg.Go(func() { a.restoreUndeliveredSends(threadID) })
	}
	return cfg
}

// triageRouter returns the installed triage router, or nil before wiring.
func (a *App) triageRouter() *triage.Router {
	return a.triagePtr.Load()
}

// setTriageRouter publishes r as the App's triage router.
func (a *App) setTriageRouter(r *triage.Router) {
	a.triagePtr.Store(r)
}

// ensureTriageRouter lazily constructs the router for the defensive
// pre-Startup entry paths (production wires it in initSubsystems).
func (a *App) ensureTriageRouter() {
	if a.triagePtr.Load() != nil {
		return
	}
	a.triageMu.Lock()
	defer a.triageMu.Unlock()
	if a.triagePtr.Load() != nil {
		return
	}
	a.triagePtr.Store(triage.NewRouter(a.triageRouterConfig(a.store)))
}

func (a *App) enqueueFlushDispatch(threadID string, items []triage.QueuedFlushItem) {
	if threadID == "" || len(items) == 0 {
		return
	}
	if hook := a.flushHandoffForTest; hook != nil {
		hook(threadID)
	}
	a.flushDispatch.mu.Lock()
	if a.flushDispatch.stopped || a.shuttingDown.Load() {
		if a.triageRouter() != nil {
			a.triageRouter().ReleaseFlushClaim(threadID, items)
		}
		a.flushDispatch.mu.Unlock()
		return
	}
	a.ensureFlushDispatchMapsLocked()
	// The generation the queue handed the messages out in: a handoff a
	// teardown or a recovery overtook is not this session's to send.
	generation := items[0].DispatchGeneration
	stale := generation != a.currentFlushDispatchGeneration(threadID)
	if !stale {
		a.flushDispatch.queues[threadID] = append(a.flushDispatch.queues[threadID], flushDispatchBatch{
			items:      slices.Clone(items),
			generation: generation,
		})
		a.flushDispatch.inflightItems[threadID] += len(items)
		a.markSendsPendingDirty(threadID)
	}
	// The worker may finish before this callback returns. Retire triage's
	// overlapping claim before starting it, so a later snapshot cannot
	// resurrect a message whose dispatch has already settled.
	if a.triageRouter() != nil {
		a.triageRouter().ReleaseFlushClaim(threadID, items)
	}
	if stale {
		restore := slices.Clone(items)
		a.flushDispatch.wg.Go(func() { a.restoreStaleFlushHandoff(threadID, restore) })
	} else {
		a.startFlushDispatchWorkerLocked(threadID)
	}
	a.flushDispatch.mu.Unlock()
}

// restoreStaleFlushHandoff takes the messages of a handoff that a recovery
// overtook (enqueueFlushDispatch) as that recovery took the rest of the
// queue: back to the composer, or to their owners, while their rows stand.
// A withdrawal took the rows of the others, and they go nowhere
// (restoreFlushItemsToDraftLocked). So does the whole handoff once a Stop's
// teardown or a revert threw its generation's queue away, before the
// restore or while it waited: the drops mark it under the mutation lock
// (discardFlushDispatch), which the restore holds from its check through
// its writes.
func (a *App) flushDispatchCancelContext() context.Context {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	if a.flushDispatch.dispatchCtx == nil {
		a.flushDispatchCtxLocked()
		if a.flushDispatch.stopped || a.shuttingDown.Load() {
			a.flushDispatch.dispatchCancel()
		}
	}
	return a.flushDispatch.dispatchCtx
}

func (a *App) flushRestoreContext() context.Context {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	if a.flushDispatch.restoreCtx == nil {
		a.flushRestoreCtxLocked()
		if a.flushDispatch.restoreAborted.Load() {
			a.flushDispatch.restoreCancel()
		}
	}
	return a.flushDispatch.restoreCtx
}

// flushDispatchCtxLocked makes the dispatch context, a child of the app
// context, when none exists, and returns its cancel. Caller holds
// flushDispatch.mu.
func (a *App) flushDispatchCtxLocked() context.CancelFunc {
	if a.flushDispatch.dispatchCtx == nil {
		a.flushDispatch.dispatchCtx, a.flushDispatch.dispatchCancel = context.WithCancel(a.lifeCtx())
	}
	return a.flushDispatch.dispatchCancel
}

// flushRestoreCtxLocked makes the restore context when none exists, and
// returns its cancel. It is detached from the app context, which Step 1b
// cancels while restores still save cancelled direct sends; only
// drainFlushDispatch ends it. Caller holds flushDispatch.mu.
func (a *App) flushRestoreCtxLocked() context.CancelFunc {
	if a.flushDispatch.restoreCtx == nil {
		a.flushDispatch.restoreCtx, a.flushDispatch.restoreCancel = context.WithCancel(context.WithoutCancel(a.lifeCtx()))
	}
	return a.flushDispatch.restoreCancel
}

// cancelFlushDispatch cancels lock waits for flush dispatch and stale-handoff
// workers at Shutdown Step 1b (even when appCancel is nil in tests), without
// aborting uncontended restoreUndeliveredSends that still need to save
// cancelled direct sends before SQLite closes.
func (a *App) cancelFlushDispatch() {
	if a == nil {
		return
	}
	a.flushDispatch.mu.Lock()
	cancel := a.flushDispatchCtxLocked()
	a.flushDispatch.mu.Unlock()
	cancel()
}

func (a *App) restoreStaleFlushHandoff(threadID string, items []triage.QueuedFlushItem) {
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		return
	}
	dispatchCtx := a.flushDispatchCancelContext()
	unlock, err := a.threadLocks().LockCtx(dispatchCtx, threadID)
	if err != nil {
		return
	}
	defer unlock()
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		return
	}
	unlockMutations, err := a.threadApplication().LockMutationsCtx(dispatchCtx, threadID)
	if err != nil {
		return
	}
	doneStore, ok := a.beginActiveStoreRestore(dispatchCtx, true)
	if !ok {
		unlockMutations()
		return
	}
	defer doneStore()
	if a.triageRouter().FlushGenerationDropped(threadID, items[0].DispatchGeneration) {
		unlockMutations()
		return
	}
	drained := make([]triage.UnconfirmedFlushItem, 0, len(items))
	for _, item := range items {
		drained = append(drained, unconfirmedFromQueued(item))
	}
	sortByEnqueuedAt(drained)
	restore := a.restoreFlushItemsToDraftOwing(threadID, drained, queueRestoredReasonSessionDied)
	unlockMutations()
	a.finishFlushRestore(threadID, restore)
}

// unconfirmedFromQueued is a queued message, never handed to the provider,
// in the form a restore takes.
func unconfirmedFromQueued(item triage.QueuedFlushItem) triage.UnconfirmedFlushItem {
	return triage.UnconfirmedFlushItem{
		QueueItemID:     item.ID,
		Message:         item.Message,
		Payload:         append(json.RawMessage(nil), item.Payload...),
		EnqueuedAt:      item.EnqueuedAt,
		StaleUserItemID: item.StaleUserItemID,
		Settlement:      item.Settlement,
		Queued:          true,
		QueueMembers:    []triage.FlushQueueMember{{QueueItemID: item.ID, NoRow: item.NoRow}},
	}
}

// startFlushDispatchWorkerLocked starts threadID's worker unless one runs.
// The caller holds flushDispatch.mu.
func (a *App) startFlushDispatchWorkerLocked(threadID string) {
	if a.flushDispatch.running[threadID] {
		return
	}
	a.flushDispatch.running[threadID] = true
	if !a.flushDispatch.wg.Go(func() { a.runFlushDispatchWorker(threadID) }) {
		delete(a.flushDispatch.running, threadID)
	}
}

func (a *App) runFlushDispatchWorker(threadID string) {
	for {
		a.flushDispatch.mu.Lock()
		queue := a.flushDispatch.queues[threadID]
		if len(queue) == 0 || a.shuttingDown.Load() {
			delete(a.flushDispatch.queues, threadID)
			delete(a.flushDispatch.running, threadID)
			a.flushDispatch.mu.Unlock()
			return
		}
		batch := queue[0]
		if len(queue) == 1 {
			delete(a.flushDispatch.queues, threadID)
		} else {
			a.flushDispatch.queues[threadID] = queue[1:]
		}
		a.flushDispatch.current[threadID] = batch
		// Under the SAME lock as the pop: the dispatch below can wait on
		// the thread lock for as long as a git operation takes, and the
		// batch must never be invisible to the queue snapshot in between.
		a.flushDispatch.dispatching[threadID] = batch.items
		a.flushDispatch.mu.Unlock()

		a.dispatchFlushWithGeneration(threadID, batch.items, batch.generation)
		if hook := a.flushDispatchReturnedForTest; hook != nil {
			hook(threadID)
		}

		a.flushDispatch.mu.Lock()
		delete(a.flushDispatch.current, threadID)
		delete(a.flushDispatch.dispatching, threadID)
		a.markSendsPendingDirty(threadID)
		if a.currentFlushDispatchGeneration(threadID) == batch.generation {
			a.flushDispatch.inflightItems[threadID] -= len(batch.items)
			if a.flushDispatch.inflightItems[threadID] <= 0 {
				delete(a.flushDispatch.inflightItems, threadID)
			}
		}
		a.flushDispatch.mu.Unlock()
	}
}

func (a *App) flushDispatchItemCount(threadID string) int {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	return a.flushDispatch.inflightItems[threadID]
}

// pendingFlushWorkCount sums every queued and in-flight follow-up message,
// the work idle eviction and a conversation transfer must not lose. It
// reads three counters that the flush handoff updates non-atomically
// (triage queue length, deferred pending count, App inflight count), so it
// holds a.flushDispatch.handoffMu across all three: the mutex
// RegisterQueueItem holds across its enqueue-to-flush handoff. A message
// mid-handoff is then counted as still queued or already in flight, never
// neither.
//
// The lock-free boundary drains do not hold handoffMu; for them the triage
// claim count (see tryFlushQueue) keeps a draining batch inside
// QueuedFlushItemCount until the App inflight count has it. That overlap
// closes the gap only if the triage counts are read first: a batch moving
// from claimed to in flight between the reads is double-counted, never
// missed. Do not reorder these reads.
//
// Callers hold the per-thread action lock, not handoffMu.
func (a *App) pendingFlushWorkCount(threadID string) int {
	a.flushDispatch.handoffMu.Lock()
	defer a.flushDispatch.handoffMu.Unlock()
	total := 0
	if a.triageRouter() != nil {
		total += a.triageRouter().QueuedFlushItemCount(threadID)
		total += a.triageRouter().DeferredPendingFlushItemCount(threadID)
	}
	total += a.flushDispatchItemCount(threadID)
	return total
}

func (a *App) ensureFlushDispatchMapsLocked() {
	if a.flushDispatch.queues == nil {
		a.flushDispatch.queues = make(map[string][]flushDispatchBatch)
	}
	if a.flushDispatch.current == nil {
		a.flushDispatch.current = make(map[string]flushDispatchBatch)
	}
	if a.flushDispatch.dispatching == nil {
		a.flushDispatch.dispatching = make(map[string][]triage.QueuedFlushItem)
	}
	if a.flushDispatch.running == nil {
		a.flushDispatch.running = make(map[string]bool)
	}
	if a.flushDispatch.inflightItems == nil {
		a.flushDispatch.inflightItems = make(map[string]int)
	}
	if a.flushDispatch.flushUnsettled == nil {
		a.flushDispatch.flushUnsettled = make(map[string]struct{})
	}
}

// dropFlushQueue throws away the thread's queue for a revert: the rollback
// is deleting the history these messages were queued against, so they are
// thrown away rather than deferred (dropFlushQueueLocked). Under the
// mutation lock, as a teardown's drop is (settleQueueForTeardown), so a
// message queued during it is in the queue it reads or queued after it.
func (a *App) dropFlushQueue(threadID string) {
	unlock := a.threadApplication().LockMutations(threadID)
	held, _ := a.dropFlushQueueLocked(threadID)
	// A revert that keeps its session (Codex's in-place cut) leaves triage's
	// queue alone, so a message still there is delivered after it, or
	// dropped and returned by the stop a cold cut makes next. What the
	// drop took is gone now and goes back to its owner.
	if a.triageRouter() != nil {
		for _, item := range a.triageRouter().QueuedFlushItems(threadID) {
			held = slices.DeleteFunc(held, func(m ownedMessage) bool { return m.rowID == item.ID })
		}
	}
	unlock()
	a.giveBackToOwners(threadID, held)
}

// dropFlushQueueLocked throws away the thread's queued messages that have
// left triage for the dispatch worker, durable rows included: a rollback
// deleting the history they were queued against, and a teardown dropping the
// queue. A surviving row would make the next boot restore a message the
// user's revert or Stop discarded, and a surviving batch would be dispatched
// to the next session: the worker, once it has the action lock, finds its
// generation gone and sends nothing, and a handoff still on its way arrives
// stale and goes with them (enqueueFlushDispatch). The caller clears
// triage's own queue and holds the thread's mutation lock.
//
// It returns the answers, reminders and remote completions the durable drop
// kept (dropDurableFlushQueue), for the caller to give back to their owners
// once the rest of the queue is gone, and the batches it took from the
// worker, for a caller that must also retire the rows a requeued message
// still has (QueuedFlushItem.StaleUserItemID).
func (a *App) dropFlushQueueLocked(threadID string) ([]ownedMessage, []triage.QueuedFlushItem) {
	held := a.dropDurableFlushQueue(threadID)
	return held, a.takeFlushDispatch(threadID, true)
}

// takeFlushDispatch takes every message the dispatch holds for a thread and
// has not written, and starts the thread's next generation, so the worker
// sends none of them and a handoff still on its way arrives stale. dropped
// says the caller throws the queue away (a Stop's teardown, a revert), and
// such a handoff goes with it; a session end's restore takes them back
// (advanceFlushDispatchGenerationLocked).
func (a *App) takeFlushDispatch(threadID string, dropped bool) []triage.QueuedFlushItem {
	a.flushDispatch.mu.Lock()
	a.ensureFlushDispatchMapsLocked()
	a.advanceFlushDispatchGenerationLocked(threadID, dropped)
	var drained []triage.QueuedFlushItem
	if current, ok := a.flushDispatch.current[threadID]; ok {
		drained = append(drained, current.items...)
		delete(a.flushDispatch.current, threadID)
	}
	for _, batch := range a.flushDispatch.queues[threadID] {
		drained = append(drained, batch.items...)
	}
	delete(a.flushDispatch.queues, threadID)
	delete(a.flushDispatch.dispatching, threadID)
	delete(a.flushDispatch.inflightItems, threadID)
	a.markSendsPendingDirty(threadID)
	a.flushDispatch.mu.Unlock()
	return drained
}

// wantedFlushItems checks both a put-back and the next dispatch under
// the mutation lock. A cancellation that lost to a committed write left
// its row intact. Once the provider refuses that write the receipt rules
// out another attempt. Retire its row and disarm its delivery stop.
// Rowless recovery copies still need the receipt check. Put-back keeps
// copies on a read error, but commit cannot proceed until a read succeeds.
func (a *App) wantedFlushItems(threadID string, items []triage.QueuedFlushItem) (map[string]bool, error) {
	present, err := a.store.FlushQueueItemsPresent(threadID, rowIDs(items))
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.NoRow {
			present[item.ID] = true
		}
		if !present[item.ID] || !bytes.Contains(item.Payload, []byte(threadRequestSendIDPrefix)) {
			continue
		}
		var payload flushQueuePayload
		if err := json.Unmarshal(item.Payload, &payload); err != nil {
			return nil, fmt.Errorf("read queued request: %w", err)
		}
		cancelled, err := a.cancelledFlushRequest(threadID, payload.SendID, payload.JoinedSendIDs)
		if err != nil {
			return nil, err
		}
		if !cancelled {
			continue
		}
		if !item.NoRow {
			if err := a.store.DeleteFlushQueueItem(item.ID); err != nil {
				return nil, err
			}
		}
		delete(present, item.ID)
	}
	return present, nil
}

func (a *App) cancelledFlushRequest(threadID, sendID string, joined []string) (bool, error) {
	// A recovered join is one stored message. Its first id alone
	// cannot authorize dropping the other members.
	if len(joined) > 0 {
		return false, nil
	}
	token := threadRequestSendIDToken(sendID)
	if token == "" {
		return false, nil
	}
	unlock := a.threadRequestSettleLock(token)
	defer unlock()
	receipt, found, err := a.store.GetThreadRequestReceipt(token)
	if err != nil || !found || receipt.TargetThreadID != threadID || receipt.State != store.ThreadReceiptCancelled {
		return false, err
	}
	a.disarmRequestCancel(token)
	return true, nil
}

// rowIDs are the ids of items that have a durable row.
func rowIDs(items []triage.QueuedFlushItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if !item.NoRow {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

// requeueWantedFlushItems puts items, which a dispatch took and did not
// write, back on the queue for its next trigger, less those whose rows a
// withdrawal took meanwhile, under the mutation lock the withdrawal takes.
// The timeline row such a message still had goes with it
// (retireWithdrawnCopies). The caller holds the thread's action lock.
func (a *App) requeueWantedFlushItems(threadID string, items []triage.QueuedFlushItem) {
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		return
	}
	unlock, err := a.threadApplication().LockMutationsCtx(a.flushDispatchCancelContext(), threadID)
	if err != nil {
		return
	}
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		unlock()
		return
	}
	wanted, err := a.wantedFlushItems(threadID, items)
	if err != nil {
		// Keep the copies on a read failure. Commit must check again.
		log.Printf("flush queue: check wanted messages of %s: %v", threadID, err)
	}
	var withdrawn []triage.QueuedFlushItem
	for _, item := range items {
		if err != nil || wanted[item.ID] {
			a.triageRouter().RegisterQueueItem(threadID, item)
		} else {
			withdrawn = append(withdrawn, item)
		}
	}
	retireErr := a.retireWithdrawnCopies(threadID, withdrawn)
	unlock()
	a.finishRequeue(threadID, requeueOutcome{retire: retireErr})
}

// retireWithdrawnCopies takes out of the timeline the rows that copies of
// withdrawn messages still had from an earlier dispatch
// (QueuedFlushItem.StaleUserItemID): the copy that carries a row's cleanup is
// the only thing that would retire it.
func (a *App) retireWithdrawnCopies(threadID string, copies []triage.QueuedFlushItem) error {
	var rows []string
	for _, item := range copies {
		if item.StaleUserItemID != "" {
			rows = append(rows, item.StaleUserItemID)
		}
	}
	return a.retireWithdrawnRows(threadID, rows)
}

// commitFlushGroup is a group's commit point, before anything of the group
// is persisted or written: under the thread's mutation lock, which a
// withdrawal takes, it checks which messages are still wanted,
// drops the others from the group and from the batch
// the worker holds, and marks the rest as being written, which a
// withdrawal from now on finds dispatched (flushItemWritten). A withdrawal
// and a send of one message are thereby ordered: whichever takes the lock
// first wins. The timeline row a dropped message still had goes with it
// (retireWithdrawnCopies). A message whose earlier row the store keeps as
// history (store.ErrUserRowIsHistory) was delivered: it leaves the group
// and settles as a dispatched one, so its row's refusal to be taken back
// never holds the queue (settleDeliveredHistory). The caller holds the
// thread's action lock.
func (a *App) commitFlushGroup(threadID string, generation uint64, group []triage.QueuedFlushItem) ([]triage.QueuedFlushItem, error) {
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		return nil, ErrShuttingDown
	}
	dispatchCtx := a.flushDispatchCancelContext()
	unlock, err := a.threadApplication().LockMutationsCtx(dispatchCtx, threadID)
	if err != nil {
		return nil, ErrShuttingDown
	}
	if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
		unlock()
		return nil, ErrShuttingDown
	}
	present, err := a.wantedFlushItems(threadID, group)
	if err != nil {
		unlock()
		return nil, err
	}
	var staleRows []string
	for _, item := range group {
		staleRows = append(staleRows, staleRowsOf(item)...)
	}
	history := a.historyRows(threadID, staleRows)
	sending := make([]triage.QueuedFlushItem, 0, len(group))
	writing := make(map[string]struct{}, len(group))
	dropped := make(map[string]struct{})
	var withdrawn []triage.QueuedFlushItem
	var delivered []triage.UnconfirmedFlushItem
	for _, item := range group {
		switch {
		case !present[item.ID]:
			dropped[item.ID] = struct{}{}
			withdrawn = append(withdrawn, item)
		case history[item.StaleUserItemID]:
			dropped[item.ID] = struct{}{}
			delivered = append(delivered, unconfirmedFromQueued(item))
		default:
			sending = append(sending, item)
			writing[item.ID] = struct{}{}
		}
	}
	a.flushDispatch.mu.Lock()
	if current, ok := a.flushDispatch.current[threadID]; ok && current.generation == generation {
		current.items = withoutIDs(current.items, dropped)
		current.writing = writing
		a.flushDispatch.current[threadID] = current
	}
	if len(dropped) > 0 {
		a.forgetDispatchingLocked(threadID, dropped)
	}
	a.flushDispatch.mu.Unlock()
	retireErr := a.retireWithdrawnCopies(threadID, withdrawn)
	unlock()
	a.settleDeliveredHistory(threadID, delivered)
	a.finishRequeue(threadID, requeueOutcome{retire: retireErr})
	return sending, nil
}

// finishFlushGroup takes a group the worker settled or put back on the
// queue out of the batch it holds, and ends its write.
func (a *App) finishFlushGroup(threadID string, generation uint64, group []triage.QueuedFlushItem) {
	done := make(map[string]struct{}, len(group))
	for _, item := range group {
		done[item.ID] = struct{}{}
	}
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	current, ok := a.flushDispatch.current[threadID]
	if !ok || current.generation != generation {
		return
	}
	current.items = withoutIDs(current.items, done)
	current.writing = nil
	a.flushDispatch.current[threadID] = current
}

// withoutIDs is items less those ids names, in a new slice.
func withoutIDs(items []triage.QueuedFlushItem, ids map[string]struct{}) []triage.QueuedFlushItem {
	return slices.DeleteFunc(slices.Clone(items), func(item triage.QueuedFlushItem) bool {
		_, gone := ids[item.ID]
		return gone
	})
}

// forgetDispatchingLocked takes ids out of the not-yet-delivered remainder
// the queue snapshot shows. The caller holds flushDispatch.mu.
func (a *App) forgetDispatchingLocked(threadID string, ids map[string]struct{}) {
	if remaining := withoutIDs(a.flushDispatch.dispatching[threadID], ids); len(remaining) == 0 {
		delete(a.flushDispatch.dispatching, threadID)
	} else {
		a.flushDispatch.dispatching[threadID] = remaining
	}
	a.markSendsPendingDirty(threadID)
}

// flushItemWritten reports whether a dispatch committed to write the queued
// message row is the row of, or wrote it and the provider has not confirmed
// it (an answer's row stands until its echo): a withdrawal finds it
// dispatched. The caller holds the thread's mutation lock, which a group's
// commit point takes, so no group commits meanwhile.
func (a *App) flushItemWritten(threadID string, row store.FlushQueueItem) bool {
	if row.DispatchItemID != "" {
		return true
	}
	a.flushDispatch.mu.Lock()
	current, ok := a.flushDispatch.current[threadID]
	_, writing := current.writing[row.ID]
	writing = ok && writing && current.generation == a.currentFlushDispatchGeneration(threadID)
	a.flushDispatch.mu.Unlock()
	if writing {
		return true
	}
	if a.triageRouter() == nil {
		return false
	}
	for _, sent := range a.triageRouter().UnconfirmedFlushSends(threadID) {
		if sent.QueueItemID == row.ID || (row.SendID != "" && slices.Contains(unconfirmedMembersOf(sent).ids, row.SendID)) {
			return true
		}
	}
	return false
}

// forgetUnsentCopies takes a withdrawn message's copies out of what the
// queue snapshot shows: triage's queue and the batches the dispatch holds.
// The message's row is the authority, so a copy this does not reach, as in
// triage's handoff, is dropped at the dispatch's commit point; this only
// keeps the snapshot from listing it until then. It returns the copies it
// took, whose timeline rows go with them (retireWithdrawnCopies).
func (a *App) forgetUnsentCopies(threadID, id string) []triage.QueuedFlushItem {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	a.ensureFlushDispatchMapsLocked()
	var copies []triage.QueuedFlushItem
	if a.triageRouter() != nil {
		if item, ok := a.triageRouter().RemoveQueuedFlushItem(threadID, id); ok {
			copies = append(copies, item)
		}
	}
	gone := map[string]struct{}{id: {}}
	taken := func(items []triage.QueuedFlushItem) {
		for _, item := range items {
			if item.ID == id {
				copies = append(copies, item)
			}
		}
	}
	queue := a.flushDispatch.queues[threadID]
	for i, batch := range queue {
		kept := withoutIDs(batch.items, gone)
		if len(kept) == len(batch.items) {
			continue
		}
		taken(batch.items)
		if len(kept) == 0 {
			queue = slices.Delete(queue, i, i+1)
		} else {
			batch.items = kept
			queue[i] = batch
		}
		a.flushDispatch.queues[threadID] = queue
		if a.flushDispatch.inflightItems[threadID]--; a.flushDispatch.inflightItems[threadID] <= 0 {
			delete(a.flushDispatch.inflightItems, threadID)
		}
		break
	}
	if current, ok := a.flushDispatch.current[threadID]; ok {
		taken(current.items)
		current.items = withoutIDs(current.items, gone)
		a.flushDispatch.current[threadID] = current
	}
	a.forgetDispatchingLocked(threadID, gone)
	return copies
}

// currentFlushDispatchGeneration is the thread's dispatch generation, kept
// where the queue stamps each handoff with it
// (triage.FlushDispatchGeneration).
func (a *App) currentFlushDispatchGeneration(threadID string) uint64 {
	if a.triageRouter() == nil {
		return 0
	}
	return a.triageRouter().FlushDispatchGeneration(threadID)
}

// advanceFlushDispatchGenerationLocked starts the thread's next dispatch
// generation; dropped says the queue was thrown away, not recovered
// (triage.AdvanceFlushDispatchGeneration). The caller holds
// flushDispatch.mu, so a worker reading the generation under it sees the
// bump with the bookkeeping it went with.
func (a *App) advanceFlushDispatchGenerationLocked(threadID string, dropped bool) {
	if a.triageRouter() != nil {
		a.triageRouter().AdvanceFlushDispatchGeneration(threadID, dropped)
	}
}

func (a *App) isFlushDispatchGenerationCurrent(threadID string, generation uint64) bool {
	return a.currentFlushDispatchGeneration(threadID) == generation
}

// shutdownRestoreGrace bounds how long drainFlushDispatch keeps restoreCtx
// alive so uncontended restoreUndeliveredSends triggered by closing sessions
// can save cancelled direct sends before aborting any lock-contended restores.
const shutdownRestoreGrace = 250 * time.Millisecond

// drainFlushDispatch closes the flush-dispatch stop gate so no further flush
// workers or undelivered-send restores can start, and waits up to timeout for
// every running member to finish. Shutdown runs this after provider sessions
// close and their event queues drain, before SQLite closes.
func (a *App) drainFlushDispatch(ctx context.Context, timeout time.Duration) error {
	if a == nil {
		return nil
	}
	a.flushDispatch.mu.Lock()
	a.flushDispatch.stopped = true
	a.flushDispatch.wg.Stop()
	dispatchCancel := a.flushDispatchCtxLocked()
	restoreCancel := a.flushRestoreCtxLocked()
	a.flushDispatch.mu.Unlock()

	dispatchCancel()

	grace := min(timeout, shutdownRestoreGrace)
	if err := a.waitFlushDispatch(ctx, grace); err == nil {
		a.flushDispatch.mu.Lock()
		a.flushDispatch.restoreAborted.Store(true)
		a.flushDispatch.activeStoreWG.Stop()
		a.flushDispatch.mu.Unlock()
		restoreCancel()
		a.joinWorkGroup(ctx, &a.flushDispatch.activeStoreWG, "active flush-restore store work")
		return a.markUndeliveredDirectSendsForBootRestore()
	}

	// Any uncontended undelivered-send restore has had grace to acquire locks
	// and persist its draft. Abort remaining lock waits and close activeStoreWG
	// under flushDispatch.mu so no new restore can enter SQLite after this
	// point, then join every already-admitted restore before marking remaining
	// direct sends and closing SQLite.
	a.flushDispatch.mu.Lock()
	a.flushDispatch.restoreAborted.Store(true)
	a.flushDispatch.activeStoreWG.Stop()
	a.flushDispatch.mu.Unlock()
	restoreCancel()

	remaining := timeout - grace
	if remaining <= 0 {
		remaining = 200 * time.Millisecond
	}
	waitErr := a.waitFlushDispatch(ctx, remaining)
	a.joinWorkGroup(ctx, &a.flushDispatch.activeStoreWG, "active flush-restore store work")
	markErr := a.markUndeliveredDirectSendsForBootRestore()
	return errors.Join(waitErr, markErr)
}

// beginActiveStoreRestore atomically checks under flushDispatch.mu that
// shutdown has not aborted restores (and, for non-direct-send paths, is not
// shutting down) and ctx is live, then registers the caller on activeStoreWG.
// The returned done function MUST be deferred by the caller so
// drainFlushDispatch waits for every admitted SQLite restore before
// store.Close().
func (a *App) beginActiveStoreRestore(ctx context.Context, rejectOnShuttingDown bool) (func(), bool) {
	a.flushDispatch.mu.Lock()
	if a.flushDispatch.restoreAborted.Load() ||
		(rejectOnShuttingDown && ctx.Done() != nil && a.shuttingDown.Load()) ||
		(ctx.Done() != nil && ctx.Err() != nil) {
		a.flushDispatch.mu.Unlock()
		return nil, false
	}
	done, ok := a.flushDispatch.activeStoreWG.Enter()
	a.flushDispatch.mu.Unlock()
	return done, ok
}

// beginPostSendSettlement reserves the independent postSendWG gate BEFORE a
// flush-dispatch write reaches the provider so Shutdown Step 9's
// closeStoreRestoreGate waits for durable success/failure settlement before
// closing SQLite, and aborts pre-write if store close has already begun.
func (a *App) beginPostSendSettlement() (func(), bool) {
	return a.flushDispatch.postSendWG.Enter()
}

// closeStoreRestoreGate closes postSendWG and joins any remaining post-send
// settlements right before Shutdown Step 9 closes SQLite.
func (a *App) closeStoreRestoreGate(ctx context.Context) {
	if a == nil {
		return
	}
	a.flushDispatch.postSendWG.Stop()
	a.joinWorkGroup(ctx, &a.flushDispatch.postSendWG, "accepted flush-dispatch post-send settlement")
}

// joinWorkGroup waits for every admitted member of wg to finish before
// proceeding, logging if work runs past ctx's deadline (mirroring
// transport.Server.joinHandlers).
func (a *App) joinWorkGroup(ctx context.Context, wg *workgroup.Group, label string) {
	err := wg.WaitContext(ctx)
	if err == nil {
		return
	}
	log.Printf("app: shutdown: %s is still running past the drain deadline (%v); waiting for it before closing SQLite", label, err)
	if hook := a.flushDispatch.testOnJoinActiveStoreWait; hook != nil {
		hook()
	}
	wg.Wait()
}

// markUserRowConfirmedUnrun persists confirmedUnrun=true on a user_text row so
// boot recovery unconditionally retires the unrun row and restores its text to
// the composer draft even if a later turn exists.
func (a *App) markUserRowConfirmedUnrun(threadID, itemID string) error {
	if a == nil || a.store == nil || threadID == "" || itemID == "" {
		return nil
	}
	_, _, err := a.store.UpdateItemMetaMerge(threadID, itemID, func(raw string) (string, error) {
		return itemmeta.SetConfirmedUnrun(raw, true)
	}, time.Now().UnixMilli())
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("mark undelivered direct send %s/%s: %w", threadID, itemID, err)
	}
	return nil
}

// markUndeliveredDirectSendsForBootRestore marks any remaining unrun direct
// sends (a cancelled send whose restore timed out behind a held thread lock, or
// a clean-exit discarded send that never fired sendUndelivered) with
// confirmedUnrun=true on their user_text rows before SQLite closes. Next boot's
// restoreDurableFlushQueueAtBoot (store.ListUnconfirmedUserRows) unconditionally
// deletes the unrun rows and restores their text into the composer draft even
// if a later turn already exists.
func (a *App) markUndeliveredDirectSendsForBootRestore() error {
	if a == nil || a.triageRouter() == nil || a.store == nil {
		return nil
	}
	remaining := a.triageRouter().DrainAllUndeliveredSends()
	if len(remaining) == 0 {
		return nil
	}
	var errs []error
	for threadID, items := range remaining {
		for _, item := range items {
			if item.QuietItem == nil || item.QuietItem.ID == "" {
				continue
			}
			if err := a.markUserRowConfirmedUnrun(threadID, item.QuietItem.ID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// waitFlushDispatch waits up to timeout for in-flight flush dispatch workers
// to finish without closing the stop gate.
func (a *App) waitFlushDispatch(ctx context.Context, timeout time.Duration) error {
	if a == nil {
		return nil
	}
	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return a.flushDispatch.wg.WaitContext(drainCtx)
}

// flushQueuePayload is the local-scope alias for flushqueue.Payload.
// Kept as a local name so the compile-time drift guard in
// app_flush_queue_test.go and the in-place reads/writes from
// the dispatch + RegisterQueueItem don't need cosmetic churn.
type flushQueuePayload = flushqueue.Payload

// noteFlushDispatchItemSettled drops one item from the in-flight remainder.
// Called once its `queue_flushed` is about to be emitted (Zone 2 takes over)
// or once a failure has put it back on the triage queue (Zone 1 takes it
// back): never in between, so no snapshot can miss it and none can show it
// twice.
func (a *App) noteFlushDispatchItemSettled(threadID, itemID string) {
	if itemID == "" {
		return
	}
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	a.noteFlushDispatchItemSettledLocked(threadID, itemID)
}

func (a *App) noteFlushDispatchItemSettledLocked(threadID, itemID string) {
	remaining := a.flushDispatch.dispatching[threadID]
	for i, item := range remaining {
		if item.ID != itemID {
			continue
		}
		next := make([]triage.QueuedFlushItem, 0, len(remaining)-1)
		next = append(next, remaining[:i]...)
		next = append(next, remaining[i+1:]...)
		if len(next) == 0 {
			delete(a.flushDispatch.dispatching, threadID)
		} else {
			a.flushDispatch.dispatching[threadID] = next
		}
		a.markSendsPendingDirty(threadID)
		return
	}
}

// noteFlushDispatchGroupSettled drops every member of a dispatch group: a
// joined group leaves the queue on one write, and an empty member settles
// with the group it dropped out of.
func (a *App) noteFlushDispatchGroupSettled(threadID string, group []triage.QueuedFlushItem) {
	for _, item := range group {
		a.noteFlushDispatchItemSettled(threadID, item.ID)
	}
}

// pendingFlushDispatchItemsLocked lists every queued message the App layer is
// holding for a thread: the remainder of the batch being dispatched, then
// the batches still waiting for the worker. Current generation only: a
// rollback's discarded batches are not queued for anyone.
func (a *App) pendingFlushDispatchItemsLocked(threadID string) []triage.QueuedFlushItem {
	generation := a.currentFlushDispatchGeneration(threadID)
	var out []triage.QueuedFlushItem
	out = append(out, a.flushDispatch.dispatching[threadID]...)
	for _, batch := range a.flushDispatch.queues[threadID] {
		if batch.generation != generation {
			continue
		}
		out = append(out, batch.items...)
	}
	return out
}

// pendingFlushDispatchItems is pendingFlushDispatchItemsLocked for a caller
// that does not hold the dispatch lock.
func (a *App) pendingFlushDispatchItems(threadID string) []triage.QueuedFlushItem {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	return a.pendingFlushDispatchItemsLocked(threadID)
}

// queueSnapshotForThread is the ONE queue snapshot every wire surface
// publishes. A queued message is somewhere in the handoff chain at all
// times (triage queue → triage claim → App dispatch batch → in-flight
// item) and this reads the whole chain, oldest first, so no point in the
// chain can publish a snapshot that omits a message the user is still
// waiting on. The overlap between the App's batch and triage's claim (the
// instant the dispatcher is invoked, when both hold it) dedupes by id.
// A message that never waited in triage's queue is marked Dispatching
// (triage.QueuedFlushItem.Waited).
func (a *App) queueSnapshotForThread(threadID string) []QueuedItem {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	return a.queueSnapshotForThreadLocked(threadID)
}

// flushQueueHolds reports whether threadID has a message anywhere in the
// chain queueSnapshotForThread reads, without building the snapshot.
func (a *App) flushQueueHolds(threadID string) bool {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	if len(a.pendingFlushDispatchItemsLocked(threadID)) > 0 {
		return true
	}
	return a.triageRouter() != nil && len(a.triageRouter().QueuedFlushItems(threadID)) > 0
}

// Lock order is dispatch bookkeeping before triage. The triage dispatcher
// always runs outside the router lock. Holding both stops a snapshot from
// missing a message moving from triage into the worker.
func (a *App) queueSnapshotForThreadLocked(threadID string) []QueuedItem {
	pending := a.pendingFlushDispatchItemsLocked(threadID)
	var queued []triage.QueuedFlushItem
	if a.triageRouter() != nil {
		queued = a.triageRouter().QueuedFlushItems(threadID)
	}
	if len(pending)+len(queued) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(pending)+len(queued))
	out := make([]QueuedItem, 0, len(pending)+len(queued))
	for _, item := range append(pending, queued...) {
		if _, duplicate := seen[item.ID]; duplicate {
			continue
		}
		seen[item.ID] = struct{}{}
		out = append(out, flushqueue.ItemFromTriage(threadID, item))
	}
	return out
}

// dispatchFlushWithGeneration sends one batch under the thread's action
// lock, starting the thread's session first when it has none
// (lockFlushDispatch). Each group then has its commit point
// (commitFlushGroup), right before anything of it is persisted or written: a
// message withdrawn before it is not sent, and a withdrawal after it finds the
// message dispatched.
//
// A drain is split into GROUPS (groupFlushDispatch) and each group becomes
// exactly one provider message. Codex and claude-tui take one group per item;
// headless Claude takes the whole drain as one group, because its own command
// queue merges a multi-message boundary drain into one transcript entry under
// the LAST uuid: see flushDispatchJoinsMessages and claude-wire.md
// §Queued-message consumption.
//
// Per-group flow:
//
//  1. Decode each member's QueuedFlushItem.Payload into flushQueuePayload
//     and resolve its attachments + source/revision plan refs (same shape
//     Send and Steer use). A failure here is BEFORE any durable or wire
//     effect, so nothing is sent and every member requeues in order.
//  2. Join the resolved members into one message: one content string, one
//     attachment list, one meta carrying every member's send id
//     (joinFlushMembers). A single-member group joins to itself.
//  3. Allocate a stable AO identity independently of its turn placement.
//  4. Register the pending-send marker; provider-specific:
//     - Claude with active turn: EAGER persist. The user_text row is
//     persisted immediately at the active turn's index so it appears
//     in the timeline at the point it was dispatched (before any
//     response items the agent produces after). A non-deferred
//     pending send is registered at the response turn so
//     resolveTurnIndexOnStart opens a fresh turn for the response.
//     On echo, attachProviderItemIDToUserRow stamps provider_item_id.
//     Publish queue_flushed after quiet persistence and before the
//     provider write. The pending registry then covers live-state reads.
//     - Claude without active turn / Codex: DEFERRED persist. The
//     row is deferred via RegisterPendingFlushSend and persisted at
//     echo time via persistDeferredUserText at MAX+1 item_index.
//  5. Call the provider:
//     - Claude: sess.Send writes a fresh user envelope to stdin;
//     Claude's queue processor (queryGuard-gated) consumes it between
//     turns.
//     - Codex: sess.Steer pushes onto the active turn's
//     pending_input. Falls back to sess.Send when Steer returns
//     ErrNoActiveTurn.
//
// On any definite group error, the dispatcher persists a sibling `error`
// row, aborts the current batch, and requeues the group plus every group
// not yet attempted, less the messages withdrawn meanwhile
// (requeueWantedFlushItems).
func (a *App) dispatchFlushWithGeneration(threadID string, items []triage.QueuedFlushItem, generation uint64) {
	if len(items) == 0 {
		return
	}

	unlock, ready := a.lockFlushDispatch(threadID, items, generation)
	if !ready {
		return
	}
	defer unlock()

	groups := a.groupFlushDispatch(threadID, items)
	retried := false
	for i := 0; i < len(groups); i++ {
		group := groups[i]
		if !a.isFlushDispatchGenerationCurrent(threadID, generation) {
			return
		}
		if hook := a.flushGroupCommitForTest; hook != nil {
			hook(threadID, false)
		}
		committed, err := a.commitFlushGroup(threadID, generation, group)
		if err != nil {
			if errors.Is(err, ErrShuttingDown) || a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
				for _, unattempted := range groups[i:] {
					a.noteFlushDispatchGroupSettled(threadID, unattempted)
					a.finishFlushGroup(threadID, generation, unattempted)
				}
				return
			}
			// Nothing of this group or the rest was sent, and without the
			// rows read none is known withdrawn: all of it goes back.
			log.Printf("flush dispatch: thread=%s items=[%s]: %v", threadID, flushGroupIDs(group), err)
			for _, unattempted := range groups[i:] {
				for _, item := range unattempted {
					a.triageRouter().RegisterQueueItem(threadID, item)
				}
				a.noteFlushDispatchGroupSettled(threadID, unattempted)
				a.finishFlushGroup(threadID, generation, unattempted)
			}
			a.emitQueueStateChanged(threadID)
			return
		}
		if hook := a.flushGroupCommitForTest; hook != nil {
			hook(threadID, true)
		}
		if len(committed) == 0 {
			continue
		}
		group = committed
		var doneSettle func()
		releaseSettle := func() {
			if doneSettle != nil {
				doneSettle()
				doneSettle = nil
			}
		}
		flushedItems, flushedEmitted, requeue, written, err := a.dispatchFlushGroup(threadID, group, &doneSettle)
		if errors.Is(err, errFlushSessionMustMove) && !retried {
			// The turn the group was to join ended before the steer, and
			// the session must move for the thread's access. The group goes
			// again now, from its commit, ahead of anything queued since:
			// that attempt moves the session first. A second refusal
			// requeues it (kickMovedFlush).
			retried = true
			releaseSettle()
			groups[i] = requeue
			i--
			continue
		}
		if errors.Is(err, errEmptyUserMessage) || errors.Is(err, errFlushRequestCancelled) {
			// Empty legacy rows and cancelled requests have nothing left
			// to send. Continue with the rest of the batch.
			a.noteFlushDispatchGroupSettled(threadID, group)
			a.settleFlushGroup(threadID, group, "")
			releaseSettle()
			a.finishFlushGroup(threadID, generation, group)
			continue
		}
		if err != nil {
			log.Printf("flush dispatch: thread=%s items=[%s]: %v", threadID, flushGroupIDs(group), err)
			if !a.isFlushDispatchGenerationCurrent(threadID, generation) {
				releaseSettle()
				return
			}
			// The FAILING group requeues too, ahead of the unattempted
			// tail: dropping it would leave the message in no state at
			// all. Its StaleUserItemID reflects
			// how far dispatch got: the original marker when cleanup
			// never ran or failed, cleared once cleanup succeeded, the
			// fresh row id once a quiet persist landed.
			// Requeue FIRST, then drop the in-flight record: the triage
			// queue has the item back before this layer stops vouching
			// for it, so a snapshot from another goroutine in between
			// still sees it. The failed group's write ends before the
			// requeue reads its rows, so a withdrawal from then on removes
			// the message rather than finding it dispatched.
			back := slices.Clone(requeue)
			for _, unattempted := range groups[i+1:] {
				back = append(back, unattempted...)
			}
			if errors.Is(err, ErrShuttingDown) || a.shuttingDown.Load() || a.lifeCtx().Err() != nil {
				// Preserve durable queue rows for next boot without blocking on
				// mutation locks or emitting a spurious error row during shutdown.
				// If a rowless retry lost its StaleUserItemID before a durable
				// replacement landed, persist a queue row before returning.
				for _, item := range back {
					if item.NoRow && item.StaleUserItemID == "" {
						_ = a.persistRequeuedFlushItem(threadID, item)
					}
				}
				releaseSettle()
				a.finishFlushGroup(threadID, generation, back)
				a.noteFlushDispatchGroupSettled(threadID, back)
				return
			}
			if _, hasSession := a.sessionManager().get(threadID); !hasSession {
				if errors.Is(err, ErrShuttingDown) || a.lifeCtx().Err() != nil ||
					errors.Is(err, store.ErrThreadDeleting) || errors.Is(err, store.ErrThreadDeleteClaimed) {
					// Preserve durable queue rows for next boot or let deletion
					// clean them up without emitting a spurious error row.
					releaseSettle()
					a.finishFlushGroup(threadID, generation, back)
					a.noteFlushDispatchGroupSettled(threadID, back)
					return
				}
				// No live session remains (for example, pre-send account switch
				// reconnect stopped the old session and failed to start the new
				// one). Restore the batch to the composer with a visible error
				// instead of silently stranding it in Zone 1.
				a.emitErrorToThread(threadID, err.Error())
				releaseSettle()
				a.finishFlushGroup(threadID, generation, back)
				a.noteFlushDispatchGroupSettled(threadID, back)
				drained := make([]triage.UnconfirmedFlushItem, 0, len(back))
				for _, item := range back {
					drained = append(drained, unconfirmedFromQueued(item))
				}
				if slices.ContainsFunc(drained, func(item triage.UnconfirmedFlushItem) bool {
					return slices.ContainsFunc(unconfirmedMembersOf(item).ids, appWrittenSendID)
				}) {
					a.noteAgentNoticeStartFailed(threadID)
				}
				a.restoreFlushItemsToDraftLockedCtx(a.flushDispatchCancelContext(), threadID, drained, queueRestoredReasonSessionDied)
				return
			}
			a.finishFlushGroup(threadID, generation, back)
			a.requeueWantedFlushItems(threadID, back)
			releaseSettle()
			a.noteFlushDispatchGroupSettled(threadID, back)
			a.emitQueueStateChanged(threadID)
			if errors.Is(err, errFlushSessionMustMove) {
				a.kickMovedFlush(threadID)
			}
			return
		}
		if !flushedEmitted {
			// Zone 2 takes the message over here, so this layer stops
			// publishing it as queued in the same step.
			a.publishFlushDispatch(threadID, group, flushedItems)
		}
		// A successful provider write is one of the two settlement endpoints for
		// an injected message; session-death recovery into the composer is the
		// other. The shared settlement is exactly-once if those paths race, and
		// every member of a joined group settles on the one write that carried
		// it.
		a.settleFlushGroup(threadID, group, written)
		releaseSettle()
		a.finishFlushGroup(threadID, generation, group)
	}
	a.emitQueueStateChanged(threadID)
}

// lockFlushDispatch takes the thread's action lock for one batch's dispatch
// and readies the thread to take it. It reports whether the batch is to be
// sent; only then does the caller hold the lock and release it with the
// returned func.
//
// A thread a delete claimed is waited on, without the lock and with the
// batch still the worker's current one, until the delete decides
// (waitDeleteDecision), and the dispatch is then tried again from the top: a
// refused delete's batch is sent as if the claim had never stood, and a
// committed thread is sent nothing, its queue its teardown's. The check runs
// under the lock the delete's verify takes, so a batch either went before
// the verify read the thread or waits. A thread with no session has it
// started for the batch (ensureSessionForFlushLocked), and a claim that start
// meets is waited on the same way.
func (a *App) lockFlushDispatch(threadID string, items []triage.QueuedFlushItem, generation uint64) (func(), bool) {
	dispatchCtx := a.flushDispatchCancelContext()
	for {
		if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
			return nil, false
		}
		unlock, err := a.threadLocks().LockCtx(dispatchCtx, threadID)
		if err != nil {
			// Shut down while waiting for the thread action lock: durable
			// queue rows stay in SQLite for the next boot's composer restore.
			return nil, false
		}
		if a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() {
			unlock()
			return nil, false
		}
		outcome := a.readyFlushDispatchLocked(threadID, items, generation)
		if outcome == flushSessionReady {
			return unlock, true
		}
		unlock()
		if outcome != flushSessionClaimed {
			return nil, false
		}
		if !a.waitDeleteDecision(dispatchCtx, threadID) {
			// Shut down, or a claim no delete decides: the rows are the next boot's.
			return nil, false
		}
	}
}

// readyFlushDispatchLocked is one try of lockFlushDispatch under the
// thread's action lock.
func (a *App) readyFlushDispatchLocked(threadID string, items []triage.QueuedFlushItem, generation uint64) flushSession {
	if !a.isFlushDispatchGenerationCurrent(threadID, generation) {
		return flushSessionNone
	}
	err := a.store.CheckThreadNotDeleting(threadID)
	switch {
	case errors.Is(err, store.ErrThreadDeleteClaimed):
		return flushSessionClaimed
	case errors.Is(err, store.ErrThreadDeleting):
		return flushSessionNone
	case err != nil:
		// Nothing was sent: the batch, less what was withdrawn, goes back on
		// the queue for the next trigger, as a failed group does.
		log.Printf("flush dispatch: thread=%s items=[%s]: %v", threadID, flushGroupIDs(items), err)
		a.requeueFlushBatch(threadID, items, generation)
		return flushSessionNone
	}
	return a.ensureSessionForFlushLocked(threadID, items, generation)
}

// flushSession is what readying a thread for a batch came to.
type flushSession int

const (
	// flushSessionReady: a session runs, or the batch has nothing to send
	// (dispatchFlushGroup settles empty items without one).
	flushSessionReady flushSession = iota
	// flushSessionClaimed: a delete claimed the thread; the dispatch waits
	// for its decision and tries again.
	flushSessionClaimed
	// flushSessionNone: nothing is sent now. The batch went back to the
	// queue or the composer, or is its teardown's.
	flushSessionNone
)

// ensureSessionForFlushLocked starts the thread's session for a batch queued
// while it had none: a message accepted while the thread was stopped (its
// session died, its worktree was removed, it was reconnecting) is sent the way
// a direct send is, by starting the session. When the session cannot start,
// the batch goes back to the composer with the reason on the thread, so the
// message is never left queued with nothing to send it. Caller holds the
// thread action lock.
//
// The start is a door like any other, so it respects the fences a notice's
// start does (startAgentNoticeSession): a thread a Stop is bringing to rest
// and an archived thread start nothing. The batch goes back to the queue
// unsent, for the rest or the archive to take back, or for the thread's next
// start. That refusal is not a failed start: no composer restore, no error
// row, no failure streak. Nor is a start that succeeded and left no session:
// the batch is still the queue's, unless the teardown that ended that session
// took it (the generation moved). A start a delete's claim refused waits for
// the delete's decision (lockFlushDispatch), and a thread a delete committed
// is sent nothing.
func (a *App) ensureSessionForFlushLocked(threadID string, items []triage.QueuedFlushItem, generation uint64) flushSession {
	if _, live := a.sessionManager().get(threadID); live || !flushBatchCarriesInput(items) {
		return flushSessionReady
	}
	fenced, err := a.flushStartFenced(threadID)
	if err == nil && fenced {
		a.requeueFlushBatch(threadID, items, generation)
		return flushSessionNone
	}
	if err == nil {
		err = a.startSession(a.lifeCtx(), threadID)
		switch {
		case err == nil:
			if _, live := a.sessionManager().get(threadID); live {
				return flushSessionReady
			}
			if a.isFlushDispatchGenerationCurrent(threadID, generation) {
				a.requeueFlushBatch(threadID, items, generation)
			}
			return flushSessionNone
		case errors.Is(err, store.ErrThreadDeleteClaimed):
			return flushSessionClaimed
		case errors.Is(err, store.ErrThreadDeleting):
			return flushSessionNone
		}
	}
	if errors.Is(err, ErrShuttingDown) || a.shuttingDown.Load() || a.flushDispatch.restoreAborted.Load() || a.lifeCtx().Err() != nil {
		// The durable rows stay for the next boot's restore.
		return flushSessionNone
	}
	log.Printf("flush dispatch: thread=%s items=[%s]: start session: %v", threadID, flushGroupIDs(items), err)
	restored := make([]triage.UnconfirmedFlushItem, 0, len(items))
	for _, item := range items {
		restored = append(restored, unconfirmedFromQueued(item))
	}
	// The batch leaves the worker before the composer gets it, as a session
	// death drains the worker before its restore, so no read finds the
	// message queued and in the composer at once.
	a.noteFlushDispatchGroupSettled(threadID, items)
	a.finishFlushGroup(threadID, generation, items)
	// What the app wrote among them never enters the composer
	// (agentPartsNotTakenIn): an answer, a reminder or a completion goes back
	// to its owner, a wake's row records it was not delivered, and the
	// person's text alone is restored. Nobody may be watching a start an
	// app message asked for, so the thread's failure streak raises the
	// once-per-run notification as a notice's failed start does.
	if slices.ContainsFunc(restored, func(item triage.UnconfirmedFlushItem) bool {
		return slices.ContainsFunc(unconfirmedMembersOf(item).ids, appWrittenSendID)
	}) {
		a.noteAgentNoticeStartFailed(threadID)
	}
	if _, aborted := a.restoreFlushItemsToDraftLockedCtx(a.flushDispatchCancelContext(), threadID, restored, queueRestoredReasonSessionStartFailed); aborted {
		return flushSessionNone
	}
	a.emitErrorToThread(threadID, "Queued messages could not be sent and are back in the composer: "+err.Error())
	a.emitQueueStateChanged(threadID)
	return flushSessionNone
}

// flushBatchCarriesInput reports whether any item has input to send. An item
// whose payload does not decode counts, so its dispatch reports the error.
func flushBatchCarriesInput(items []triage.QueuedFlushItem) bool {
	for _, item := range items {
		var payload flushQueuePayload
		if len(item.Payload) > 0 && json.Unmarshal(item.Payload, &payload) != nil {
			return true
		}
		if validateUserMessageInput(item.Message, payload.AttachmentIDs, payload.RevisionSourceCommentIDs, payload.RevisionSourceDiffCommentIDs) == nil {
			return true
		}
	}
	return false
}

// flushStartFenced reports whether the dispatcher may not start the thread's
// session: a Stop is bringing it to rest (threadRestFence), it is
// archived, or it lives under an assistant while assistants are off. A
// delete's claim or commit is the start's own refusal
// (ensureSessionForFlushLocked), read first: a paused thread a delete
// claimed waits for the decision, and a refused delete leaves it fenced.
// An error names the read.
func (a *App) flushStartFenced(threadID string) (bool, error) {
	if a.resting.holds(threadID) {
		return true, nil
	}
	if paused, err := a.pausedAssistantThread(threadID); err != nil || paused {
		return paused, err
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return false, fmt.Errorf("read the thread: %w", err)
	}
	return thread.Archived, nil
}

// requeueFlushBatch puts a batch the dispatcher sent none of back on the
// triage queue, less what was withdrawn meanwhile (requeueWantedFlushItems),
// ahead of anything queued since, without flushing it: the thread's next
// start or turn boundary sends it. Requeued before the worker stops vouching
// for it, so no snapshot misses it.
func (a *App) requeueFlushBatch(threadID string, items []triage.QueuedFlushItem, generation uint64) {
	a.requeueWantedFlushItems(threadID, items)
	a.noteFlushDispatchGroupSettled(threadID, items)
	a.finishFlushGroup(threadID, generation, items)
	a.emitQueueStateChanged(threadID)
}

// Publish the handoff in the same critical section as queue snapshots.
// Otherwise an older queue snapshot can arrive after queue_flushed and be
// mistaken for a failed dispatch that returned the message to the queue.
func (a *App) publishFlushDispatch(threadID string, group []triage.QueuedFlushItem, items []QueueFlushedItem) {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	for _, item := range group {
		a.noteFlushDispatchItemSettledLocked(threadID, item.ID)
	}
	a.ensureFlushDispatchMapsLocked()
	a.flushDispatch.flushUnsettled[threadID] = struct{}{}
	// The items just left dispatching, which marks the answer dirty only
	// when it found them there. The frame owed for this flush needs a
	// publish either way.
	a.markSendsPendingDirty(threadID)
	a.emit(providerQueueFlushedChannel.With(QueueFlushedEvent{ThreadID: threadID, Items: items}))
}

// settleFlushGroup retires eager or empty members and runs injector
// bookkeeping. Deferred writes keep their recovery rows until echo. Record
// each retirement so teardown can distinguish it from a withdrawal.
func (a *App) settleFlushGroup(threadID string, group []triage.QueuedFlushItem, session string) {
	ids := make([]string, 0, len(group))
	for _, item := range group {
		ids = append(ids, item.ID)
	}
	retired, err := a.store.DeleteDispatchedFlushQueueItems(ids)
	if err != nil {
		log.Printf("flush queue: delete durable rows [%s] of %s: %v", strings.Join(ids, " "), threadID, err)
	}
	for _, item := range group {
		if session != "" && retired[item.ID] {
			a.triageRouter().NoteFlushRowRetired(threadID, item.ID)
		}
		item.Settlement.Settle(session)
	}
}

func flushGroupIDs(group []triage.QueuedFlushItem) string {
	ids := make([]string, 0, len(group))
	for _, item := range group {
		ids = append(ids, item.ID)
	}
	return strings.Join(ids, " ")
}

// kickMovedFlush sends again a batch requeued a second time because its
// session must move: the session's move waited for work in flight. That
// work's end is a turn boundary that drains the queue, unless it ended
// before the batch was back, so a thread already quiet now is flushed here.
// The check follows the requeue, so a boundary either finds the batch or
// came first and leaves the thread quiet for this check.
func (a *App) kickMovedFlush(threadID string) {
	live, ok := a.sessionManager().get(threadID)
	if !ok {
		return
	}
	quiet, err := a.threadQuietForSessionMove(threadID, live)
	if err != nil {
		log.Printf("flush dispatch: thread=%s: a batch waiting for its session to move: %v", threadID, err)
		return
	}
	if quiet {
		a.triageRouter().FlushQueuedItems(threadID)
	}
}

var errFlushRequestCancelled = errors.New("request cancelled before fresh prompt")

// errFlushSessionMustMove is a flush whose turn ended before the steer and
// whose session must move for the thread's access
// (sessionMustMoveForAccess): the fresh prompt waits for the move.
var errFlushSessionMustMove = errors.New("the running turn ended and the session must move for the thread's access before a fresh prompt")

// dispatchFlushGroup dispatches one group as a single provider message. On
// error the returned requeue value is the group to re-register in order:
// copies of the input whose StaleUserItemID tracks the
// durable state left behind; unchanged until the stale-row cleanup runs,
// cleared once cleanup succeeds, and, on the FIRST member only, pointing at
// the fresh quiet row once an eager persist lands (the group persists one row,
// so one member owns the obligation to clean it up before persisting again).
// On success requeue is nil, and the string is the token of the session the
// group was written to.
//
// A requeue whose fresh quiet row was never written to the provider (every
// error return that hands the group back: the write was refused, as a
// claude-tui session refuses one while a person holds its terminal, or
// failed outright) marks that row confirmedUnrun. A later turn, such as one
// the person starts from that terminal, then never makes the row history
// (store.ErrUserRowIsHistory), so the retry sends the message instead of
// settling it as delivered.
func (a *App) dispatchFlushGroup(threadID string, group []triage.QueuedFlushItem, doneSettle *func()) (flushed []QueueFlushedItem, emitted bool, requeueOut []triage.QueuedFlushItem, written string, err error) {
	// unrunRow is the quiet row this dispatch persisted, from its persist
	// until the provider write.
	var unrunRow string
	defer func() {
		if err == nil || unrunRow == "" || len(requeueOut) == 0 || requeueOut[0].StaleUserItemID != unrunRow {
			return
		}
		if markErr := a.markUserRowConfirmedUnrun(threadID, unrunRow); markErr != nil {
			err = errors.Join(err, markErr)
		}
	}()
	requeue := slices.Clone(group)
	if a.shuttingDown.Load() {
		return nil, false, requeue, "", ErrShuttingDown
	}

	// Resolve EVERY member before anything durable or provider-visible
	// happens. A joined group is one message: a failure on its third member
	// must leave all three requeueable with nothing on the wire.
	members := make([]flushMember, 0, len(group))
	// memberOf maps a group index to its member, or -1 for an empty item.
	memberOf := make([]int, len(group))
	var staleRows []string
	for i, item := range group {
		memberOf[i] = -1
		var payload flushQueuePayload
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &payload); err != nil {
				return nil, false, requeue, "", fmt.Errorf("decode payload: %w", err)
			}
		}
		if item.NoRow && item.StaleUserItemID != "" && payload.SendID == "" {
			// A rowless retry promoted to a durable flush_queue_items row gets
			// a real non-empty SendID so the promoted queue row and any fresh
			// quiet user_text row share the same SendID for boot deduplication
			// and settleFlushGroup retires the queue row normally.
			payload.SendID = uuid.NewString()
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, false, requeue, "", fmt.Errorf("encode promoted send id payload: %w", err)
			}
			requeue[i].Payload = encoded
			item.Payload = encoded
		}
		if item.StaleUserItemID != "" {
			staleRows = append(staleRows, item.StaleUserItemID)
		}
		if err := validateUserMessageInput(item.Message, payload.AttachmentIDs, payload.RevisionSourceCommentIDs, payload.RevisionSourceDiffCommentIDs); err != nil {
			// An empty member carries no input to send. It drops out of the
			// join and settles with the group; its stale row is still cleaned
			// up below with everyone else's.
			continue
		}
		resolved, err := a.resolveUserMessageEnvelope(threadID, item.Message, userMessageInputs{
			attachmentIDs:                payload.AttachmentIDs,
			sourceProposedPlan:           payload.SourceProposedPlan,
			revisionSourceProposedPlan:   payload.RevisionSourceProposedPlan,
			revisionSourceCommentIDs:     payload.RevisionSourceCommentIDs,
			revisionSourceDiffReview:     payload.RevisionSourceDiffReview,
			revisionSourceDiffCommentIDs: payload.RevisionSourceDiffCommentIDs,
			// Resolve composer commands HERE, at dispatch, not at enqueue: the
			// block names the runs live when the message reaches the provider.
			// App-injected wake prose keeps this false so a leading slash reaches
			// the model rather than Claude's local router.
			expandComposerCommands: payload.ExpandComposerCommands,
			// The send id moves from the durable queue row onto the row this
			// dispatch persists, so the message keeps one idempotency record for
			// its whole life (app_send_idempotency.go). A joined row carries
			// every member's id; joinFlushMeta owns that union.
			sendID: payload.SendID,
			// Attribution travels with the message, so a wake or a request
			// send that waited on the queue lands with the same chip it
			// would have had if the thread had been idle.
			origin:       payload.Origin,
			originThread: payload.OriginThread,
			originWake:   payload.OriginWake,
			joinedParts:  payload.JoinedParts,
			// The review drafts a previous dispatch's stale row still
			// holds are this message's; the cleanup below returns them
			// before the claim takes them again.
			heldBy: staleRowsOf(item),
			// A message rebuilt from its row renders its review comments
			// already; it claims them again without rendering them.
			textBeforeReviewComments: payload.TextBeforeReviewComments,
			renderedReviewComments:   payload.RenderedReviewComments,
		})
		if err != nil {
			return nil, false, requeue, "", err
		}
		memberOf[i] = len(members)
		members = append(members, flushMember{item: item, payload: payload, resolved: resolved})
	}
	if len(members) == 0 {
		if err := a.cleanupStaleFlushRows(threadID, staleRows); err != nil {
			return nil, false, requeue, "", err
		}
		return nil, false, requeue, "", errEmptyUserMessage
	}

	a.ensureTriageRouter()

	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return nil, false, requeue, "", fmt.Errorf("load thread: %w", err)
	}
	if err := a.moveSessionForAccessLocked(thread); err != nil {
		return nil, false, requeue, "", err
	}
	var demandModels []string
	for _, member := range members {
		demandModels = append(demandModels, member.payload.DemandModels...)
	}
	sess, unlockAccount, err := a.lockProviderAccountForSendLocked(thread, demandModels...)
	if err != nil {
		return nil, false, requeue, "", err
	}
	defer unlockAccount()

	// Placement through registration runs under the turn allocation lock,
	// so a turn the provider starts on its own can neither take the index
	// chosen here nor miss the registered send (LockTurnAllocation).
	unlockAllocation := a.triageRouter().LockTurnAllocation(threadID)
	allocationHeld := true
	releaseAllocation := func() {
		if allocationHeld {
			allocationHeld = false
			unlockAllocation()
		}
	}
	defer releaseAllocation()
	placement, err := a.resolveUserMessagePlacement(thread, messageFlush)
	if err != nil {
		return nil, false, requeue, "", fmt.Errorf("resolve placement: %w", err)
	}
	responseTurnIndex := placement.responseTurn
	persistTurnIndex := placement.displayTurn
	eagerPersist := placement.persistence == messagePersistQuiet
	allWakes := flushGroupIsAgentWakes(members)
	a.noteAgentWakeDispatch(threadID, allWakes, !placement.joinsActiveTurn)

	// Mint the queued message's wire id for Claude-family sessions, like
	// app_send.go does for direct sends: Claude honors a client-supplied
	// top-level uuid on QUEUED stdin messages too and echoes it verbatim
	// at turn pickup (verified on 2.1.202; claude-wire.md §Outbound user
	// message), and claudetui.Send uses a supplied
	// UserMessageUUID for its reconstructed echo. Registering the pending
	// send with this id makes the echo match identity-keyed, closing the
	// injected-envelope-during-queue-wait mispair (the entry waits in the
	// FIFO for the WHOLE remaining turn). The row meta is deliberately NOT
	// pre-stamped: the echo-time merge must produce a meta change so
	// attachProviderItemIDToUserRow emits the upsert that clears Zone 2.
	// ONE uuid per group: a joined message is one envelope, so a second
	// uuid would name a row the transcript never gets.
	//
	// Codex assigns its own item ids, so it names the message the other way
	// round: AO passes the row id as `clientUserMessageId` on `turn/steer`
	// (and on the fresh-turn fallback below), and the dispatched
	// `userMessage` echoes it back as `clientId`. Both halves (the stamp on
	// the wire and the ByClientID registration) are one decision: an entry
	// registered by client id is invisible to an id-less echo, so a codex
	// send that stamps but registers FIFO (or the reverse) pops the wrong
	// pending entry.
	var sendUUID string
	if sess.Codex == nil {
		sendUUID = uuid.NewString()
	}

	if len(staleRows) > 0 {
		// A previous dispatch of this message left a quiet row whose
		// session-death cleanup failed (see QueuedFlushItem doc). Retry
		// it here (AFTER every failure-prone resolution step above, so
		// an envelope/thread/session/placement error aborts the group
		// while the stale row (the message's only durable copy) is
		// still intact for the next retry) and
		// BEFORE nextFlushUserItemID, which allocates against the
		// turn's persisted rows. On cleanup failure, abort the group:
		// persisting a fresh row over the stale one would show the
		// message twice. The remaining loss windows
		// (allocation, persist, send) are the same ones a first
		// dispatch of any message already has.
		//
		// A message whose text renders its review comments claims again
		// the ones its stale row returns, which hold the bodies it renders.
		// Its requeue copy carries them from here on: once the row is gone,
		// nothing else records them.
		for i := range requeue {
			if requeue[i].StaleUserItemID == "" {
				continue
			}
			// If this retry has no durable flush_queue_items row (e.g. a
			// cancelled direct send requeued after a refused draft write),
			// atomically retire StaleUserItemID and insert the replacement
			// flush_queue_items row in one SQLite transaction (for BOTH
			// deferred and eagerPersist dispatches) so neither a failed eager
			// quiet-row insert nor a pre-write shutdown can leave zero durable
			// copies (and settleFlushGroup retires the queue row on delivery).
			var (
				returned             []store.DiffReviewReturnedComments
				err                  error
				persistedReplacement bool
			)
			if requeue[i].NoRow {
				returned, err = a.promoteStaleFlushRowToQueue(threadID, requeue[i], requeue[i].StaleUserItemID)
				if err != nil {
					return nil, false, requeue, "", fmt.Errorf("promote stale flush row %s: %w", requeue[i].StaleUserItemID, err)
				}
				persistedReplacement = true
			} else {
				returned, err = a.cleanupStaleFlushRow(threadID, requeue[i].StaleUserItemID)
				if err != nil {
					return nil, false, requeue, "", fmt.Errorf("cleanup stale flush row %s: %w", requeue[i].StaleUserItemID, err)
				}
			}
			requeue[i].StaleUserItemID = ""
			m := memberOf[i]
			if persistedReplacement {
				requeue[i].NoRow = false
				if m >= 0 {
					members[m].item.NoRow = false
				}
			}
			if m < 0 || !addReturnedReviewComments(&members[m].payload, returned) {
				continue
			}
			encoded, err := json.Marshal(members[m].payload)
			if err != nil {
				return nil, false, requeue, "", fmt.Errorf("encode payload: %w", err)
			}
			requeue[i].Payload = encoded
			if persistedReplacement {
				// Update the existing replacement queue row in place so no
				// failure leaves zero durable rows.
				if err := a.store.UpdateFlushQueueItemPayload(threadID, requeue[i].ID, requeue[i].Payload); err != nil {
					return nil, false, requeue, "", fmt.Errorf("update durable copy payload %s: %w", requeue[i].ID, err)
				}
			}
			members[m].resolved.reviewDeliveries, err = a.renderedReviewDeliveries(threadID, members[m].payload.RenderedReviewComments)
			if err != nil {
				return nil, false, requeue, "", err
			}
		}
	}

	joined, err := joinFlushMembers(members)
	if err != nil {
		return nil, false, requeue, "", fmt.Errorf("join queued messages: %w", err)
	}
	if err := a.openSessionTurn(thread, placement, &joined); err != nil {
		return nil, false, requeue, "", err
	}

	flushItemID, err := a.userMessageItemID(threadID, joined.sendID, persistTurnIndex, messageFlush)
	if err != nil {
		return nil, false, requeue, "", fmt.Errorf("allocate item id: %w", err)
	}
	now := time.Now().UnixMilli()
	userItem := store.Item{
		ID:        flushItemID,
		ThreadID:  threadID,
		TurnIndex: persistTurnIndex,
		Kind:      "user_text",
		Role:      "user",
		Status:    "completed",
		Summary:   joined.content,
		Meta:      joined.meta,
		CreatedAt: now,
		UpdatedAt: now,
	}

	// One acknowledgement per queued message the user is watching, all naming
	// the one row they became: markItemsFlushed drops each queue id from
	// Zone 1 and de-duplicates the additions by userItemId, so the overlay
	// shows the joined message once and its echo clears it once.
	joinedMeta, err := usermessage.FromItem(userItem)
	if err != nil {
		return nil, false, requeue, "", err
	}
	agentMessage := agentmeta.IsAgentMessage(joinedMeta.Agent())
	flushedItems := make([]QueueFlushedItem, 0, len(members))
	for _, member := range members {
		flushedItems = append(flushedItems, QueueFlushedItem{
			QueueItemID:  member.item.ID,
			UserItemID:   userItem.ID,
			Message:      joined.content,
			SendID:       member.payload.SendID,
			AgentMessage: agentMessage,
		})
	}

	// The identity this dispatch will be recognised by: wire stamp and
	// registry expectation derived together (providerSendIdentity), so
	// the two cannot drift.
	clientUserMessageID, sendExpect := providerSendIdentity(sess, userItem.ID, userItem.Meta, sendUUID)
	sendExpect.JoinedParts = joined.parts
	sendExpect.QueueMembers = flushQueueMembers(members)
	// What this message puts on the wire, block by block. Headless Claude can
	// acknowledge a queued message whose content is this message CONCATENATED
	// onto earlier ones the CLI merged with it at a turn boundary, and the
	// flattened echo text cannot be told from one longer message. Registering
	// the outbound block fingerprints is what lets triage recognise that and
	// fold AO's rows to match (claude_merge_fold.go). Derived from the real
	// block builder, so the expectation is the bytes Send writes.
	if sess.Claude != nil {
		digest, digestErr := claude.UserMessageBlockDigest(joined.providerContent, joined.attachments, joined.guardSlashCommand)
		if digestErr != nil {
			return nil, false, requeue, "", fmt.Errorf("fingerprint queued message content: %w", digestErr)
		}
		sendExpect.ContentBlockDigest = digest
	}

	// The group's queue identity for the pending-send entry is its first
	// member's: one entry per outbound message. Each member keeps its own
	// (PendingSendExpectation.QueueMembers), which a recovery decides by.
	leadQueueItemID := members[0].item.ID
	leadEnqueuedAt := members[0].item.EnqueuedAt

	// The review drafts each member carries are claimed for the row's turn
	// before anything reaches the provider, so two threads dispatching the
	// same drafts cannot both deliver them (claimDiffReviewDelivery). Every
	// path below that requeues the group hands them back (unclaim). The
	// claims settle when the provider confirms the message, not when its
	// quiet row lands, and a session death that takes the message back
	// returns them with it (cleanupStaleFlushRow).
	var claims diffReviewClaims
	for _, member := range members {
		claim, claimErr := a.claimDiffReviewDelivery(threadID, persistTurnIndex, userItem.ID, member.resolved, true)
		if claimErr != nil {
			return nil, false, requeue, "", errors.Join(claimErr, claims.release(a))
		}
		claims = append(claims, claim...)
	}
	unclaim := func(err error) error { return errors.Join(err, claims.release(a)) }

	if eagerPersist {
		// Emit queue_flushed so the frontend creates the Zone 2 entry
		// (queued marker above the composer). Persist the row quietly
		// (no provider:item_event) so the item reserves its timeline
		// position in SQLite but stays as a queued marker in the UI
		// until the provider echo confirms it entered context.
		if persistErr := a.triageRouter().PersistAndRegisterPendingQuietFlushSendWithExpectation(
			threadID, leadQueueItemID, userItem, responseTurnIndex, leadEnqueuedAt, sendExpect); persistErr != nil {
			return nil, false, requeue, "", unclaim(fmt.Errorf("eager persist flush: %w", persistErr))
		}
		a.publishFlushDispatch(threadID, group, flushedItems)
		// One row, one cleanup obligation: the first member owns it.
		requeue[0].StaleUserItemID = userItem.ID
		unrunRow = userItem.ID

	} else {
		// Keep the original members until the echo transaction can replace
		// them with the user row. Register only after the binding commits.
		ids := rowIDs(requeue)
		if markErr := a.store.SetFlushDispatch(threadID, ids, userItem.ID); markErr != nil {
			return nil, false, requeue, "", unclaim(markErr)
		}
		defer func() {
			if err != nil {
				if resetErr := a.store.SetFlushDispatch(threadID, ids, ""); resetErr != nil {
					err = errors.Join(err, resetErr)
				}
			}
		}()
		a.triageRouter().RegisterPendingFlushSendWithExpectation(threadID, leadQueueItemID, userItem, leadEnqueuedAt, sendExpect)
	}
	releaseAllocation()

	sendOpts := provider.SendOptions{
		InteractionMode: provider.NormalizeInteractionMode(thread.Mode),
		Attachments:     joined.attachments,
		UserMessageUUID: sendUUID,
		// Codex's half of the same identity (empty for every other provider):
		// stamped on both `turn/steer` and the fresh-turn fallback, and echoed
		// back on the `userMessage` item's `clientId`.
		ClientUserMessageID: clientUserMessageID,
		// Agent Overflow's own expanded command must bypass Claude's local
		// router. Every other leading `/name` keeps Claude's native command
		// semantics, independent of discovery timing.
		GuardClaudeSlashCommand: joined.guardSlashCommand,
	}

	// Reserve the independent post-send settlement gate BEFORE writing to the
	// provider: if Shutdown Step 9 has already closed it, abort pre-write;
	// otherwise hold it across provider acceptance through durable queue row
	// retirement (settleFlushGroup) so store.Close() never races settlement.
	if doneSettle != nil {
		release, ok := a.beginPostSendSettlement()
		if !ok {
			a.triageRouter().ClearPendingSendForFailure(threadID, userItem.ID)
			return nil, eagerPersist, requeue, "", unclaim(ErrShuttingDown)
		}
		*doneSettle = release
	}

	// Requests the message carries name this session before it can report
	// anything about them (receiptGate).
	a.noteRequestsWriting(threadID, sess.Token, usermessage.MemberSendIDs(joinedMeta))
	dispatchErr := a.dispatchFlushToProvider(threadID, sess, joined.providerContent, sendOpts)
	if dispatchErr != nil {
		if steerWriteUnconfirmed(dispatchErr) {
			log.Printf("flush dispatch: thread=%s items=[%s]: steer ACK wait ended after write (%v); leaving pending confirmation for provider echo", threadID, flushGroupIDs(group), dispatchErr)
			a.applyJoinedPlanAcceptance(threadID, userItem, members, claims)
			return flushedItems, eagerPersist, nil, sess.Token, nil
		}
		// A turn IS running and simply cannot take input: Codex is running a
		// review or a compaction (codex.ErrTurnNotSteerable). Nothing is sent:
		// re-dispatching as a fresh `turn/start` would interleave the user's
		// message with the running review, and `thread/queue/add` is not an
		// option AO has any more. The item goes back on AO's own flush queue,
		// where the next boundary drain (maybeFlushQueueAtBoundary, which the
		// review's own turn completion raises) retries it. Deliberately NOT
		// routed through persistFlushDispatchError: "the queue is waiting for
		// the review to finish" is the queue working, not a failure to show
		// the user an error row for.
		if sess.Codex != nil && codex.IsTurnNotSteerable(dispatchErr) {
			a.triageRouter().ClearPendingSendForFailure(threadID, userItem.ID)
			log.Printf("flush dispatch: thread=%s items=[%s]: the active codex turn cannot take input (%v); leaving the message queued for the next turn boundary",
				threadID, flushGroupIDs(group), dispatchErr)
			return nil, eagerPersist, requeue, "", unclaim(dispatchErr)
		}
		isNoActiveTurn := (sess.Codex != nil && codex.IsNoActiveTurnRace(dispatchErr)) ||
			(sess.ACP != nil && errors.Is(dispatchErr, acp.ErrNoActiveTurn))
		if isNoActiveTurn {
			a.triageRouter().ClearPendingSendForFailure(threadID, userItem.ID)
			// Codex and ACP steer one message at a time. A fresh start
			// after refusal is another write, even on the same session.
			cancelled, checkErr := a.cancelledFlushRequest(threadID, joined.sendID, joinedMeta.JoinedSendIDs)
			if checkErr != nil {
				return nil, eagerPersist, requeue, "", unclaim(checkErr)
			}
			if cancelled {
				return nil, eagerPersist, requeue, "", unclaim(errFlushRequestCancelled)
			}
			// A fresh prompt runs with the thread's access. A session kept
			// for the turn that just ended in a mode the thread left must
			// move first, which the group's next attempt does
			// (moveSessionForAccessLocked, dispatchFlushWithGeneration).
			if sessionMustMoveForAccess(sess.Provider, sess.LaunchOptions.RuntimeMode, provider.NormalizeRuntimeMode(thread.RuntimeMode)) {
				return nil, eagerPersist, requeue, "", unclaim(errFlushSessionMustMove)
			}
			fallback, allocErr := a.resolveUserMessagePlacement(thread, messageFlushFallback)
			if allocErr != nil {
				return nil, eagerPersist, requeue, "", unclaim(allocErr)
			}
			responseTurnIndex = fallback.responseTurn
			// The message was to join a turn and now opens one, which may
			// be the turn that opens the session.
			if placement.joinsActiveTurn {
				if err := a.openSessionTurn(thread, fallback, &joined); err != nil {
					a.persistFlushDispatchError(threadID, responseTurnIndex, err)
					return nil, eagerPersist, requeue, "", unclaim(err)
				}
				userItem.Meta = joined.meta
			}
			a.noteAgentWakeDispatch(threadID, allWakes, true)
			freshFlushItemID, allocErr := a.userMessageItemID(threadID, joined.sendID, responseTurnIndex, messageFlushFallback)
			if allocErr != nil {
				a.persistFlushDispatchError(threadID, responseTurnIndex, allocErr)
				return nil, eagerPersist, requeue, "", unclaim(allocErr)
			}
			if freshFlushItemID != userItem.ID {
				if markErr := a.store.SetFlushDispatch(threadID, rowIDs(requeue), freshFlushItemID); markErr != nil {
					return nil, eagerPersist, requeue, "", unclaim(markErr)
				}
			}
			userItem.ID = freshFlushItemID
			userItem.TurnIndex = responseTurnIndex
			userItem.CreatedAt = time.Now().UnixMilli()
			userItem.UpdatedAt = userItem.CreatedAt
			// The claims follow the row before it can land, so its insert
			// settles them.
			if retargetErr := claims.retarget(a, userItem.TurnIndex, userItem.ID); retargetErr != nil {
				a.persistFlushDispatchError(threadID, responseTurnIndex, retargetErr)
				return nil, eagerPersist, requeue, "", unclaim(retargetErr)
			}
			// Legacy callers may get a new row id. Derive both
			// wire stamp and expectation together; identified client sends
			// preserve both across this placement-only fallback.
			var refreshExpect triage.PendingSendExpectation
			fallbackUUID := ""
			if sess.ACP != nil {
				fallbackUUID = sendUUID
				if fallbackUUID == "" {
					fallbackUUID = uuid.NewString()
				}
				sendOpts.UserMessageUUID = fallbackUUID
			}
			sendOpts.ClientUserMessageID, refreshExpect = providerSendIdentity(sess, userItem.ID, userItem.Meta, fallbackUUID)
			refreshExpect.JoinedParts = joined.parts
			refreshExpect.QueueMembers = sendExpect.QueueMembers
			// The message is now the fresh turn's input, which a Stop does
			// not discard, so the Stop does not send it again.
			a.triageRouter().RegisterPendingFlushTurnStartWithExpectation(
				threadID, leadQueueItemID, userItem, leadEnqueuedAt, refreshExpect)
			sess.Liveness.BumpActivity(time.Now())
			sendCtx, endSend := a.beginThreadSend(threadID)
			var sendErr error
			if sess.Codex != nil {
				sendErr = sess.Codex.Send(sendCtx, joined.providerContent, sendOpts)
			} else if sess.ACP != nil {
				sendErr = sess.ACP.Send(sendCtx, joined.providerContent, sendOpts)
			}
			endSend()
			if sendErr != nil {
				if startWriteUnconfirmed(sendErr) {
					// Same ambiguity as the steer timeout above: the
					// turn/start was written and the echo may already be
					// coming. A requeue would double-send: leave the
					// pending entry for the echo.
					log.Printf("flush dispatch: thread=%s items=[%s]: start ACK wait ended after write (%v); leaving pending confirmation for provider echo", threadID, flushGroupIDs(group), sendErr)
					a.applyJoinedPlanAcceptance(threadID, userItem, members, claims)
					return retargetFlushedItems(flushedItems, userItem.ID), eagerPersist, nil, sess.Token, nil
				}
				a.triageRouter().ClearPendingSendForFailure(threadID, userItem.ID)
				if !errors.Is(sendErr, ErrShuttingDown) && !a.shuttingDown.Load() && a.lifeCtx().Err() == nil {
					a.persistFlushDispatchError(threadID, responseTurnIndex, sendErr)
				}
				return nil, eagerPersist, requeue, "", unclaim(sendErr)
			}
			if sess.ACP != nil {
				a.syncSessionLaunchInteractionMode(threadID, sess.Token, sendOpts.InteractionMode)
			}
			a.applyJoinedPlanAcceptance(threadID, userItem, members, claims)
			return retargetFlushedItems(flushedItems, userItem.ID), eagerPersist, nil, sess.Token, nil
		}
		a.triageRouter().ClearPendingSendForFailure(threadID, userItem.ID)
		if !errors.Is(dispatchErr, ErrShuttingDown) && !a.shuttingDown.Load() && a.lifeCtx().Err() == nil {
			a.persistFlushDispatchError(threadID, persistTurnIndex, dispatchErr)
		}
		return nil, eagerPersist, requeue, "", unclaim(dispatchErr)
	}
	if sess.ACP != nil {
		a.syncSessionLaunchInteractionMode(threadID, sess.Token, sendOpts.InteractionMode)
	}
	a.applyJoinedPlanAcceptance(threadID, userItem, members, claims)
	return flushedItems, eagerPersist, nil, sess.Token, nil
}

// flushQueueMembers names the queued messages a group's send carries: each
// member's queue row, its send id, and whether it had none.
func flushQueueMembers(members []flushMember) []triage.FlushQueueMember {
	out := make([]triage.FlushQueueMember, 0, len(members))
	for _, member := range members {
		out = append(out, triage.FlushQueueMember{QueueItemID: member.item.ID, SendID: member.payload.SendID, NoRow: member.item.NoRow})
	}
	return out
}

// applyJoinedPlanAcceptance marks each member's plan / comment bookkeeping
// against the single row the group became. The refs are per-message even when
// the message is joined, so the marking loop is too; the joined row's meta
// carries only the refs it renders (joinFlushMeta). The members' review
// drafts were claimed for that row before dispatch.
func (a *App) applyJoinedPlanAcceptance(threadID string, userItem store.Item, members []flushMember, claims diffReviewClaims) {
	for _, member := range members {
		a.applyProposedPlanAcceptance(threadID, userItem, member.resolved)
	}
	claims.announce(a)
}

// retargetFlushedItems re-points a group's acknowledgements at the row id a
// placement-only fallback re-allocated.
func retargetFlushedItems(items []QueueFlushedItem, userItemID string) []QueueFlushedItem {
	for i := range items {
		items[i].UserItemID = userItemID
	}
	return items
}

// cleanupStaleFlushRows retries the session-death cleanup for every quiet row
// a previous dispatch of this group left behind. Each delete is idempotent, so
// a group whose members were dispatched separately before being joined cleans
// up all of their rows.
func (a *App) cleanupStaleFlushRows(threadID string, userItemIDs []string) error {
	for _, id := range userItemIDs {
		if _, err := a.cleanupStaleFlushRow(threadID, id); err != nil {
			return fmt.Errorf("cleanup stale flush row %s: %w", id, err)
		}
	}
	return nil
}

// dispatchFlushToProvider routes the actual provider call based on
// session type. A Codex drain STEERS (mid-turn pending_input); the caller
// handles the no-active-turn fallback after it can re-register the pending
// marker at the correct fresh-turn position, and the not-steerable refusal by
// leaving the message queued. It never writes to the app-server's own
// `thread/queue/*`: that queue dispatches on ITS clock, which means AO's
// queue and the provider's would both own the same message. Claude needs no
// second call: sess.Send writes the user envelope to stdin, which IS the
// steer; the CLI's queue processor drains it into the running turn at
// the next API iteration (query.ts:1547) whenever that turn still has
// tool iterations left, and otherwise runs it as the next turn. The
// message is never dropped in either case. See app_steer.go's doc for
// the verified behaviour and claude-wire.md §command_lifecycle for the
// per-message ack that reports which path it took.
//
// Two distinct race shapes both trigger the fallback:
//
//  1. **Local-side race**: codex.Session's local activeTurnID is
//     empty when Steer enters. Returns the typed sentinel
//     codex.ErrNoActiveTurn: caught by errors.Is.
//  2. **Wire-side race**: the local activeTurnID was non-empty (so
//     Steer dispatched), but the upstream app-server had already
//     ended the turn. The wire reply carries the upstream's
//     "NoActiveTurn" error string, wrapped as a generic
//     transport error. We substring-match because the codex
//     package surfaces wire errors as `fmt.Errorf("codex: %s: %s
//     (code %d)", ...)` rather than a typed wrapper. Upstream's
//     error string is stable per codex-rs/core/src/session/mod.rs.
func (a *App) dispatchFlushToProvider(threadID string, sess session, content string, opts provider.SendOptions) error {
	// Every branch below writes to provider stdin, so stamp activity
	// once up front. Matches the pre-Send bump in sendToProvider so the
	// idle reaper can't reap a session in the middle of a flush dispatch.
	sess.Liveness.BumpActivity(time.Now())
	sendCtx, endSend := a.beginThreadSend(threadID)
	defer endSend()
	if sess.Codex != nil {
		return sess.Codex.Steer(sendCtx, content, opts)
	}
	if hook := a.flushSteerForTest; hook != nil {
		hook(threadID)
	}
	if sess.ACP != nil {
		return sess.ACP.Steer(sendCtx, content, opts)
	}
	providerSess := sess.ProviderSession()
	if providerSess == nil {
		return fmt.Errorf("session has no provider")
	}
	return providerSess.Send(sendCtx, content, opts)
}

// persistFlushDispatchError persists a system `error` row sibling to
// the failed user_text.
func (a *App) persistFlushDispatchError(threadID string, turnIndex int, dispatchErr error) {
	summary := fmt.Sprintf("Failed to deliver queued message: %v", dispatchErr)
	if err := a.triageRouter().PersistTurnError(threadID, turnIndex, summary); err != nil {
		log.Printf("flush dispatch: persist error row: %v", err)
	}
}

// RegisterQueueItem appends a user message to the thread's pending-send
// queue. The composer keeps this item above the chat box immediately; if a
// provider session is live, the backend dispatches it as soon as possible and
// keeps it pending there until the provider-visible user-message echo creates
// the chat-history row.
//
// The wire-shape options carry attachment IDs and plan refs but NOT
// resolved attachments / plans — the dispatcher re-resolves at provider-write
// time so attachment validation reflects current store state. Validation
// establishes resource bounds (queue length,
// message size, attachment count) AND shape preconditions (existing
// thread, plan-ref shape).
//
// Returns the resolved QueuedItem with the assigned id and
// EnqueuedAt timestamp so the frontend can mirror the same row
// without an extra round-trip, and the thread's sends-pending answer
// once the message is queued, stamped with the provider:sends_pending
// sequence it reflects: the reply can arrive ahead of earlier frames. Emits
// `provider:queue_state_changed` for any other client (remote
// `--connect` peers, additional webviews) that may be observing the
// same thread.
//
// A queued message runs in the thread's runtime mode, so an override is
// refused rather than judged and dropped: a mode change is
// UpdateThreadRuntimeMode, or a send that carries it.
//
//ao:scope threads:operate
func (a *App) RegisterQueueItem(ctx context.Context, threadID string, message string, opts SendMessageOptions) (RegisteredQueueItem, error) {
	if strings.TrimSpace(opts.RuntimeMode) != "" {
		return RegisteredQueueItem{}, errors.New("register queue item: a queued message runs in the thread's runtime mode; change the mode before queueing")
	}
	if err := a.requireAutonomyForThread(ctx, threadID, ""); err != nil {
		return RegisteredQueueItem{}, err
	}
	if err := refusePRDraftSource(opts); err != nil {
		return RegisteredQueueItem{}, err
	}
	unlockAdmission, err := a.lockClientSendAdmission(ctx, threadID, opts.SendID)
	if err != nil {
		return RegisteredQueueItem{}, err
	}
	defer unlockAdmission()

	// A user queueing a message has just consumed their composer draft, so the
	// bound entry point clears it, and nothing is waiting on the dispatch.
	item, err := a.registerQueueItem(threadID, message, opts, injectedQueueOptions{
		expandComposerCommands: true,
	})
	if err != nil {
		return RegisteredQueueItem{}, err
	}
	return RegisteredQueueItem{QueuedItem: item, SendsPending: a.publishSendsPending(threadID)}, nil
}

// injectedQueueOptions carries the two axes the wire does not, both of them
// only meaningful for the app-internal injectors (a workflow wake) whose text
// did not come from a person typing into the composer.
type injectedQueueOptions struct {
	// expandComposerCommands is true only for the public composer entry.
	// App-injected wake text is prose even when its first word starts with `/`.
	expandComposerCommands bool
	// preserveDraft keeps the thread's durable composer draft. Clearing it
	// would destroy text the user typed and has not sent: a silent data loss
	// the user could not have anticipated from a run finishing in the
	// background.
	preserveDraft bool
	// onDurable runs once the message has either been written to the provider
	// or restored into the durable composer after a session death. An
	// injector whose bookkeeping outlives the message must settle here rather
	// than at register time because the queues in between are process memory.
	// session is the token of the session the message was written to, empty
	// when it was restored instead.
	onDurable func(session string)
	// persist atomically transfers an injector’s delivery responsibility to the
	// ordinary durable queue. Nil uses the standard queue insert.
	persist func(store.FlushQueueItem) error
	// held queues the message without flushing it into a live session: the
	// thread's next turn boundary or session start sends it. A message given
	// back by a Stop or a session end sets it, so the giving back does not
	// start the turn the Stop ended or resend into a session that failed it.
	held bool
	// appWritten marks a message the app writes for the thread, as against
	// a person's: it is taken by a thread a delete claimed
	// (threadapp.LockDeliverable), which refuses a person's.
	appWritten bool
	// heldWhileArchived refuses the message with errThreadArchived when the
	// thread is archived, before persist runs, and with errThreadResting
	// while a Stop brings it to rest. queueAgentNotice sets it for every
	// notice but the person's own answers. A person's message is taken by an
	// archived thread they opened, and a workflow run's wake is the engine's
	// to settle (queueWorkflowWake).
	heldWhileArchived bool
	// noticeStarts marks a notice whose own caller starts the thread's
	// session when it has none (queueAgentNotice), so the queue write does
	// not hand it to the dispatcher, which would start one too.
	noticeStarts bool
	// allowDuringShutdown lets teardown put-backs of already-accepted messages
	// (requeueRequest, requeueAssistantMessage; always paired with held: true)
	// restore their durable queue row while postSendWG still keeps SQLite open.
	allowDuringShutdown bool
	// mutationsHeld reports that the caller already holds LockMutations(threadID)
	// on this exact thread (e.g., settleQueueForTeardownCtx settling same-thread
	// unread request requeues atomically under the same lock hold as the restore).
	mutationsHeld bool
	// origin and originThread attribute the queued message to the agent
	// thread that asked for it. They land on the payload so the dispatch
	// that persists the row later stamps the same attribution an immediate
	// send would have.
	origin       string
	originThread *agentmeta.OriginThread
	originWake   *agentmeta.OriginWake
	demandModels []string
}

// dropDurableFlushQueue deletes every durable queue row of a thread. Its
// callers are the WHOLESALE DROPS (a teardown whose triage cleanup discards
// the in-memory queue without restoring it, and the Codex rollback purge)
// where a surviving row would resurrect at the next boot the very messages
// the user's Stop or revert threw away.
//
// The answers, reminders and remote completions among them are kept and
// returned, and the caller gives them back to their owners
// (giveBackToOwners) once the rest of the queue, in memory and dispatch, is
// gone too.
func (a *App) dropDurableFlushQueue(threadID string) (held []ownedMessage) {
	held = a.noteAgentWakesDropped(threadID)
	keep := make([]string, 0, len(held))
	for _, m := range held {
		keep = append(keep, m.rowID)
	}
	if a.queueDropReadForTest != nil {
		a.queueDropReadForTest(threadID)
	}
	// An outside send's row goes with its notice (noteAgentSendsCleared).
	if err := a.store.DeleteFlushQueueItemsForThread(threadID, agentSendIDRoot, keep...); err != nil {
		log.Printf("flush queue: drop durable rows for thread %s: %v", threadID, err)
	}
	if a.queueDroppedForTest != nil {
		a.queueDroppedForTest(threadID)
	}
	a.emit(triage.AsyncQuestionsChangedChannel.With(triage.AsyncQuestionsChangedEvent{ThreadID: threadID}))
	return held
}

// registerQueueItem is RegisterQueueItem plus the injected-message axes.
func (a *App) registerQueueItem(
	threadID string, message string, opts SendMessageOptions, injected injectedQueueOptions,
) (QueuedItem, error) {
	if endAdmission, admitErr := a.workAdmission.begin(a.lifeCtx()); admitErr != nil {
		if !injected.allowDuringShutdown || (!a.shuttingDown.Load() && !errors.Is(admitErr, ErrShuttingDown)) {
			return QueuedItem{}, admitErr
		}
	} else {
		defer endAdmission()
	}

	if a.shuttingDown.Load() && !injected.allowDuringShutdown {
		return QueuedItem{}, ErrShuttingDown
	}
	if strings.TrimSpace(threadID) == "" {
		return QueuedItem{}, fmt.Errorf("register queue item: empty thread id")
	}
	// Resource caps. The queue lives in router memory until it is
	// handed to the dispatch worker or the session is torn down:
	// without a length cap a misbehaving client (or a bug that
	// registers in a loop) wedges the backend by appending forever.
	// The per-message byte cap protects against an unbounded payload
	// riding the wire frame.
	if len(message) > maxQueueMessageBytes() {
		return QueuedItem{}, fmt.Errorf("register queue item: message too long: %d bytes (max %d)", len(message), maxQueueMessageBytes())
	}
	if len(opts.AttachmentIDs) > maxQueueAttachmentCount() {
		return QueuedItem{}, fmt.Errorf("register queue item: too many attachments: got %d, max %d", len(opts.AttachmentIDs), maxQueueAttachmentCount())
	}
	if opts.RevisionSourceProposedPlan == nil && len(opts.RevisionSourceCommentIDs) > 0 {
		return QueuedItem{}, fmt.Errorf("register queue item: revision comments require a source proposed plan")
	}
	if opts.RevisionSourceDiffReview == nil && len(opts.RevisionSourceDiffCommentIDs) > 0 {
		return QueuedItem{}, fmt.Errorf("register queue item: diff review comments require a source diff review")
	}
	if injected.mutationsHeld && injected.appWritten {
		if err := a.threadApplication().CheckDeliverable(threadID); err != nil {
			return QueuedItem{}, err
		}
	} else {
		lock := a.threadApplication().LockMutable
		if injected.appWritten {
			lock = a.threadApplication().LockDeliverable
		}
		// Detached from the app context, which shutdown cancels before
		// the session closes whose queue writes this serves.
		lockCtx := context.WithoutCancel(a.lifeCtx())
		var cancelLock context.CancelFunc
		if injected.allowDuringShutdown {
			if a.shuttingDown.Load() {
				lockCtx, cancelLock = context.WithTimeout(lockCtx, a.sessionShutdownTimeout())
			} else {
				lockCtx = a.flushDispatchCancelContext()
			}
		}
		unlock, err := lock(lockCtx, threadID)
		if cancelLock != nil {
			cancelLock()
		}
		if err != nil {
			return QueuedItem{}, err
		}
		defer unlock()
	}
	// Thread-existence check: a stale or attacker-supplied threadID
	// would otherwise grow a permanent in-memory queue entry that
	// CleanupThread never sweeps (no session ever attached). Same
	// validation as Send / Steer.
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return QueuedItem{}, fmt.Errorf("register queue item: %w", err)
	}
	// Both archive doors flip the row under this lock, so a held message
	// lands wholly before the flip, where the archive takes it back, or is
	// refused here.
	if injected.heldWhileArchived && thread.Archived {
		return QueuedItem{}, errThreadArchived
	}
	// A Stop's rest fences the thread under this lock the same way.
	if injected.heldWhileArchived && a.resting.holds(threadID) {
		return QueuedItem{}, errThreadResting
	}

	// Defensive: production wires triage in initSubsystems. Mirrors
	// the lazy-init pattern on Send and Steer.
	a.ensureTriageRouter()

	// Hold a.flushDispatch.handoffMu across the queue append and the immediate flush
	// handoff below: idle eviction and transfer reservation read the same
	// queued / in-flight counters under this mutex (pendingFlushWorkCount),
	// so holding it here keeps them from observing tryFlushQueue's handoff
	// window and treating the thread as having no queued work. See the
	// a.flushDispatch.handoffMu field doc (app_state.go) for the window and
	// why this isn't the per-thread action lock.
	//
	// Lock order: action -> ordinary mutation -> handoff -> triage/runtime.
	// Queue admission holds only the mutation and handoff locks, so a slow
	// send/revert never blocks typing into the queue. Transfer reservation
	// takes action then mutation before checking queues and recording its
	// fence. Dispatch workers acquire action asynchronously after admission.
	a.flushDispatch.handoffMu.Lock()
	defer a.flushDispatch.handoffMu.Unlock()

	// Idempotency, before the length cap and before anything is appended: a
	// repeated frame is answered with what the first one produced, and a
	// duplicate must not be able to report "queue full" either. This mutex
	// is the queue path's serialization point, so two frames carrying one id
	// cannot both pass. See app_send_idempotency.go.
	if record, found, err := a.findRecordedSend(threadID, opts.SendID); err != nil {
		return QueuedItem{}, fmt.Errorf("register queue item: %w", err)
	} else if found {
		if !record.dispatched {
			return flushqueue.ItemFromStore(record.queued), nil
		}
		// The queue already handed this message to the provider between the
		// first frame and this one, so there is no queue row left to project.
		// The answer names the row the message became: Zone 1 is driven by
		// `provider:queue_state_changed`, which has already removed the
		// entry, so what matters here is that the caller reads a success and
		// does not send a second copy.
		return QueuedItem{
			ID:         record.item.ID,
			SendID:     opts.SendID,
			ThreadID:   threadID,
			Message:    record.item.Summary,
			EnqueuedAt: record.item.CreatedAt,
		}, nil
	}

	// The refusals that read the draft or what a session switch changes,
	// the draft's staged session and the thread's provider, come after the
	// lookup, so a repeated frame of an accepted message is answered as
	// accepted even when another screen moved the draft, staged a session,
	// or switched the thread since.
	// Under the mutation lock that staging takes. The next session a draft
	// staged starts with a send made once the turn has ended
	// (sendMessageLocked); a queued message starts none.
	if opts.ConsumeDraft != nil && !opts.ConsumeDraft.NextSession.IsZero() {
		return QueuedItem{}, fmt.Errorf("register queue item: %w: a message that starts a new session is sent once the turn has ended, not queued", errSwitchRefused)
	}
	if !injected.preserveDraft {
		if err := a.refuseSendOfMovedDraft(threadID, opts.ConsumeDraft); err != nil {
			return QueuedItem{}, err
		}
		if err := a.requireSnapshotStagesTheDraftsSession(threadID, opts.ConsumeDraft); err != nil {
			return QueuedItem{}, fmt.Errorf("register queue item: %w", err)
		}
	}
	if injected.expandComposerCommands && thread.Provider == string(provider.Codex) {
		_, isReview, parseErr := codexReviewCommandTarget(message)
		if parseErr != nil {
			return QueuedItem{}, fmt.Errorf("register queue item: /review: %w", parseErr)
		}
		if isReview {
			return QueuedItem{}, fmt.Errorf("register queue item: /review needs an idle thread; wait for the current turn to finish")
		}
	}

	if err := validateUserMessageInput(message, opts.AttachmentIDs, opts.RevisionSourceCommentIDs, opts.RevisionSourceDiffCommentIDs); err != nil {
		return QueuedItem{}, fmt.Errorf("register queue item: %w", err)
	}

	// Every message between its admission and the boundary that resolves
	// it counts, whether queued, in flight, or handed to the provider and
	// not yet echoed: triage keeps merge evidence for each of those.
	totalQueued := a.triageRouter().QueuedFlushItemCount(threadID) + a.triageRouter().OutstandingFlushSendCount(threadID) + a.flushDispatchItemCount(threadID)
	if totalQueued >= maxQueueLength() {
		return QueuedItem{}, fmt.Errorf("register queue item: queue full (max %d items per thread)", maxQueueLength())
	}

	id := flushqueue.NewItemID()
	payload := flushQueuePayload{
		AttachmentIDs:                opts.AttachmentIDs,
		SourceProposedPlan:           opts.SourceProposedPlan,
		RevisionSourceProposedPlan:   opts.RevisionSourceProposedPlan,
		RevisionSourceCommentIDs:     opts.RevisionSourceCommentIDs,
		RevisionSourceDiffReview:     opts.RevisionSourceDiffReview,
		RevisionSourceDiffCommentIDs: opts.RevisionSourceDiffCommentIDs,
		ExpandComposerCommands:       injected.expandComposerCommands,
		SendID:                       opts.SendID,
		Origin:                       injected.origin,
		OriginThread:                 injected.originThread,
		OriginWake:                   injected.originWake,
		DemandModels:                 injected.demandModels,
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return QueuedItem{}, fmt.Errorf("register queue item: encode payload: %w", err)
	}

	// DURABLE FIRST, then memory. The composer clears the moment this
	// returns, so between the register and the provider write the queue row
	// is the message's only copy: and it lived in process memory, which a
	// crash or an ungraceful restart threw away with no trace on screen that
	// a message had ever existed. Writing it first means the failure mode is
	// a visible refusal to queue rather than a message that quietly is not
	// there tomorrow morning.
	enqueuedAt := time.Now().UnixMilli()
	persist := injected.persist
	if persist == nil {
		persist = a.store.InsertFlushQueueItem
	}
	if err := persist(store.FlushQueueItem{
		ID:         id,
		ThreadID:   threadID,
		SendID:     opts.SendID,
		Message:    message,
		Payload:    payloadBytes,
		EnqueuedAt: enqueuedAt,
	}); err != nil {
		return QueuedItem{}, fmt.Errorf("register queue item: %w", err)
	}

	wireItem := QueuedItem{
		ID:                           id,
		SendID:                       opts.SendID,
		ThreadID:                     threadID,
		Message:                      message,
		AttachmentIDs:                opts.AttachmentIDs,
		SourceProposedPlan:           opts.SourceProposedPlan,
		RevisionSourceProposedPlan:   opts.RevisionSourceProposedPlan,
		RevisionSourceCommentIDs:     opts.RevisionSourceCommentIDs,
		RevisionSourceDiffReview:     opts.RevisionSourceDiffReview,
		RevisionSourceDiffCommentIDs: opts.RevisionSourceDiffCommentIDs,
		EnqueuedAt:                   enqueuedAt,
	}
	if !injected.preserveDraft {
		if draftErr := a.removeThreadDraft(transport.ClientIdentity{}, threadID, opts.ConsumeDraft); draftErr != nil {
			log.Printf("register queue item: delete draft for thread %s: %v", threadID, draftErr)
		}
	}
	queued := triage.QueuedFlushItem{
		ID:         id,
		Message:    message,
		Payload:    payloadBytes,
		EnqueuedAt: enqueuedAt,
		// The durable row leaves with the dispatch that carries the message
		// (settleFlushGroup) or the restore that takes it back
		// (store.RestoreFlushQueueToDraft); the settlement is the injector's
		// bookkeeping, once after either.
		Settlement: triage.NewFlushSettlement(injected.onDurable),
	}
	// A message given back by a Stop or a session end (held) waits for the
	// thread's next turn boundary or session start. A notice starts its own
	// session (queueAgentNotice), which flushes the queue as it comes up, so
	// the dispatcher does not start a second one for it. Any other message
	// is sent now: with no session the dispatch starts one
	// (ensureSessionForFlushLocked), as a direct send does, so the message
	// never waits for a later send. One sent now is handed over as it is
	// queued (DispatchQueueItem), so no snapshot lists it as waiting.
	_, live := a.sessionManager().get(threadID)
	if !injected.held && (live || !injected.noticeStarts) {
		a.triageRouter().DispatchQueueItem(threadID, queued)
	} else {
		a.triageRouter().RegisterQueueItem(threadID, queued)
		// A session that came up since the read above may have flushed the
		// queue before this message was in it.
		if _, nowLive := a.sessionManager().get(threadID); !injected.held && !live && nowLive {
			a.triageRouter().FlushQueuedItems(threadID)
		}
	}
	// The snapshot and the worker's queue_flushed are both published under
	// the dispatch lock (publishFlushDispatch), so one that lists the
	// message cannot follow the queue_flushed that removes it.
	a.emitQueueStateChanged(threadID)
	return wireItem, nil
}

// removeQueuedItem takes one still-queued message back out of a thread's
// queue by its send id, durable row and in-memory entry together. It is the
// withdrawal path for a message the app itself queued on someone's behalf:
// an agent request cancelled before the target's turn boundary drained it.
//
// The message's durable row is the authority: deleting it withdraws the
// message wherever a copy of it waits unsent, because every dispatch commit
// point and every put-back reads the rows first and drops a message whose row
// is gone (commitFlushGroup, requeueWantedFlushItems,
// restoreFlushItemsToDraftLocked). It refuses once a dispatch committed to
// writing the message, or wrote it and awaits its echo (flushItemWritten):
// the caller is told so and cancels the turn instead. The two refusals are
// told apart, because they mean different things to a caller that has to say
// what it stopped: queueRemovalAbsent is a send id nothing on this queue
// carries, queueRemovalDispatched is an entry the dispatch is sending or
// sent. An error is a failure to carry out a removal that should have
// applied.
//
// Lock order is registerQueueItem's: send admission, then the thread mutation
// lock, which every commit point and put-back takes, then the dispatch
// handoff mutex, then the dispatch bookkeeping lock.
func (a *App) removeQueuedItem(ctx context.Context, threadID, sendID string) (queueRemoval, error) {
	return a.removeQueuedItemWith(ctx, threadID, sendID, func(row store.FlushQueueItem) error {
		return a.store.DeleteFlushQueueItem(row.ID)
	})
}

// removeQueuedItemWith is removeQueuedItem with the durable delete supplied
// by the caller, for a message whose removal writes more than its row in the
// same transaction.
func (a *App) removeQueuedItemWith(ctx context.Context, threadID, sendID string, deleteRow func(store.FlushQueueItem) error) (queueRemoval, error) {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(sendID) == "" {
		return queueRemovalAbsent, fmt.Errorf("remove queued item: thread id and send id are required")
	}
	unlockAdmission, err := a.lockSendAdmission(ctx, threadID, sendID)
	if err != nil {
		return queueRemovalAbsent, err
	}
	defer unlockAdmission()
	// What the app queued it may take back from a thread a delete claimed.
	unlock, err := a.threadApplication().LockDeliverable(ctx, threadID)
	if err != nil {
		return queueRemovalAbsent, err
	}
	defer unlock()
	a.flushDispatch.handoffMu.Lock()
	defer a.flushDispatch.handoffMu.Unlock()

	row, found, err := a.store.FindFlushQueueItemBySendID(threadID, sendID)
	if err != nil {
		return queueRemovalAbsent, fmt.Errorf("remove queued item: %w", err)
	}
	if !found {
		// Either the message was dispatched (its row is gone and the
		// `user_text` row carries the id) or it never existed. Nothing on
		// this queue carries the id either way; the caller that needs to
		// tell the two apart reads the message's own record.
		return queueRemovalAbsent, nil
	}
	if a.flushItemWritten(threadID, row) {
		// The durable row stays: its settlement deletes it when the
		// dispatch finishes, or the echo when an answer's write lands.
		return queueRemovalDispatched, nil
	}
	if err := deleteRow(row); err != nil {
		return queueRemovalAbsent, fmt.Errorf("remove queued item: %w", err)
	}
	a.finishRequeue(threadID, requeueOutcome{retire: a.retireWithdrawnCopies(threadID, a.forgetUnsentCopies(threadID, row.ID))})
	a.emitQueueStateChanged(threadID)
	return queueRemovalRemoved, nil
}

// queueRemoval is what removeQueuedItem found under one send id.
type queueRemoval int

const (
	// queueRemovalAbsent: no queued message carries that send id. It was
	// dispatched and settled, or it never existed.
	queueRemovalAbsent queueRemoval = iota
	// queueRemovalRemoved: the message was taken back off the queue, durable
	// row and in-memory entry together.
	queueRemovalRemoved
	// queueRemovalDispatched: a dispatch committed to writing the entry, or
	// wrote it and awaits its echo. The turn it starts is what a caller must
	// stop instead.
	queueRemovalDispatched
)

// GetQueueState returns the current queue snapshot for the thread.
// Used by the frontend on bootstrap and thread-switch to seed its
// per-thread mirror; also by remote `--connect` clients attaching
// mid-session. Read-only — no emission.
//
// threads:operate rather than threads:read: the snapshot exposes the
// user's drafted-but-not-yet-sent prompts, attachment IDs, and plan
// refs, which is what a session driving the thread sees and not what a
// read-only observer signed up for.
//
//ao:scope threads:operate
func (a *App) GetQueueState(threadID string) ([]QueuedItem, error) {
	if strings.TrimSpace(threadID) == "" {
		return nil, fmt.Errorf("get queue state: empty thread id")
	}
	if _, err := a.store.GetThread(threadID); err != nil {
		return nil, fmt.Errorf("get queue state: %w", err)
	}
	if a.triageRouter() == nil {
		return nil, nil
	}
	return a.queueSnapshotForThread(threadID), nil
}

// emitQueueStateChanged emits the post-mutation queue snapshot on
// `provider:queue_state_changed`. Always re-reads the whole handoff
// chain (`queueSnapshotForThread`) so the wire payload is
// authoritative: observers don't have to combine deltas to get
// state, and a snapshot raised while another message is mid-dispatch
// cannot tell them to drop it.
func (a *App) emitQueueStateChanged(threadID string) {
	a.flushDispatch.mu.Lock()
	defer a.flushDispatch.mu.Unlock()
	items := a.queueSnapshotForThreadLocked(threadID)
	if items == nil {
		items = []QueuedItem{}
	}
	a.emit(providerQueueStateChangedChannel.With(QueueStateChangedEvent{
		ThreadID: threadID,
		Items:    items,
	}))
}

// maxQueueAttachmentCount caps the per-item attachment count at the
// same limit the live send path enforces (attachmentstore.DefaultMaxCount).
func maxQueueAttachmentCount() int {
	return attachmentstore.DefaultMaxCount
}

// maxQueueLength caps the follow-up messages a thread has between their
// admission and the boundary that resolves them (triage's
// MaxOutstandingFlushSends, the bound its merge evidence is kept to).
// Bounded by user attention in normal operation (single-digit N); the
// cap exists to fail loudly rather than silently grow router memory
// when a client misbehaves or a bug puts RegisterQueueItem in a loop.
const queueMaxLength = triage.MaxOutstandingFlushSends

func maxQueueLength() int { return queueMaxLength }

// maxQueueMessageBytes caps the in-flight message text per queue
// entry. Chat-shaped messages comfortably fit; the cap protects
// against a 16 MiB-frame DoS vector. Attachments never reach this cap
// because they never reach this socket: they cross on their own HTTP
// route, and a queue entry carries only their ids.
const queueMaxMessageBytes = 512 * 1024 // 512 KiB

func maxQueueMessageBytes() int { return queueMaxMessageBytes }

// nextFlushUserItemID formats the next flush-scope user item id, whose
// sequence the router allocates (triage.Router.NextFlushSequence) from
// the persisted rows and the sends awaiting their echo. Format:
// `user:<turnIndex>:flush:<n>`. Sortable; never collides with the seed
// `user:<turnIndex>` row or with `:steer:<n>` rows. Its callers hold the
// router already: they take its turn allocation lock first.
func (a *App) nextFlushUserItemID(threadID string, turnIndex int) (string, error) {
	seq, err := a.triageRouter().NextFlushSequence(threadID, turnIndex)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("user:%d:flush:%d", turnIndex, seq), nil
}

// staleRowsOf is the stale row a requeued item's earlier dispatch left, if
// any (QueuedFlushItem.StaleUserItemID).
func staleRowsOf(item triage.QueuedFlushItem) []string {
	if item.StaleUserItemID == "" {
		return nil
	}
	return []string{item.StaleUserItemID}
}
