import type { Item, SourceDiffReview, SourceProposedPlan } from '../types/models';
import type { SendsPendingAnswer } from '../../../bindings/agent-overflow/internal/app/models';
import type { QueuedItem as WireQueuedItem } from '../generated/eventContracts';
import type { OutgoingSendOptions } from '../utils/sendOptions';
import { RegisterQueueItem } from './bindings';
import {
  isPendingFlushRow,
  parseUserMessageMeta,
  userMessageOriginThread,
  userMessageOriginWake,
  type UserMessageOriginThread,
  type UserMessageOriginWake,
} from '../utils/userMessageMeta';
import { createKeyedSignalRegistry, type KeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import type { BackendKey } from '../transport/backendKey';
import type { TimelineCursorLike } from './threadItems';
import { requireEntityBackend } from '../transport/backends';
import { threadOwner } from '../transport/threadOwner';
import { getTransportHelloFor } from './transportStatus.svelte';

/**
 * Pending send queue.
 *
 * `queueByThread` holds provisional local submissions and messages
 * registered with the backend but not yet written by the dispatch worker.
 * Provisional entries reconcile by sendId and never control dispatch.
 *
 * `flushedByThread` holds messages written to the provider whose
 * timeline row is not RENDERED anywhere yet. Both states render in the
 * same pending area above the composer.
 *
 * Zone 2's exit condition is rendering, not arrival: for one flushed
 * userItemId, "visible in the send-queue preview" XOR "visible in the
 * timeline" holds at every observable instant from `provider:queue_flushed`
 * onward. A row that reached the client but is refused window admission
 * (the pane is scrolled back, `hasMoreNewer`) or withheld by the reveal
 * gate is in neither timeline, so it keeps its Zone 2 entry. Panes call
 * `confirmFlushedByUserItemId` from their one reveal chokepoint when a
 * flush row becomes rendered; a thread with no mounted pane has no
 * timeline to be in, so the item-stream handler confirms on data arrival
 * there (eventsItemStream.ts). The other way out is the backend taking the
 * message back: a `provider:queue_state_changed` snapshot that names the
 * entry's queue id again (a requeued dispatch), or `provider:queue_restored`
 * returning it to the composer. A thread no pane is mounted on and this
 * client does not watch is sent no rows, so its entries leave when the
 * backend answers that none of the thread's sends is pending
 * (`settleFlushed`, flushSettlement.ts).
 *
 * There is deliberately NO memo of confirmations that arrive before their
 * Zone 2 entry exists. Such a memo has to outlive both authorities that
 * can answer "is this send still pending" — the mounted timeline and the
 * backend snapshot — and went stale exactly when a send was retried under
 * its deterministic `user:flush:<uuid5(sendId)>` id, dropping the retry
 * from Zone 1 without ever adding it to Zone 2. An entry re-added by a
 * replayed `queue_flushed` is corrected by the next render sync or by the
 * authoritative `replaceFlushedForThread` snapshot; that direction is the
 * safe one, because it can never leave a message in neither place.
 *
 * The store does not own dispatch decisions. RegisterQueueItem goes
 * through the backend RPC; replies and events confirm backend acceptance.
 */

/** Wire-side queue item shape — what the frontend stores in Zone 1
 * after `provider:queue_state_changed` arrives, and what
 * RegisterQueueItem returns. */
export interface QueueItem {
  /** Local presentation until acceptance; never sent as queue state. */
  submitting?: boolean;
  sendId?: string;
  id: string;
  threadId: string;
  message: string;
  attachmentIds: readonly string[];
  sourceProposedPlan?: SourceProposedPlan | null;
  revisionSourceProposedPlan?: SourceProposedPlan | null;
  revisionSourceCommentIds?: readonly string[];
  revisionSourceDiffReview?: SourceDiffReview | null;
  revisionSourceDiffCommentIds?: readonly string[];
  enqueuedAt: number;
  /**
   * An agent's message the app queued on its behalf (a thread request, an
   * answer coming back, a wake), not the person's: the backend classifies
   * it (agentmeta.IsAgentMessage). The composer's preview leaves it out;
   * the Agents rail segment lists it as incoming, named from the origin.
   */
  agentMessage?: boolean;
  originThread?: UserMessageOriginThread | null;
  originWake?: UserMessageOriginWake | null;
}

/** What the provider has told us about a flushed message's delivery.
 *
 * Additive detail on top of Zone 2, never a precondition for it: only
 * Claude emits the acks behind this, and only on recent CLIs, so every
 * consumer must render correctly from `undefined`. See
 * docs/references/claude-wire.md §command_lifecycle. */
export interface FlushedLifecycle {
  state: 'queued' | 'started' | 'completed' | 'cancelled' | 'discarded';
  /** Set only alongside `started`; absent when it could not be derived. */
  delivery?: 'mid_turn' | 'new_turn';
}

/** A position in the `provider:queue_flushed` stream of one launch of one
 * backend. Sequences from different launches do not compare. */
export interface FlushMark {
  backend: BackendKey;
  launchId: string;
  sequence: number;
}

/** The mark for `sequence` on `backend`'s current launch. Undefined when
 * the delivery carried no sequence or the launch is unknown: such a
 * position cannot be ordered. */
export function flushMarkAt(backend: BackendKey, sequence: number | undefined): FlushMark | undefined {
  if (sequence === undefined) return undefined;
  const launchId = getTransportHelloFor(backend)?.launchId;
  return launchId ? { backend, launchId, sequence } : undefined;
}

export function sameFlushStream(a: FlushMark, b: FlushMark): boolean {
  return a.backend === b.backend && a.launchId === b.launchId;
}

/** Zone 2 entry. Carries the queue id (frontend-allocated) and the
 * opaque backend-allocated user item id so the
 * "this row's Meta has provider_item_id" detection can clear the
 * marker. */
export interface FlushedItem {
  sendId?: string;
  queueItemId: string;
  userItemId: string;
  message: string;
  flushedAt: number;
  /** Undefined until the provider acks — and forever on a CLI that
   * never does. Never inferred from anything else. */
  lifecycle?: FlushedLifecycle;
  /** An agent's message (QueueItem.agentMessage): never in the composer's
   * preview, and rendered by the timeline as soon as it is dispatched. */
  agentMessage?: boolean;
  /** The confirmed row's position, set when a live-state read finds the
   * message consumed while this client still holds its entry. A pane that
   * does not hold the row reads it to tell history before its window from
   * a row it will still render. */
  deliveredAt?: TimelineCursorLike;
  /** The `provider:queue_flushed` frame that added the entry. For an entry
   * a live-state read added it is the stream position of that read, which
   * the flush is at or before. Absent when the position is unknown; such
   * an entry is never released by a settle. */
  flushMark?: FlushMark;
  /** The backend settled this flush, or a live-state read found its row in
   * history, while a pane held the thread. The pane still owns the entry
   * until it renders the row; an entry it never rendered leaves when it
   * leaves the thread. Belongs to the flush the mark names, so a new mark
   * clears it. */
  settledWhileHeld?: true;
}

const EMPTY_QUEUE: readonly QueueItem[] = Object.freeze([]);
const EMPTY_FLUSHED: readonly FlushedItem[] = Object.freeze([]);

// Per-thread reactive boxes rather than one SvelteMap: `hasQueueItems`
// feeds `isThreadWorking`, which every sidebar row evaluates — and for
// most rows the key is MISSING, which on a SvelteMap subscribes the
// reader to the whole-map version, so any thread's queue change
// invalidated every row. See keyedSignalRegistry.svelte.ts for the
// pattern. The empty sentinels double as the registries' empty values,
// so `{#each}` callers keep a stable identity when a zone drains.
const queueByThread = createKeyedSignalRegistry<readonly QueueItem[]>(EMPTY_QUEUE);
const flushedByThread = createKeyedSignalRegistry<readonly FlushedItem[]>(EMPTY_FLUSHED);
const queueRevisionByThread = new Map<string, number>();

// ---- Zone 1 (queued) reads ------------------------------------------

/** Read the current Zone 1 list for a thread. Stable empty array
 * sentinel when none — callers can `{#each ...}` without an
 * undefined guard. */
export function getQueueForThread(threadId: string | null | undefined): readonly QueueItem[] {
  if (!threadId) return EMPTY_QUEUE;
  return queueByThread.get(threadId);
}

/** Read the current Zone 2 list for a thread. */
export function getFlushedForThread(threadId: string | null | undefined): readonly FlushedItem[] {
  if (!threadId) return EMPTY_FLUSHED;
  return flushedByThread.get(threadId);
}

/** True when EITHER zone has at least one entry. Used by the working
 * indicator's bridge predicate so the spinner stays visible while
 * any in-flight queue activity exists. */
export function hasQueueItems(threadId: string | null | undefined): boolean {
  if (!threadId) return false;
  return queueByThread.get(threadId).length > 0
    || flushedByThread.get(threadId).length > 0;
}

// This client's RegisterQueueItem calls per thread that have not answered.
// Counted apart from the provisional Zone 1 entry, which a queue frame can
// replace before the reply arrives.
const registeringByThread = createKeyedSignalRegistry<number>(0);

/** True while one of this client's RegisterQueueItem calls for the thread
 * has not answered. */
export function isRegisteringQueueItem(threadId: string | null | undefined): boolean {
  if (!threadId) return false;
  return registeringByThread.get(threadId) > 0;
}

// RegisterQueueItem's reply carries the thread's sends-pending answer once
// the message is queued, with the computer the call went to. It reaches
// the listeners before the call stops counting as registering, so the
// thread's status never falls between the two. threadStatuses listens;
// this module stays a leaf.
type SendsPendingAnswerListener = (threadId: string, answer: SendsPendingAnswer, backend: BackendKey) => void;
const sendsPendingAnswerListeners = new Set<SendsPendingAnswerListener>();
export function onRegistrationSendsPending(listener: SendsPendingAnswerListener): () => void {
  sendsPendingAnswerListeners.add(listener);
  return () => sendsPendingAnswerListeners.delete(listener);
}

/** Monotonic revision for combined queued/flushed state stale-hydration guards. */
export function getQueueRevisionForThread(threadId: string | null | undefined): number {
  if (!threadId) return 0;
  return queueRevisionByThread.get(threadId) ?? 0;
}

/** A queue frame for the thread arrived. It is newer than every snapshot
 * read in flight, whether or not it changed what this client holds: the
 * transport writes it ahead of a reply read before it left. */
export function noteQueueFrame(threadId: string): void {
  if (threadId) bumpQueueRevision(threadId);
}

function bumpQueueRevision(threadId: string): void {
  queueRevisionByThread.set(threadId, getQueueRevisionForThread(threadId) + 1);
}

type QueueZone<T> = KeyedSignalRegistry<readonly T[]>;

function replaceZoneItems<T>(
  zone: QueueZone<T>,
  threadId: string,
  items: readonly T[],
  empty: readonly T[],
): boolean {
  if (items.length === 0 && zone.get(threadId).length === 0) return false;
  zone.set(threadId, items.length === 0 ? empty : items);
  return true;
}

function appendZoneItems<T>(
  zone: QueueZone<T>,
  threadId: string,
  additions: readonly T[],
): boolean {
  if (additions.length === 0) return false;
  zone.set(threadId, [...zone.get(threadId), ...additions]);
  return true;
}

function filterZoneItems<T>(
  zone: QueueZone<T>,
  threadId: string,
  empty: readonly T[],
  keep: (item: T) => boolean,
): boolean {
  const current = zone.get(threadId);
  if (current.length === 0) return false;
  const next = current.filter(keep);
  if (next.length === current.length) return false;
  zone.set(threadId, next.length === 0 ? empty : next);
  return true;
}

function removeQueuedItemsById(threadId: string, queueItemIds: Set<string>): boolean {
  if (queueItemIds.size === 0) return false;
  return filterZoneItems(queueByThread, threadId, EMPTY_QUEUE, (item) => !queueItemIds.has(item.id));
}

function removeDispatchedQueueItems(
  threadId: string,
  items: readonly Pick<FlushedItem, 'queueItemId' | 'sendId'>[],
): boolean {
  const queueItemIds = new Set(items.map((item) => item.queueItemId));
  const sendIDs = new Set(items.map(item => item.sendId).filter(Boolean));
  return filterZoneItems(queueByThread, threadId, EMPTY_QUEUE,
    item => !queueItemIds.has(item.id) && !sendIDs.has(item.sendId));
}

// ---- Backend RPC mutations ------------------------------------------

/** Register a queued user message via the backend RPC. Backend
 * stores the item, emits `provider:queue_state_changed`, and the
 * event handler in events.ts updates Zone 1. Returns the
 * backend-resolved id+timestamp so the caller can reconcile
 * optimistically if needed.
 *
 * It takes the SAME `OutgoingSendOptions` the direct send path builds, from
 * the same `buildSendOptions` call. Queueing and sending are one decision
 * the composer makes about one message, so they carry one payload — which
 * is also what puts the send's idempotency id on both, since that id is
 * minted where the options are. A second option shape here was a second
 * place for the two paths to disagree. */
export async function registerQueueItem(
  threadId: string,
  message: string,
  options: OutgoingSendOptions,
  ready?: Promise<void>,
): Promise<QueueItem> {
  if (!threadId) {
    throw new Error('sendQueue.registerQueueItem: threadId is required');
  }
  const id = `submitting:${options.sendId}`;
  const pending: QueueItem = {
    id, threadId, message, enqueuedAt: Date.now(), submitting: true,
    sendId: options.sendId,
    attachmentIds: options.attachmentIds ?? [],
    sourceProposedPlan: options.sourceProposedPlan,
    revisionSourceProposedPlan: options.revisionSourceProposedPlan,
    revisionSourceCommentIds: options.revisionSourceCommentIds,
    revisionSourceDiffReview: options.revisionSourceDiffReview,
    revisionSourceDiffCommentIds: options.revisionSourceDiffCommentIds,
  };
  if (!queueByThread.get(threadId).some(item => item.sendId === options.sendId)
    && !flushedByThread.get(threadId).some(item => item.sendId === options.sendId)) {
    appendZoneItems(queueByThread, threadId, [pending]);
    bumpQueueRevision(threadId);
  }
  registeringByThread.set(threadId, registeringByThread.get(threadId) + 1);
  try {
    if (ready) await ready;
    // The computer the call routes to (transport/runtime.ts), which answers.
    const backend = requireEntityBackend(threadOwner(threadId));
    const wire = await RegisterQueueItem(threadId, message, options);
    const answer = wire.sendsPending;
    if (answer) for (const listener of sendsPendingAnswerListeners) listener(threadId, answer, backend);
    const item = queueItemFromWire(wire);
    // Events can acknowledge and even render the message before the RPC
    // replies. Only replace our still-present provisional entry.
    if (queueByThread.get(threadId).some(entry => entry.id === id)) {
      if (item.id.startsWith('user:')) {
        markItemsFlushed(threadId, [{ queueItemId: id, userItemId: item.id, message: item.message, sendId: options.sendId }]);
      } else {
        const current = queueByThread.get(threadId);
        queueByThread.set(threadId, current.some(entry => entry.id === item.id)
          ? current.filter(entry => entry.id !== id)
          : current.map(entry => entry.id === id ? item : entry));
        bumpQueueRevision(threadId);
      }
    }
    return item;
  } catch (err) {
    if (removeQueuedItemsById(threadId, new Set([id]))) bumpQueueRevision(threadId);
    throw err;
  } finally {
    const left = registeringByThread.get(threadId) - 1;
    if (left > 0) registeringByThread.set(threadId, left);
    else registeringByThread.drop(threadId);
  }
}

// Note: the queue is READ from the backend in two places, and neither is
// here. The attach path takes it inside `GetThreadLiveState` (one round trip
// for the whole live snapshot — turn, queue, prompts, todos), and the
// transport-gap handler re-reads it alone through `GetQueueState`, because a
// gap on `provider:queue_state_changed` desynced the queue and nothing else.
// Both apply through `replaceQueueForThread` below under the same revision
// guard. A `fetchQueueState` wrapper here would be a third API for a job two
// callers already do correctly.

// ---- Event-handler surface (called from events.ts) -------------------

/** Replace the entire Zone 1 list for a thread. Called by the
 * `provider:queue_state_changed` handler — the snapshot in the event
 * payload is authoritative.
 *
 * A queue id naming a Zone 2 entry means the backend took that message
 * BACK: the eager Claude dispatch emits `provider:queue_flushed` before
 * the provider write settles, and a failed write requeues the item under
 * its original queue id (the requeue copies the input). Without this the
 * message rendered twice above the composer — once queued, once flushed —
 * which is the "never both" half of the invariant. The authoritative
 * snapshot wins, so the Zone 2 entry goes.
 *
 * A joined multi-item flush produces ONE Zone 2 entry, keyed on the first
 * member's queueItemId (markItemsFlushed dedupes on userItemId), and a
 * requeue of that batch returns every member id — including the first —
 * so the rule still maps. */
export function replaceQueueForThread(
  threadId: string,
  items: readonly QueueItem[],
): void {
  if (!threadId) return;
  const queuedIds = new Set(items.map((item) => item.id));
  const reclaimedFlushedItems = queuedIds.size > 0
    && filterZoneItems(
      flushedByThread,
      threadId,
      EMPTY_FLUSHED,
      (entry) => !queuedIds.has(entry.queueItemId),
    );
  const acceptedSendIDs = new Set(items.map(item => item.sendId).filter(Boolean));
  const submitting = queueByThread.get(threadId).filter(item => item.submitting && !acceptedSendIDs.has(item.sendId));
  const replacedQueuedItems = replaceZoneItems(queueByThread, threadId, [...items, ...submitting], EMPTY_QUEUE);
  if (reclaimedFlushedItems || replacedQueuedItems) bumpQueueRevision(threadId);
}

/** Replace Zone 2 from the backend's pending-send snapshot
 * (`GetThreadLiveState.flushedItems`). The snapshot names every send the
 * backend still considers unconfirmed — deferred rows that have no SQLite
 * row yet AND quiet rows it persisted without an item event. A loaded quiet
 * reservation remains in the preview until its pendingFlush flag clears.
 *
 * Installing it can re-add an entry whose row this client already renders
 * (the snapshot was sampled before the echo). The caller resolves that
 * immediately through its pane's render sync, in the same synchronous
 * hydration step, so no "both" instant is observable.
 *
 * `readAt` is the stream position of the snapshot. An entry keeps the mark
 * it already has on that stream, which is its own frame; any other takes
 * `readAt`. */
export function replaceFlushedForThread(
  threadId: string,
  items: readonly FlushedItem[],
  readAt?: FlushMark,
): void {
  if (!threadId) return;
  const removedQueuedItems = removeDispatchedQueueItems(threadId, items);
  const held = new Map(flushedByThread.get(threadId).map((entry) => [entry.userItemId, entry]));
  const marked = items.map((item): FlushedItem => {
    const prior = held.get(item.userItemId);
    const own = item.flushMark ?? prior?.flushMark;
    const flushMark = own && readAt && !(sameFlushStream(own, readAt) && own.sequence <= readAt.sequence)
      ? readAt
      : own ?? readAt;
    return { ...item, ...(flushMark ? { flushMark } : {}) };
  });
  const replacedFlushedItems = replaceZoneItems(flushedByThread, threadId, marked, EMPTY_FLUSHED);
  if (removedQueuedItems || replacedFlushedItems) bumpQueueRevision(threadId);
  tagFromHeldAnswers(threadId);
}

function sameFlush(a: FlushMark | undefined, b: FlushMark | undefined): boolean {
  return a !== undefined && b !== undefined && sameFlushStream(a, b) && a.sequence === b.sequence;
}

/** Move a batch of items to Zone 2. Called by the
 * `provider:queue_flushed` handler. Items are added to Zone 2 with
 * the wall clock at handler time; the flushedAt is informational
 * only.
 *
 * Idempotent per userItemId: `provider:queue_flushed` rides the event
 * ring, so a reconnect replay re-delivers the frame, and a blind
 * append rendered the same pending message twice (and handed a
 * userItemId-keyed `{#each}` a duplicate key — an aborted flush,
 * utils/uniqueEachKeys.ts). An entry already in Zone 2 keeps its
 * original flushedAt and lifecycle; the replay carries nothing newer.
 *
 * An entry is added even when this client already holds (or renders) the
 * row: the caller runs its panes' render sync straight after this call,
 * which is the one place allowed to decide the row is on screen. Adding
 * first and letting the timeline take it back is what makes "never
 * neither" hold for a re-flushed send whose row is no longer rendered.
 *
 * `mark` is the frame's position in its stream. */
export function markItemsFlushed(
  threadId: string,
  items: readonly Pick<FlushedItem, 'queueItemId' | 'userItemId' | 'message' | 'sendId' | 'agentMessage'>[],
  mark?: FlushMark,
): void {
  if (!threadId || items.length === 0) return;
  const now = Date.now();
  const removedQueuedItems = removeDispatchedQueueItems(threadId, items);
  const knownUserItemIds = new Set(
    flushedByThread.get(threadId).map((entry) => entry.userItemId),
  );
  const markedFlushedItems = mark !== undefined && markHeldEntries(threadId, items, mark);
  const additions: FlushedItem[] = [];
  for (const item of items) {
    if (knownUserItemIds.has(item.userItemId)) continue;
    knownUserItemIds.add(item.userItemId);
    additions.push({
      sendId: item.sendId,
      queueItemId: item.queueItemId,
      userItemId: item.userItemId,
      message: item.message,
      flushedAt: now,
      ...(item.agentMessage ? { agentMessage: true } : {}),
      ...(mark ? { flushMark: mark } : {}),
    });
  }
  const appendedFlushedItems = appendZoneItems(flushedByThread, threadId, additions);
  if (removedQueuedItems || markedFlushedItems || appendedFlushedItems) {
    bumpQueueRevision(threadId);
  }
  tagFromHeldAnswers(threadId);
}

// An entry this frame names can already be held: a canonical echo that beat
// the frame added it with no mark (`markQueuedItemConsumed`), and a retried
// send is flushed again under the same id. The frame is the entry's flush,
// so its position replaces whatever the entry carried.
function markHeldEntries(
  threadId: string,
  items: readonly Pick<FlushedItem, 'userItemId'>[],
  mark: FlushMark,
): boolean {
  const named = new Set(items.map((item) => item.userItemId));
  let changed = false;
  const next = flushedByThread.get(threadId).map((entry) => {
    if (!named.has(entry.userItemId)) return entry;
    if (sameFlush(entry.flushMark, mark)) return entry;
    changed = true;
    const { settledWhileHeld: _, ...rest } = entry;
    return { ...rest, flushMark: mark };
  });
  if (changed) flushedByThread.set(threadId, next);
  return changed;
}

/** A canonical echo also acknowledges a submission whose queue event was lost. */
export function markQueuedItemConsumed(item: Item): void {
  if (item.kind !== 'user_text' || isPendingFlushRow(item)) return;
  const queued = queueByThread.get(item.threadId);
  if (queued.length === 0) return;
  const meta = parseUserMessageMeta(item.meta);
  const ids = new Set([meta.sendId, ...(Array.isArray(meta.joinedSendIds) ? meta.joinedSendIds : [])]);
  const matches = queued.filter(entry => entry.sendId && ids.has(entry.sendId));
  markItemsFlushed(item.threadId, matches.map(entry => ({
    queueItemId: entry.id, userItemId: item.id, message: item.summary, sendId: entry.sendId,
    agentMessage: entry.agentMessage,
  })));
}

/** Hand a flushed message over from Zone 2 to the timeline.
 *
 * The two callers are the only two ways a row becomes visible somewhere
 * else: a pane reporting that it now RENDERS the row (admitted to its
 * window and at or before its reveal boundary), and the item-stream
 * handler for a thread no pane is mounted on, where the row's arrival is
 * all the confirmation that exists. No-op when nothing matches — a
 * confirmation with no entry means the handover already happened. */
export function confirmFlushedByUserItemId(
  threadId: string,
  userItemId: string,
): void {
  if (!threadId || !userItemId) return;
  const changed = filterZoneItems(
    flushedByThread,
    threadId,
    EMPTY_FLUSHED,
    (entry) => entry.userItemId !== userItemId,
  );
  if (changed) bumpQueueRevision(threadId);
}

/** Apply a backend's answer that settles a thread's flushes: `settled` is
 * the stream position at which that backend read that none of the thread's
 * sends is pending, so every message it flushed up to there was echoed or
 * taken back. The answer speaks for that backend only: an entry another
 * backend flushed, or one with no mark, is not covered. It also covers the
 * entries of the backend's earlier launches, which it no longer tracks.
 *
 * A thread with no mounted pane releases the covered entries. A mounted
 * pane holds each entry until it renders the row, which the answer can
 * precede, so `paneHolds` tags them for `releaseFlushedLeftByPane`. The
 * answer is also kept while the pane is mounted: a live-state read sampled
 * before it, or a replayed flush frame, can still install an entry it
 * covers. */
export function settleFlushed(threadId: string, settled: FlushMark, paneHolds: boolean): void {
  if (!threadId) return;
  if (!paneHolds) {
    releaseSettled(threadId, settled, true);
    return;
  }
  tagSettled(threadId, (entry) => covered(entry, settled, true));
  let held = answersWhileHeld.get(threadId);
  if (!held) answersWhileHeld.set(threadId, held = new Map());
  const prior = held.get(settled.backend);
  if (prior && sameFlushStream(prior, settled) && prior.sequence >= settled.sequence) return;
  held.set(settled.backend, settled);
}

/** `backend` detached, so nothing can settle the entries it flushed any
 * more. A thread with no mounted pane releases them. A mounted pane keeps
 * them, tagged as on an answer. */
export function releaseFlushedOn(threadId: string, backend: BackendKey, paneHolds: boolean): void {
  const flushedThere = (entry: FlushedItem): boolean => entry.flushMark?.backend === backend;
  if (paneHolds) {
    tagSettled(threadId, flushedThere);
    return;
  }
  const changed = filterZoneItems(flushedByThread, threadId, EMPTY_FLUSHED, (entry) => !flushedThere(entry));
  if (changed) bumpQueueRevision(threadId);
}

/** The pane that held the thread left it. The entries a backend settled
 * while it was mounted, and that it never rendered, leave with it. */
export function releaseFlushedLeftByPane(threadId: string): void {
  answersWhileHeld.delete(threadId);
  const changed = filterZoneItems(flushedByThread, threadId, EMPTY_FLUSHED, (entry) => !entry.settledWhileHeld);
  if (changed) bumpQueueRevision(threadId);
}

// Per thread with a mounted pane and per backend: the newest answer that
// arrived while the pane held the thread. Only for entries installed after
// it; an entry present when an answer arrives carries its own tag.
const answersWhileHeld = new Map<string, Map<BackendKey, FlushMark>>();

// An entry installed while a pane holds the thread can be one an earlier
// answer covers. That answer is no longer current, so it covers its own
// launch only.
function tagFromHeldAnswers(threadId: string): void {
  const held = answersWhileHeld.get(threadId);
  if (!held) return;
  for (const answer of held.values()) tagSettled(threadId, (entry) => covered(entry, answer, false));
}

// Not a change of the queue's content, so the revision stays.
function tagSettled(threadId: string, settles: (entry: FlushedItem) => boolean): void {
  let changed = false;
  const next = flushedByThread.get(threadId).map((entry): FlushedItem => {
    if (entry.settledWhileHeld || !settles(entry)) return entry;
    changed = true;
    return { ...entry, settledWhileHeld: true };
  });
  if (changed) flushedByThread.set(threadId, next);
}

function covered(entry: FlushedItem, settled: FlushMark, current: boolean): boolean {
  const mark = entry.flushMark;
  if (!mark || mark.backend !== settled.backend) return false;
  if (mark.launchId !== settled.launchId) return current;
  return mark.sequence <= settled.sequence;
}

function releaseSettled(threadId: string, settled: FlushMark, current: boolean): void {
  const changed = filterZoneItems(flushedByThread, threadId, EMPTY_FLUSHED, (entry) => !covered(entry, settled, current));
  if (changed) bumpQueueRevision(threadId);
}

/** Untracked. Every thread that holds a Zone 2 entry marked on `backend`. */
export function threadsWithFlushedOn(backend: BackendKey): string[] {
  const out: string[] = [];
  for (const threadId of flushedByThread.keys()) {
    if (flushedByThread.get(threadId).some((entry) => entry.flushMark?.backend === backend)) out.push(threadId);
  }
  return out;
}

/** Stamp a provider delivery ack onto its Zone 2 entry.
 *
 * Keyed by the backend-resolved `userItemId`, which the backend derives
 * from the pending-send registry — the frontend never sees the wire uuid.
 * An ack for an entry that is no longer pending (its echo already cleared
 * the marker, or it belongs to a direct send that never had one) is a
 * no-op: the row it described has moved on, and re-adding state for it
 * would resurrect a marker the user already watched disappear. */
export function applyFlushedLifecycle(
  threadId: string,
  userItemId: string,
  lifecycle: FlushedLifecycle,
): void {
  if (!threadId || !userItemId) return;
  const current = flushedByThread.get(threadId);
  let changed = false;
  const next = current.map((entry) => {
    if (entry.userItemId !== userItemId) return entry;
    if (
      entry.lifecycle?.state === lifecycle.state
      && entry.lifecycle?.delivery === lifecycle.delivery
    ) {
      return entry;
    }
    changed = true;
    return { ...entry, lifecycle };
  });
  if (!changed) return;
  flushedByThread.set(threadId, next);
  bumpQueueRevision(threadId);
}

export function removeRestoredQueueItems(
  threadId: string,
  restored: {
    queueItemIds?: readonly string[];
    userItemIds?: readonly string[];
  },
): void {
  if (!threadId) return;
  const queueItemIds = new Set(restored.queueItemIds ?? []);
  const userItemIds = new Set(restored.userItemIds ?? []);
  let changed = false;
  if (queueItemIds.size > 0) {
    changed = removeQueuedItemsById(threadId, queueItemIds) || changed;
  }
  if (userItemIds.size > 0 || queueItemIds.size > 0) {
    changed = filterZoneItems(flushedByThread, threadId, EMPTY_FLUSHED, (entry) => {
      if (userItemIds.has(entry.userItemId)) return false;
      if (queueItemIds.has(entry.queueItemId)) return false;
      return true;
    }) || changed;
  }
  if (changed) {
    bumpQueueRevision(threadId);
  }
}

/** Drop every entry in both zones for a thread. Called from
 * `clearThreadStatus` on thread archive/delete; also from the
 * thread-switch path so a previously-loaded thread's queue doesn't
 * bleed into the next. */
export function clearForThread(threadId: string): void {
  if (!threadId) return;
  const hadVisibleItems = queueByThread.get(threadId).length > 0
    || flushedByThread.get(threadId).length > 0;
  if (hadVisibleItems) bumpQueueRevision(threadId);
  queueByThread.drop(threadId);
  flushedByThread.drop(threadId);
  answersWhileHeld.delete(threadId);
}

/** Drop all per-thread send-queue metadata when a thread is permanently
 * removed or its owning computer detaches. */
export function forgetQueueForThread(threadId: string): void {
  if (!threadId) return;
  queueRevisionByThread.delete(threadId);
  answersWhileHeld.delete(threadId);
}

// ---- Wire conversion -------------------------------------------------

/** Convert the generated Wails queue DTO to the local send-queue shape. */
export function queueItemFromWire(item: WireQueuedItem): QueueItem {
  return {
    sendId: item.sendId,
    id: item.id,
    threadId: item.threadId,
    message: item.message,
    attachmentIds: item.attachmentIds ? [...item.attachmentIds] : [],
    sourceProposedPlan: item.sourceProposedPlan ?? null,
    revisionSourceProposedPlan: item.revisionSourceProposedPlan ?? null,
    revisionSourceCommentIds: item.revisionSourceCommentIds
      ? [...item.revisionSourceCommentIds]
      : undefined,
    revisionSourceDiffReview: (item.revisionSourceDiffReview as SourceDiffReview | undefined) ?? null,
    revisionSourceDiffCommentIds: item.revisionSourceDiffCommentIds
      ? [...item.revisionSourceDiffCommentIds]
      : undefined,
    enqueuedAt: item.enqueuedAt,
    ...(item.agentMessage
      ? {
        agentMessage: true,
        originThread: userMessageOriginThread({ originThread: item.originThread }),
        originWake: userMessageOriginWake({ originWake: item.originWake }),
      }
      : {}),
  };
}

/** The queue entries the person wrote: the composer's preview and recall. */
export function isPersonQueueEntry(entry: { agentMessage?: boolean }): boolean {
  return entry.agentMessage !== true;
}

/**
 * The person's messages still on their way, oldest first: those sent and
 * awaiting the provider's echo, then those queued. The composer recalls them.
 */
export function personPendingMessages(threadId: string | null | undefined): string[] {
  return [...getFlushedForThread(threadId), ...getQueueForThread(threadId)]
    .filter(isPersonQueueEntry)
    .map((entry) => entry.message);
}

// ---- Test-only helpers -----------------------------------------------

/** Wipe every thread's queue + Zone 2. Production code uses
 * `clearForThread`; tests use this for fresh-fixture isolation.
 * Named to match the `resetForTest` convention in every other store
 * in this directory (threadStatuses.svelte.ts, threads.svelte.ts). */
export function __heldAnswerThreadsForTest(): number {
  return answersWhileHeld.size;
}

export function resetForTest(): void {
  queueByThread.reset();
  flushedByThread.reset();
  registeringByThread.reset();
  queueRevisionByThread.clear();
  answersWhileHeld.clear();
}
