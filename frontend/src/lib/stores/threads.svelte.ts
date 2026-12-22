import { computerCatalogWriter } from './computerCatalogWriter';
import { computerCatalog, retainUnavailableComputerRows, type CatalogPart, type ComputerRows } from './computerRows';
import { fnv1a64, formatFnv1a64 } from '../utils/fnv1a';
import {
  captureThreadCatalogGuard,
  currentThreadRow,
  noteThread,
  onThreadOwnershipChanged,
  threadBackend,
  threadGroupBackend,
} from '../transport/entityIndex';
import type { Thread } from '../types/models';
import { clearPayloadCacheForThread } from '../utils/payloadDataCache';
import { clearPersistedScope } from './reviewPaneScope';
import { forgetThreadRowFrames } from './threadRowFrames';
import { clearProposedPlansForThread } from './proposedPlans.svelte';
import { clearActiveDiffReviewSourceForThread } from './diffReviewComments.svelte';
import { owesRead } from '../utils/threadStatusPill';
import { isDraftPlaceholderId } from '../utils/draftPlaceholderId';
import { clearThreadScrollSnapshot } from '../utils/threadScrollSnapshots';
import { clearThreadSizePriors } from '../utils/virtual/priors';
import { evictDiffSpansForThread } from './diffSpanCache.svelte';
import { clearItemProjectionSourcesForThread } from './itemProjectionSource.svelte';
import { MarkThreadReadShown, MarkThreadsRead, MarkThreadUnread, SyncThreadsCatalog } from './bindings';
import { dropActivityRailUiPrefs, dropLiveTodoUiPrefs } from './liveTodoState.svelte';
import { threadItemCache } from './threadItemCache';
import { removeReplicaWindow } from '../replica';
import {
  getReplicaThreadsSync, hasReplicaThreadsSyncCandidate, invalidateReplicaCatalog,
} from '../replica/session';
import { MAX_CATALOG_ROWS, type ThreadsCatalogSyncMeta } from '../replica/catalog';
import { getBackendIdentity } from '../transport/backendIdentity';

import { forgetLiveUsageSnapshot } from './threadContextWindow';
import { clearThreadStatus } from './threadStatuses.svelte';
import { forgetThreadWorkerSummary } from './threadWorkerSummaries.svelte';
import { forgetAddressFocusForThread } from './browserAddressFocus.svelte';
import { forgetQueueForThread } from './sendQueue.svelte';
import { notifyStandingAgentEnded } from './standingAgentEnded';
import { releaseThreadTerminalState } from './terminalStore.svelte';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import { getPinnedBackend, onBackendDetached, withBackendTarget } from '../transport/backends';
import { threadOwner } from '../transport/threadOwner';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { claimLocalReadMarker, forgetLocalReadMarker, withLocalReadMarker } from './threadReadWrites';
import { threadReplyRow, threadRowFrameMark, threadRowFramedSince } from './threadRowFrames';
import { settleCatalogAnswers } from './catalogLoad.svelte';
import { createStore } from '../utils/store.svelte';
import { MARK_THREADS_READ_LIMIT } from '../generated/storeConstants';
import { threadScopeGrant } from '../transport/entityScopes';
import { pageGrantsKnown, pageGrantsKnownTracked, type EntityScopeGrant } from '../transport/scopes';

type ThreadReadStatePatch = Partial<Pick<Thread, 'lastReadAt' | 'hasIncompleteTurn' | 'hasFailedTurn'>>;

// Rows are values: a change replaces the row and the array, never writes
// into either. The array is therefore held raw. A deep proxy would add a
// trap call to every field read of every row, and each thread event reads
// all of them several times (lookups by id, the row transform, the catalog
// write).
const store = createStore();
const threads = store.raw<readonly Thread[]>(() => []);
// The rows this store made. A row from outside is copied on its way in: a
// caller may hand over a pane's reactive row, and the store's copy must
// neither be that proxy nor change when the pane writes to it. The list is
// the store's own array for the same reason.
const owned = new WeakSet<Thread>();
// Maps an exact, untouched server Thread row object to its server-computed
// digest for its backend/generation. Local mutations, threadRowMerge overrides,
// and past-assistant rewrites create new row objects that automatically fall
// out of this map so local overrides are never stamped with server digests
// while untouched rows still carry their digests across reloads.
interface ServerRowMeta {
  readonly backend: BackendKey;
  readonly generation: string;
  readonly digest: string;
}
const serverRowMeta = new WeakMap<Thread, ServerRowMeta>();

function storeThreads(rows: readonly Thread[]): void {
  const next = rows.slice();
  for (let i = 0; i < next.length; i++) {
    if (owned.has(next[i])) continue;
    const row = { ...next[i] };
    const meta = serverRowMeta.get(next[i]);
    if (meta) serverRowMeta.set(row, meta);
    // Development and test builds reject a write into a stored row.
    if (import.meta.env.DEV) Object.freeze(row);
    owned.add(row);
    next[i] = row;
  }
  threads.current = import.meta.env.DEV ? Object.freeze(next) : next;
}

// Every write to the list passes here except dropThreadsForDetachedBackend,
// so a thread that stops being an assistant's current thread in this list
// (handed off, archived, deleted, or replaced by a row without the mark)
// takes its agent-only state with it. A computer detaching keeps that
// state: its assistants are still assistants.
function setThreads(rows: readonly Thread[]): void {
  const before = threads.current;
  storeThreads(oneCurrentThreadPerAssistant(before, rows));
  for (const row of before) {
    if (!row.agentId) continue;
    if (assistantCurrentThread(row.agentId)?.id === row.id) continue;
    // The wakes store reads this one, so it listens rather than being called.
    notifyStandingAgentEnded(row.id);
  }
}
// Track whether we already consulted IDB once for a backend in this page
// session so subsequent catalog rounds never re-open or block on IDB.
const replicaSyncHydrated = store.collection(new Set<BackendKey>());

const catalogWriter = computerCatalogWriter(
  'threads',
  () => threads.current as Thread[],
  setThreads,
  (row) => threadBackend(row.id),
  {
    rowsAreValues: true,
    syncMeta: (backend, storedRows): ThreadsCatalogSyncMeta | null => {
      const generation = getBackendIdentity(backend).generation;
      if (!generation || storedRows.length === 0) return null;
      const rowDigests: Record<string, string> = {};
      let matchedCount = 0;
      for (const row of storedRows) {
        const meta = serverRowMeta.get(row);
        if (meta && meta.backend === backend && meta.generation === generation) {
          rowDigests[row.id] = meta.digest;
          matchedCount += 1;
        }
      }
      return matchedCount > 0 ? { rowDigests } : null;
    },
  },
);

/**
 * An assistant has one current thread. A handoff lists the new thread
 * before the old one leaves, so a write that holds two current threads of
 * one assistant keeps the one that was not current before (the newest when
 * both are new) and holds the other as the past thread it now is.
 */
function oneCurrentThreadPerAssistant(before: readonly Thread[], rows: readonly Thread[]): readonly Thread[] {
  let current: Map<string, Thread> | null = null;
  let duplicated = false;
  for (const row of rows) {
    if (!row.agentId) continue;
    current ??= new Map();
    const held = current.get(row.agentId);
    if (held === undefined) {
      current.set(row.agentId, row);
      continue;
    }
    duplicated = true;
    const wasCurrent = (t: Thread) => before.some((b) => b.id === t.id && b.agentId === t.agentId);
    const heldWas = wasCurrent(held);
    if (heldWas !== wasCurrent(row) ? heldWas : row.createdAt > held.createdAt) current.set(row.agentId, row);
  }
  if (!duplicated) return rows;
  return rows.map((row) => (row.agentId && current!.get(row.agentId) !== row
    ? pastAssistantThread(row)
    : row));
}

function pastAssistantThread(row: Thread): Thread {
  return { ...row, agentId: undefined, pastAgentId: row.agentId };
}

// Ownership changes before the destination's row is applied. Fence the
// former owner's offline snapshot and rewrite it without the moved row;
// otherwise removing the destination could expose the old offline snapshot.
// In-flight catalog reads (including fresh/delta reconstructions and held
// groups) are fenced by `captureThreadCatalogGuard` on `computerCatalog`.
onThreadOwnershipChanged((id, previousBackend) => {
  forgetLocalReadMarker(id);
  dropOwedRead(id);
  invalidateReplicaCatalog(previousBackend, 'threads');
  catalogWriter.changed(previousBackend);
});

// Live-activity bumps arrive on every streaming flush (tens per second
// while a turn runs). They are FIELD patches, not membership or order
// changes, so they live in a per-thread box and the `threads` array
// signal stays silent for them. Rewriting the array here was the
// per-beat trigger for the sidebar's animated each-blocks: every flush
// re-derived every project's thread tree and svelte's FLIP measure pass
// then forced synchronous layout twice per visible row (2026-08-26,
// perf-investigation REFERENCE.md). Readers that need the live value —
// tree sort, time labels, project ranking, the row-sync merge — read
// through getThreadLiveActivityAt; the durable row catches up on the
// next full row sync.
const liveActivityAt = createKeyedSignalRegistry<number>(0);
store.onReset(() => liveActivityAt.reset());

export function getThreads(): readonly Thread[] {
  return threads.current;
}

type ThreadsSyncWire = {
  status?: string;
  threads?: Thread[];
  rowDigests?: Record<string, string>;
  orderedIds?: string[];
};

/** Matches Go `computeThreadCatalogDigests` (FNV-1a 64-bit over ASCII `id:digest\n`). */
function catalogOrderDigest(
  rows: readonly Thread[],
  digests: Readonly<Record<string, string>>,
): string {
  let input = '';
  for (const row of rows) {
    input += `${row.id}:${digests[row.id]}\n`;
  }
  return formatFnv1a64(fnv1a64(input));
}

async function listThreadRows(): Promise<Thread[]> {
  const backend: BackendKey = getPinnedBackend() ?? HOME_BACKEND;
  const initialGeneration = getBackendIdentity(backend).generation;
  let baseRows: Thread[] = [];
  let knownDigests: Record<string, string> = {};
  const heldById = new Map<string, Thread>();
  let allBaseRowsHaveDigest = true;

  for (const row of threads.current) {
    if (threadBackend(row.id) !== backend) continue;
    baseRows.push(row);
    const meta = serverRowMeta.get(row);
    if (meta && meta.backend === backend && (!initialGeneration || meta.generation === initialGeneration)) {
      knownDigests[row.id] = meta.digest;
      heldById.set(row.id, row);
    } else {
      allBaseRowsHaveDigest = false;
    }
  }

  if (heldById.size === 0 && !replicaSyncHydrated.has(backend) && hasReplicaThreadsSyncCandidate(backend)) {
    replicaSyncHydrated.add(backend);
    const durable = await getReplicaThreadsSync(backend);
    if (durable && (!initialGeneration || durable.generation === initialGeneration)) {
      baseRows = durable.rows;
      knownDigests = {};
      allBaseRowsHaveDigest = durable.rows.length > 0;
      for (const row of durable.rows) {
        const rh = durable.rowDigests[row.id];
        if (rh) {
          knownDigests[row.id] = rh;
          heldById.set(row.id, row);
        } else {
          allBaseRowsHaveDigest = false;
        }
      }
    }
  }

  if (heldById.size > MAX_CATALOG_ROWS) {
    knownDigests = {};
    heldById.clear();
    allBaseRowsHaveDigest = false;
  }

  const haveDigest = allBaseRowsHaveDigest && baseRows.length > 0 && heldById.size === baseRows.length
    ? catalogOrderDigest(baseRows, knownDigests)
    : '';
  const syncRequest = (digest: string, digests: Record<string, string>) =>
    withBackendTarget(backend, () => SyncThreadsCatalog({ haveDigest: digest, knownDigests: digests })) as Promise<ThreadsSyncWire | null>;

  let res = await syncRequest(haveDigest, knownDigests);
  const liveGeneration = getBackendIdentity(backend).generation;
  const sameLineage = !initialGeneration || !liveGeneration || initialGeneration === liveGeneration;

  let resolvedRows: Thread[] | null = null;
  let resolvedDigests: Record<string, string> = {};

  if (res?.status === 'fresh') {
    if (haveDigest !== '' && sameLineage) {
      resolvedRows = baseRows.slice();
      resolvedDigests = knownDigests;
    } else {
      res = await syncRequest('', {});
    }
  }

  if (resolvedRows === null && res?.status === 'delta') {
    if (heldById.size > 0 && sameLineage && Array.isArray(res.orderedIds)) {
      const changedById = new Map<string, Thread>();
      for (const row of res.threads ?? []) changedById.set(row.id, row);
      const merged: Thread[] = [];
      const nextDigests: Record<string, string> = {};
      const seen = new Set<string>();
      let valid = true;
      for (const id of res.orderedIds) {
        if (seen.has(id)) { valid = false; break; }
        seen.add(id);
        const changed = changedById.get(id);
        if (changed) {
          merged.push(changed);
          const rh = res.rowDigests?.[id];
          if (rh) nextDigests[id] = rh;
        } else {
          const held = heldById.get(id);
          if (!held) { valid = false; break; }
          merged.push(held);
          if (knownDigests[id]) nextDigests[id] = knownDigests[id];
        }
      }
      if (valid) {
        resolvedRows = merged;
        resolvedDigests = nextDigests;
      } else {
        res = await syncRequest('', {});
      }
    } else {
      res = await syncRequest('', {});
    }
  }

  if (resolvedRows === null) {
    if (res?.status !== 'full' || (res.threads != null && !Array.isArray(res.threads))) {
      throw new Error(`Unexpected SyncThreadsCatalog status: ${res?.status ?? 'empty'}`);
    }
    // Go encodes empty slices/maps with omitempty, so a valid empty full
    // catalog omits `threads` and `rowDigests` on the wire.
    resolvedRows = Array.isArray(res.threads) ? res.threads.slice() : [];
    resolvedDigests = res.rowDigests && typeof res.rowDigests === 'object' ? { ...res.rowDigests } : {};
  }

  if (liveGeneration) {
    for (const row of resolvedRows) {
      const rh = resolvedDigests[row.id];
      if (rh) serverRowMeta.set(row, { backend, generation: liveGeneration, digest: rh });
    }
  }
  return resolvedRows;
}

function noteThreadRow(row: Thread, backend: BackendKey): void {
  noteThread(row.id, backend, row.ownershipEpoch ?? 0);
}

function threadRowOwner(row: Thread): BackendKey | undefined {
  return threadBackend(row.id);
}

/**
 * The thread list a commit of `result` would leave: every answered
 * computer's rows, every other attached computer's kept rows, each thread
 * once and only from its current owner.
 */
export function threadRowsWith(result: ComputerRows<Thread>): Thread[] {
  return currentRows(retainUnavailableComputerRows(threads.current, result, threadRowOwner));
}

/**
 * How the thread catalog is read from each computer and committed. The
 * sidebar reads it only beside the groups that gather these rows and the
 * projects they hang from, as one round (./sidebarCatalogs.ts).
 */
export function threadCatalogPart(reconcile: (rows: Thread[]) => void): CatalogPart<Thread> {
  return {
    read: listThreadRows,
    note: noteThreadRow,
    commit(result) {
      // On-time, late and retried answers all merge with newer local state.
      reconcile(threadRowsWith(result));
      settleCatalogAnswers('threads', result.answered);
    },
    catalog: computerCatalog('threads', captureThreadCatalogGuard),
    admit: currentThreadRow,
  };
}

function currentRows(rows: Thread[]): Thread[] {
  const seen = new Set<string>();
  return rows.filter((row) => {
    if (!currentThreadRow(row) || seen.has(row.id)) return false;
    seen.add(row.id);
    return true;
  });
}

/**
 * Wholesale registry replacement for catalog answers. The caller owns the
 * merge policy — rows must already be reconciled against local state
 * (see threadRowMerge.reconcileThreadRows); this setter stays dumb so
 * that policy lives in one place. It writes no replica record: an answer
 * alone is no tree, and the round that answers all three catalogs writes the
 * tree (./sidebarCatalogs.ts).
 */
export function replaceAllThreads(rows: Thread[]): void {
  setThreads(rows);
  // Callers hand rows already reconciled against local state (including
  // the live-activity box, via mergeThreadRowWithLocal), so the boxes'
  // content is folded into the rows and stale entries can go.
  liveActivityAt.reset();
}

// Listing an assistant's successor also makes the previous thread past.
// Journal both changes together. A stale read can land before the old
// thread leaves, when the live list already names the successor.
function writeListedThread(thread: Thread, position: 'first' | 'keep'): void {
  catalogWriter.mutate(threadBackend(thread.id), (rows) => {
    const next: Thread[] = [];
    let replaced = false;
    for (const row of rows) {
      if (row.id === thread.id) {
        if (position === 'keep') {
          next.push(thread);
          replaced = true;
        }
        continue;
      }
      next.push(thread.agentId && row.agentId === thread.agentId ? pastAssistantThread(row) : row);
    }
    if (!replaced) next.unshift(thread);
    return next;
  });
}

export function prependThread(thread: Thread): void {
  writeListedThread(thread, 'first');
}

/** A listed frame replaces the row in place, prepending it when absent. */
export function listThread(thread: Thread): void {
  writeListedThread(thread, 'keep');
}

/**
 * The row left the sidebar but the thread still exists (an `emptied`
 * frame): only the catalog entry goes. Panes showing it, and the per-thread
 * state they use, stay; `removeThread` is for a thread that is gone.
 */
export function unlistThread(id: string): void {
  dropThreadRow(id);
}

// Take the row out of the catalog of the computer it is noted under, or
// home's for a row never noted, which is where the catalog writer files such
// a row.
function dropThreadRow(id: string): void {
  const backend = threadBackend(id) ?? HOME_BACKEND;
  invalidateReplicaCatalog(backend, 'threads');
  catalogWriter.mutate(backend, (rows) => rows.filter((t) => t.id !== id));
}

/**
 * `prependThread` for a row an RPC returned, from a call started at `mark`
 * (threadRowFrameMark): a thread:updated frame that arrived during the call
 * (the new row's `listed` echo, a later write) is kept over the reply
 * (threadRowFrames.ts). Returns the row the sidebar now holds.
 */
export function prependThreadReply(reply: Thread, mark: number): Thread {
  const held = getThreadById(reply.id);
  const row = threadReplyRow(reply, mark, held) ?? held ?? reply;
  prependThread(row);
  return row;
}

type ThreadDropReason = 'archived' | 'deleted' | 'detached';
type ThreadDropObserver = (id: string, reason: ThreadDropReason) => void;

// The subscribing stores own their registrations across a threads restart.
// Each observer runs at one point: live signals go before cache eviction,
// removal observers after it. Detaching only drops live state.
type ThreadDropPhase = 'live' | 'removed';
const dropObservers = store.registryCell<Record<ThreadDropPhase, readonly ThreadDropObserver[]>>(() => ({
  live: [],
  removed: [],
}));

export function onThreadDrop(phase: ThreadDropPhase, observer: ThreadDropObserver): () => void {
  const observers = dropObservers.current;
  observers[phase] = [...observers[phase], observer];
  return () => { observers[phase] = observers[phase].filter((existing) => existing !== observer); };
}

function dropLiveThreadState(id: string, reason: ThreadDropReason): void {
  liveActivityAt.drop(id);
  clearThreadStatus(id);
  forgetQueueForThread(id);
  for (const observer of dropObservers.current.live) observer(id, reason);
  dropLiveTodoUiPrefs(id);
  dropActivityRailUiPrefs(id);
}

function removeThreadInternal(id: string, reason: 'archived' | 'deleted'): void {
  dropThreadRow(id);
  dropLiveThreadState(id, reason);
  // Symmetric eviction so a deleted thread doesn't leave a multi-MB
  // snapshot wedged in the LRU and so a fork-then-delete-then-fork
  // pattern can't surface stale items if a generated id ever recurs.
  threadItemCache.evict(id);
  // Durable counterpart of the same eviction: a deleted thread must not
  // leave a paintable window (or a stamp claiming one) behind in
  // IndexedDB, where it would outlive the process.
  void removeReplicaWindow(id);
  clearThreadScrollSnapshot(id);
  clearThreadSizePriors(id);
  evictDiffSpansForThread(id);
  clearItemProjectionSourcesForThread(id);
  clearPayloadCacheForThread(id);
  forgetAddressFocusForThread(id);
  if (reason === 'deleted') {
    // Durable review scope/base-branch preferences, whole-row frame tracking,
    // and worker summary watermarks survive archive and unarchive.
    clearPersistedScope(id);
    forgetThreadRowFrames(id);
    forgetThreadWorkerSummary(id);
    dropOwedRead(id);
  }
  clearProposedPlansForThread(id);
  clearActiveDiffReviewSourceForThread(id);
  forgetLiveUsageSnapshot(id);
  releaseThreadTerminalState(id);
  for (const observer of dropObservers.current.removed) observer(id, reason);
}

/**
 * Remove an archived or unlisted thread from the active catalog while keeping
 * durable per-thread preferences (review scope, base branch, row frame stamps)
 * intact for unarchive.
 */
export function removeThread(id: string): void {
  removeThreadInternal(id, 'archived');
}

/**
 * Remove a permanently deleted thread from the active catalog and discard all
 * durable per-thread preferences and frame bookkeeping.
 */
export function removeDeletedThread(id: string): void {
  removeThreadInternal(id, 'deleted');
}

export function updateThreadTitle(id: string, title: string): void {
  catalogWriter.mutate(threadBackend(id), (rows) => rows.map((t) => t.id === id ? { ...t, title } : t));
}

export function updateThreadModel(id: string, model: string): void {
  catalogWriter.mutate(threadBackend(id), (rows) => rows.map((t) => t.id === id ? { ...t, model } : t));
}

export function replaceThread(thread: Thread): void {
  catalogWriter.mutate(threadBackend(thread.id), (rows) => rows.map((t) => t.id === thread.id ? thread : t));
}

/**
 * Bump a cached thread's activity timestamp when a live provider event
 * proves the backend touched it. Returns the current cached row so callers
 * can reconcile project-level projections without re-scanning the list.
 */
export function touchThreadActivity(id: string, updatedAt: number): Thread | undefined {
  if (!id || !Number.isFinite(updatedAt)) return undefined;
  const existing = getThreadById(id);
  if (existing === undefined) return undefined;

  if (getThreadLiveActivityAt(existing) < updatedAt) {
    liveActivityAt.set(id, updatedAt);
  }
  return existing;
}

/**
 * The thread's newest activity timestamp: the durable row value or the
 * live streaming bump, whichever is ahead. Reactive on the per-thread
 * box, so a reader wakes only for its own thread's beats.
 */
export function getThreadLiveActivityAt(thread: Pick<Thread, 'id' | 'updatedAt'>): number {
  return Math.max(thread.updatedAt ?? 0, liveActivityAt.get(thread.id));
}

/**
 * Patches local sidebar read state immediately after a MarkThreadRead /
 * MarkThreadUnread request. `hasIncompleteTurn` and `hasFailedTurn` are
 * included because Interrupted and Failed are also unseen read-state;
 * opening the thread clears them before the next catalog read.
 */
export function updateThreadReadState(
  id: string,
  patch: ThreadReadStatePatch,
): void {
  catalogWriter.mutate(threadBackend(id), (rows) => rows.map((t) =>
    t.id === id ? { ...t, ...patch } : t,
  ));
}

/**
 * Patches the thread's lastReadAt locally so the sidebar reflects a
 * Mark-read / Mark-unread action immediately, without waiting for the
 * next catalog read. `undefined` encodes "never tracked";
 * explicit unread uses `0`.
 */
export function updateThreadLastRead(id: string, lastReadAt: number | undefined): void {
  updateThreadReadState(id, { lastReadAt });
}

/**
 * Persist the read this client just applied locally. `lastReadAt` is the
 * local marker it patched, which the claim holds; `shownAt` is the newest
 * time the pane held, which the thread's computer stamps through and no
 * further (MarkThreadReadShown). The two differ when a forced read keeps a
 * marker ahead of its target: a claim at the target would merge a row that
 * arrives mid-call down to it.
 *
 * The RPC and the claim are one call because they have to be: the claim
 * is what tells `mergeThreadRowWithLocal` that a row arriving mid-flight
 * from another client's mark-unread is older than what this page did,
 * and a caller that could make the write without it would reintroduce
 * exactly the merge the claim exists to settle.
 *
 * Fire-and-forget by contract — a failed read stamp is a sidebar pill
 * that lingers, not something to interrupt anyone over — so the caller
 * gets the promise and the rejection is logged here.
 */
export function markThreadRead(id: string, lastReadAt: number, shownAt: number): Promise<void> {
  // A lookup that throws (two computers claiming the thread) is the
  // rejection logged below, never a throw out of this call: callers count
  // a read in flight until the promise settles.
  let write: Promise<void>;
  try {
    // Pinned to the thread's owner as the route names it now, so a
    // computer without MarkThreadReadShown gets its MarkThreadRead
    // fallback, not whichever computer the route names when the refusal
    // returns. An owner not known yet is left to the route.
    const owner = threadOwner(id);
    const send = () => (owner === undefined
      ? MarkThreadReadShown(id, shownAt)
      : withBackendTarget(owner, () => MarkThreadReadShown(id, shownAt)));
    // A marker of 0 is a never-tracked thread's baseline, which patches
    // nothing locally, so there is no local write for a claim to protect.
    write = lastReadAt > 0 ? withLocalReadMarker(id, lastReadAt, send) : send();
  } catch (err) {
    write = Promise.reject(err);
  }
  return write
    .catch((err) => {
      console.error('Failed to mark thread read:', err);
    });
}

/**
 * A read this client earned and owes the thread's computer
 * (persistThreadRead), one per thread.
 */
interface OwedRead {
  projectId: string | undefined;
  /** The newest local marker earned; the claim markThreadRead holds is at it. */
  readAt: number;
  /** The newest time a pane held when it earned a read; the stamp never passes it. */
  shownAt: number;
  /** A read earned since the last write was sent. */
  owed: boolean;
  inFlight: boolean;
  /** Ends the wait for a grant that has not answered. */
  stopGrantWait: (() => void) | null;
}

const owedReads = store.collection(new Map<string, OwedRead>());
store.onReset(() => {
  for (const entry of owedReads.values()) entry.stopGrantWait?.();
});

/**
 * Persist a read the pane earned (components/chat/ChatView.svelte), after
 * it has patched the read locally.
 *
 * The queue is the thread's, not the pane's, so a read is never lost to
 * the pane that earned it switching thread or closing. One write per
 * thread is in flight at a time; reads earned meanwhile become one more
 * write when it settles. A burst of settles on the active thread therefore
 * sends at most two writes, and the pane needs no debounce. A read on a
 * computer whose grant has not answered waits for the answer; a refused
 * grant (a view-only device) keeps the read local. A read owed to a
 * computer the thread moves away from, or one that is detached, is
 * dropped (dropOwedRead), so it is never replayed to the new owner; so is
 * one owed to a thread that is deleted.
 */
export function persistThreadRead(id: string, readAt: number, shownAt: number, projectId?: string): void {
  // A new thread's placeholder has no row to stamp.
  if (isDraftPlaceholderId(id)) return;
  let entry = owedReads.get(id);
  if (!entry) {
    entry = { projectId, readAt, shownAt, owed: true, inFlight: false, stopGrantWait: null };
    owedReads.set(id, entry);
  } else {
    entry.projectId = projectId ?? entry.projectId;
    // Only a read still owed takes the newer of the two. An entry owing
    // nothing (a write in flight, or a read Mark unread dropped) holds an
    // earlier read's times, which this read must not inherit.
    entry.readAt = entry.owed ? Math.max(entry.readAt, readAt) : readAt;
    entry.shownAt = entry.owed ? Math.max(entry.shownAt, shownAt) : shownAt;
    entry.owed = true;
  }
  sendOwedRead(id, entry);
}

// This screen marks the thread unread: a read it earned earlier and has
// not sent would undo that, so it is dropped. A write already in flight
// keeps its slot, so a read earned after the unread still queues behind it.
function forgetUnsentRead(id: string): void {
  const entry = owedReads.get(id);
  if (!entry) return;
  entry.stopGrantWait?.();
  entry.owed = false;
  if (!entry.inFlight) owedReads.delete(id);
}

// The thread moved to another computer, its computer was detached, or it
// was deleted: what it owed goes with it, grant wait included.
function dropOwedRead(id: string): void {
  const entry = owedReads.get(id);
  if (!entry) return;
  entry.stopGrantWait?.();
  owedReads.delete(id);
}

// Before the bootstrap manifest has spoken, every answer is a placeholder,
// and read outside a reactive context it would never be revisited. The
// grant wait passes `tracked`, so its effect re-runs when the manifest
// answers; it and the send then agree, and the wait never re-arms itself.
function owedReadGrant(id: string, entry: OwedRead, tracked = false): EntityScopeGrant {
  const known = tracked ? pageGrantsKnownTracked() : pageGrantsKnown();
  return known ? threadScopeGrant('threads:operate', id, entry.projectId) : 'pending';
}

function sendOwedRead(id: string, entry: OwedRead): void {
  if (owedReads.get(id) !== entry || entry.inFlight || !entry.owed) return;
  const grant = owedReadGrant(id, entry);
  if (grant !== 'granted' && grant !== 'refused') {
    waitForReadGrant(id, entry);
    return;
  }
  entry.stopGrantWait?.();
  if (grant === 'refused') {
    owedReads.delete(id);
    return;
  }
  entry.owed = false;
  entry.inFlight = true;
  void markThreadRead(id, entry.readAt, entry.shownAt).finally(() => {
    entry.inFlight = false;
    if (entry.owed) sendOwedRead(id, entry);
    else if (owedReads.get(id) === entry) owedReads.delete(id);
  });
}

// The grant answers through scope reactivity, so the wait is an effect
// root that lives only until it does.
function waitForReadGrant(id: string, entry: OwedRead): void {
  if (entry.stopGrantWait) return;
  const stop = $effect.root(() => {
    $effect(() => {
      const grant = owedReadGrant(id, entry, true);
      if (grant === 'pending' || grant === 'unrouted') return;
      queueMicrotask(() => {
        if (entry.stopGrantWait !== release) return;
        release();
        sendOwedRead(id, entry);
      });
    });
  });
  const release = (): void => {
    if (entry.stopGrantWait === release) entry.stopGrantWait = null;
    stop();
  };
  entry.stopGrantWait = release;
}

/** The most threads one MarkThreadsRead call takes (store.MarkThreadsReadLimit). */
export { MARK_THREADS_READ_LIMIT };

/**
 * Mark All Read on an agent row or a group (docs/specs/standing-agents.md
 * ruling 31): MarkThreadsRead on the computer that holds the threads, for
 * every one with something to read, in calls of at most
 * MARK_THREADS_READ_LIMIT. Each read marker is claimed at the stamp this
 * client expects for the length of the calls, and the rows each call
 * changed are reconciled through threadReplyRow, so a frame that arrived
 * meanwhile is not undone. Throws the first call's failure after the rest
 * have run.
 */
export async function markThreadsRead(threads: readonly Thread[]): Promise<void> {
  const owed = threads.filter((thread) =>
    owesRead(thread) || thread.hasFailedTurn || thread.hasIncompleteTurn);
  if (owed.length === 0) return;
  const now = Date.now();
  const releases = owed.map((thread) =>
    claimLocalReadMarker(thread.id, Math.max(now, thread.latestTurnCompletedAt ?? 0, thread.attention?.at ?? 0)));
  try {
    const mark = threadRowFrameMark();
    const backend = threadBackend(owed[0].id) ?? HOME_BACKEND;
    const rows: Thread[] = [];
    let failure: unknown = null;
    for (let start = 0; start < owed.length; start += MARK_THREADS_READ_LIMIT) {
      const ids = owed.slice(start, start + MARK_THREADS_READ_LIMIT).map((thread) => thread.id);
      try {
        rows.push(...((await withBackendTarget(backend, () => MarkThreadsRead(ids))) ?? []) as Thread[]);
      } catch (err) {
        failure ??= err;
      }
    }
    for (const reply of rows) {
      const row = threadReplyRow(reply, mark, getThreadById(reply.id));
      if (row === null) continue;
      updateThreadReadState(row.id, {
        lastReadAt: row.lastReadAt,
        hasIncompleteTurn: row.hasIncompleteTurn,
        hasFailedTurn: row.hasFailedTurn,
      });
    }
    if (failure !== null) throw failure;
  } finally {
    for (const release of releases) release();
  }
}

/**
 * Mark a thread unread and patch the local row to match.
 *
 * Explicit unread is persisted as epoch 0; `undefined` means "never
 * tracked" and is deliberately read as read, for rows that predate the
 * column. The claim spans the RPC AND the local patch, because the
 * window a wire row can land in covers both halves — 0 is the smallest
 * value the field takes, so nothing downstream can tell it from a stale
 * one on the numbers alone.
 */
export async function markThreadUnread(id: string): Promise<void> {
  forgetUnsentRead(id);
  await withLocalReadMarker(id, 0, async () => {
    await MarkThreadUnread(id);
    updateThreadLastRead(id, 0);
  });
}

/**
 * Patches the complete pin state in one array replacement so a group move or
 * unpin cannot expose a transient mismatched pinnedAt / pinGroup pair.
 */
export function updateThreadPinState(
  id: string,
  pinnedAt: number | undefined,
  pinGroup: number | undefined,
  // threadRowFrameMark() taken before the pin RPC this answers: a whole-row
  // frame since then already carries a pin at least as new (threadRowFrames.ts).
  mark: number,
): void {
  if (threadRowFramedSince(id, mark)) return;
  catalogWriter.mutate(threadBackend(id), (rows) => rows.map((t) =>
    t.id === id ? { ...t, pinnedAt, pinGroup } : t,
  ));
}

/**
 * Reconcile the rows SetThreadGroup or SetThreadPlacement returned: every
 * thread the call touched. Only the four fields those RPCs
 * own are patched: a full row swap would drag lastReadAt /
 * latestTurnCompletedAt backwards past a local read-mark the debounced
 * persist has not landed yet (the reason mergeThreadRowWithLocal exists).
 * The backend also emits thread:updated `replace` for each row, which is
 * what reaches the panes; this is the instant-feedback half.
 */
export function updateThreadGroupState(
  replied: readonly Thread[],
  // threadRowFrameMark() taken before the SetThreadGroup call: a row a
  // whole-row frame has carried since is newer than the reply's.
  mark: number,
): void {
  const rows = replied.filter((row) => !threadRowFramedSince(row.id, mark));
  if (rows.length === 0) return;
  const byId = new Map(rows.map((row) => [row.id, row] as const));
  catalogWriter.mutate(rows.map((row) => threadBackend(row.id)), (current) => current.map((t) => {
    const row = byId.get(t.id);
    if (row === undefined) return t;
    return { ...t, groupId: row.groupId, placement: row.placement, pinnedAt: row.pinnedAt, pinGroup: row.pinGroup };
  }));
}

export function withoutThreadGroup(thread: Thread): Thread {
  return { ...thread, groupId: undefined, placement: 'standalone', pinnedAt: undefined, pinGroup: undefined };
}

/**
 * Drop a deleted group's membership from every cached row. A thread leaving
 * a group leaves its pin behind, so the pin goes with it, matching what
 * DeleteThreadGroup writes. The backend's per-member thread:updated frames
 * carry the same values; this is the instant-feedback half.
 */
export function clearThreadGroupMembership(groupId: string): void {
  if (!groupId) return;
  // A group's members live on the group's computer; a read of it in flight
  // may carry members this client has not listed yet.
  const backends = [threadGroupBackend(groupId), ...threads.current.filter((t) => t.groupId === groupId).map((t) => threadBackend(t.id))];
  catalogWriter.mutate(backends, (rows) => rows.map((t) => t.groupId === groupId
    ? withoutThreadGroup(t)
    : t));
}

/**
 * Drop every row a detached backend owned.
 *
 * NOT `removeThread`: these threads were not deleted, they merely stopped
 * being reachable from this client, so nothing durable is evicted here.
 * What has to go is the ROW, because the entity index has already forgotten
 * which machine it came from and every call about it would resolve to the
 * page's own backend from now on. A row nobody can route is worse than no
 * row: it looks live and answers wrong.
 *
 * The ids arrive in the detach payload rather than being read back from
 * the index, which is what makes this ordering-free
 * (`transport/backends.ts`, `BackendDetachment`).
 */
export function dropThreadsForDetachedBackend(ids: readonly string[]): void {
  if (ids.length === 0) return;
  // Every indexed thread, listed or not: live state can be held for a
  // thread that only a pane, a search or a snapshot named.
  for (const id of ids) {
    dropLiveThreadState(id, 'detached');
    releaseThreadTerminalState(id);
    dropOwedRead(id);
  }
  const gone = new Set(ids);
  const kept = threads.current.filter((t) => !gone.has(t.id));
  if (kept.length !== threads.current.length) storeThreads(kept);
}

onBackendDetached(({ backendId, threadIds }) => {
  replicaSyncHydrated.delete(backendId);
  dropThreadsForDetachedBackend(threadIds);
});

/**
 * Returns the thread with the given id, or undefined if the sidebar doesn't
 * currently track it (e.g. archived parent not in the filtered view).
 */
export function getThreadById(id: string): Thread | undefined {
  return threadIndex().byId.get(id);
}

/** The listed current thread of the assistant with this id, if any. */
export function assistantCurrentThread(agentId: string): Thread | undefined {
  return threadIndex().currentByAgent.get(agentId);
}

// The list by thread id and by assistant, for lookups made per event.
// Every write replaces the list's array, so the index is rebuilt on the
// first lookup after one. Reading `threads` keeps a reactive caller
// subscribed to the list, as the scan it replaces did.
// Written by readers, which can run inside a $derived, so not reactive.
const indexedRows = store.value<readonly Thread[] | null>(() => null);
const indexes = store.value(() => ({ byId: new Map<string, Thread>(), currentByAgent: new Map<string, Thread>() }));
function threadIndex(): typeof indexes.current {
  const rows = threads.current;
  if (rows === indexedRows.current) return indexes.current;
  const byId = new Map<string, Thread>();
  const currentByAgent = new Map<string, Thread>();
  for (const row of rows) {
    byId.set(row.id, row);
    if (row.agentId && !currentByAgent.has(row.agentId)) currentByAgent.set(row.agentId, row);
  }
  indexedRows.current = rows;
  indexes.current = { byId, currentByAgent };
  return indexes.current;
}

const wiring = store.wiring((life) => {
  life.add(catalogWriter.installSource());
});

/** Makes this store where the catalog writer reads the thread rows: wired at boot by stores/wireAppStores.ts. */
export function wireThreads(): () => void {
  return wiring();
}
