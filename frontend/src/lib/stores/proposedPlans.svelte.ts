import type { Item, ProposedPlanComment } from '../types/models';
import { comparePlanItemPosition, latestProposedPlanItem } from '../utils/proposedPlan';
import { ListProposedPlanComments, ListThreadProposedPlans } from './bindings';
import { onItemUpsert } from './eventsItemStream';
import { onThreadHistoryInvalidated } from './threadIdentityInvalidation';
import { onWatchedThreadsComposed } from './watchedThreads';
import { itemsAreEqual } from './threadItems';
import { threadMachine } from './attachedBackends.svelte';
import { registerIdleCacheTrimmer } from '../utils/idleCacheTrim';
import { createRefreshScheduler, type RefreshScheduler } from '../utils/refreshScheduler';
import { createStore } from '../utils/store.svelte';
import type { BackendKey } from '../transport/backendKey';

const REFRESH_DEBOUNCE_MS = 100;
const REFRESH_MAX_WAIT_MS = 1_000;
const MAX_CACHED_THREADS = 64;
const MAX_CACHED_PLAN_COMMENTS = 32;
const MAX_CACHED_PLAN_MARKDOWN = 8;

interface ProposedPlanCacheEntry {
  items: Item[];
  fetchSeq: number;
  loaded: boolean;
}

interface ProposedPlanCommentCacheEntry {
  comments: ProposedPlanComment[];
  fetchSeq: number;
  loaded: boolean;
}

const store = createStore();
const cacheState = store.state<Record<string, ProposedPlanCacheEntry>>(() => ({}));
const entryAccess = new WeakMap<object, number>();
const entryInFlightUpserts = new WeakMap<ProposedPlanCacheEntry, Set<string>>();
const refreshSchedulers = store.collection(new Map<string, RefreshScheduler>());
const listenerRefCount = store.value(() => 0);
const cancelItemUpsert = store.value<(() => void) | null>(() => null);
const listenerThreadScopes = store.collection(new Set<() => string | null | undefined>());

const commentCacheState = store.state<Record<string, ProposedPlanCommentCacheEntry>>(() => ({}));
const commentMetaByKey = store.collection(new Map<string, { threadId: string; planItemId: string }>());
interface CachedPlanMarkdown {
  readonly version: string;
  readonly markdown: string;
}
const planMarkdownCache = store.collection(new Map<string, CachedPlanMarkdown>());

store.onReset(() => {
  for (const scheduler of refreshSchedulers.values()) {
    scheduler.dispose();
  }
  cancelItemUpsert.current?.();
});

export function hasLoadedThreadProposedPlans(threadId: string | null | undefined): boolean {
  if (!threadId) return false;
  return cacheState.current[threadId]?.loaded === true;
}

/**
 * Mark cached proposed-plan state as needing a fresh backend read on the next
 * mount/open (e.g. after a turn revert, transport gap, or unwatch). Keeps any
 * cached items visible until the refresh resolves.
 */
export function invalidateProposedPlansLoaded(
  target?: string | null | ((threadId: string) => boolean),
): void {
  if (typeof target === 'function') {
    for (const [threadId, entry] of Object.entries(cacheState.current)) {
      if (target(threadId)) entry.loaded = false;
    }
    return;
  }
  if (target) {
    const entry = cacheState.current[target];
    if (entry) entry.loaded = false;
    return;
  }
  for (const entry of Object.values(cacheState.current)) {
    entry.loaded = false;
  }
}

onWatchedThreadsComposed((watched) => {
  for (const [threadId, entry] of Object.entries(cacheState.current)) {
    if (!watched.has(threadId)) entry.loaded = false;
  }
});

onThreadHistoryInvalidated((owns) => {
  for (const [threadId, entry] of Object.entries(cacheState.current)) {
    if (owns(threadId)) entry.loaded = false;
  }
  for (const key of planMarkdownCache.keys()) {
    const sep = key.indexOf('\0');
    const threadId = sep === -1 ? key : key.slice(0, sep);
    if (owns(threadId)) planMarkdownCache.delete(key);
  }
});

export function getCachedPlanMarkdown(
  threadId: string | null | undefined,
  payloadId: string | null | undefined,
  version = '',
): string | null {
  if (!threadId || !payloadId) return null;
  const key = `${threadId}\0${payloadId}`;
  const hit = planMarkdownCache.get(key);
  if (hit === undefined) return null;
  if (hit.version !== version) {
    planMarkdownCache.delete(key);
    return null;
  }
  planMarkdownCache.delete(key);
  planMarkdownCache.set(key, hit);
  return hit.markdown;
}

export function setCachedPlanMarkdown(
  threadId: string,
  payloadId: string,
  markdown: string,
  version = '',
): void {
  const key = `${threadId}\0${payloadId}`;
  planMarkdownCache.delete(key);
  planMarkdownCache.set(key, { version, markdown });
  while (planMarkdownCache.size > MAX_CACHED_PLAN_MARKDOWN) {
    const oldest = planMarkdownCache.keys().next().value;
    if (oldest === undefined) break;
    planMarkdownCache.delete(oldest);
  }
}

function entryForThread(threadId: string): ProposedPlanCacheEntry {
  const cache = cacheState.current;
  if (!cache[threadId]) {
    cache[threadId] = {
      items: [],
      fetchSeq: 0,
      loaded: false,
    };
  }
  const entry = cache[threadId];
  entryAccess.set(entry, Date.now());
  return entry;
}

function commentCacheKey(threadId: string, planItemId: string): string {
  return `${threadId}:${planItemId}`;
}

function entryForPlanComments(threadId: string, planItemId: string): ProposedPlanCommentCacheEntry {
  const commentCache = commentCacheState.current;
  const key = commentCacheKey(threadId, planItemId);
  if (!commentCache[key]) {
    commentCache[key] = {
      comments: [],
      fetchSeq: 0,
      loaded: false,
    };
  }
  const entry = commentCache[key];
  commentMetaByKey.set(key, { threadId, planItemId });
  entryAccess.set(entry, Date.now());
  return entry;
}

function itemListsAreEqual(left: readonly Item[], right: readonly Item[]): boolean {
  if (left.length !== right.length) return false;
  for (let i = 0; i < left.length; i += 1) {
    const a = left[i];
    const b = right[i];
    if (!a || !b || !itemsAreEqual(a, b)) return false;
  }
  return true;
}

export function getThreadProposedPlans(threadId: string | null | undefined): Item[] {
  if (!threadId) return [];
  const entry = cacheState.current[threadId];
  if (!entry) return [];
  entryAccess.set(entry, Date.now());
  return entry.items;
}

export function getThreadCurrentProposedPlan(
  threadId: string | null | undefined,
): Item | null {
  return latestProposedPlanItem(threadId, getThreadProposedPlans(threadId));
}

export function getPlanComments(
  threadId: string | null | undefined,
  planItemId: string | null | undefined,
): ProposedPlanComment[] {
  if (!threadId || !planItemId) return [];
  const key = commentCacheKey(threadId, planItemId);
  const entry = commentCacheState.current[key];
  if (!entry) return [];
  entryAccess.set(entry, Date.now());
  return entry.comments;
}

function disposeRefreshScheduler(threadId: string): void {
  const scheduler = refreshSchedulers.get(threadId);
  if (scheduler === undefined) return;
  scheduler.dispose();
  refreshSchedulers.delete(threadId);
}

// Each call starts its own fetch and uses `fetchSeq` to discard stale
// resolutions. With both Composer and PlanSidebar registering refresh on
// thread-switch, the worst case is one redundant fetch per switch — the
// `fetchSeq` guard ensures the latest result wins.
export async function refreshThreadProposedPlans(threadId: string | null | undefined): Promise<void> {
  if (!threadId) return;
  const entry = entryForThread(threadId);
  const seq = entry.fetchSeq + 1;
  entry.fetchSeq = seq;
  const upsertedIds = new Set<string>();
  entryInFlightUpserts.set(entry, upsertedIds);
  try {
    const items = ((await ListThreadProposedPlans(threadId)) as Item[] | null) ?? [];
    if (cacheState.current[threadId] !== entry || entry.fetchSeq !== seq) return;
    const serverItems = items.filter((item) => item.threadId === threadId);
    const hadConcurrentUpsert = upsertedIds.size > 0;
    let nextItems: Item[];
    if (hadConcurrentUpsert) {
      // Preserve items upserted while the RPC was in flight without discarding
      // server-only plans, so sustained upsert streams never starve the list.
      const byId = new Map<string, Item>();
      for (const item of serverItems) byId.set(item.id, item);
      for (const local of entry.items) {
        if (upsertedIds.has(local.id)) {
          byId.set(local.id, local);
        }
      }
      nextItems = Array.from(byId.values()).sort(comparePlanItemPosition);
    } else {
      nextItems = serverItems;
    }
    if (!itemListsAreEqual(entry.items, nextItems)) {
      entry.items = nextItems;
    }
    if (!hadConcurrentUpsert) {
      entry.loaded = listenerRefCount.current > 0;
    }
    entryAccess.set(entry, Date.now());
    evictOldPlanCacheEntries();
  } catch (err) {
    if (cacheState.current[threadId] !== entry || entry.fetchSeq !== seq) return;
    console.error('proposedPlans: ListThreadProposedPlans failed:', err);
    // Same upsert-during-fetch guard: don't blank locally-observed items
    // because the RPC happened to fail.
    if (upsertedIds.size > 0) {
      entryAccess.set(entry, Date.now());
      return;
    }
    if (entry.items.length > 0) {
      entry.items = [];
    }
    entryAccess.set(entry, Date.now());
  } finally {
    if (entryInFlightUpserts.get(entry) === upsertedIds) {
      entryInFlightUpserts.delete(entry);
    }
  }
}

export async function refreshPlanComments(
  threadId: string | null | undefined,
  planItemId: string | null | undefined,
): Promise<void> {
  if (!threadId || !planItemId) return;
  const key = commentCacheKey(threadId, planItemId);
  const entry = entryForPlanComments(threadId, planItemId);
  const seq = entry.fetchSeq + 1;
  entry.fetchSeq = seq;
  try {
    const next = ((await ListProposedPlanComments(threadId, planItemId)) as ProposedPlanComment[] | null) ?? [];
    if (commentCacheState.current[key] !== entry || entry.fetchSeq !== seq) return;
    entry.comments = next;
    entry.loaded = true;
    entryAccess.set(entry, Date.now());
    evictOldPlanCommentCacheEntries();
  } catch (err) {
    if (commentCacheState.current[key] !== entry || entry.fetchSeq !== seq) return;
    console.error('proposedPlans: ListProposedPlanComments failed:', err);
    if (!entry.loaded) {
      entry.comments = [];
    }
    entry.loaded = true;
    entryAccess.set(entry, Date.now());
  }
}

/**
 * Re-read one plan's comment set after any client wrote to it, but only where
 * this client is already holding it.
 *
 * The "only where held" half is the point: `refreshPlanComments` creates a
 * cache entry, so reacting unconditionally would make every client hold a
 * comment list for every plan anyone commented on, on a channel that is
 * wildcard rather than thread-filtered.
 */
export async function resyncPlanComments(
  threadId: string | null | undefined,
  planItemId: string | null | undefined,
): Promise<void> {
  if (!threadId || !planItemId) return;
  if (!commentCacheState.current[commentCacheKey(threadId, planItemId)]) return;
  await refreshPlanComments(threadId, planItemId);
}

/**
 * Re-read every cached plan comment set belonging to `backend` after a
 * `review:comments-changed` transport gap.
 */
export async function resyncHeldPlanComments(backend: BackendKey): Promise<void> {
  const commentCache = commentCacheState.current;
  const targets = [...commentMetaByKey.entries()]
    .filter(([key, meta]) => Boolean(commentCache[key]) && threadMachine(meta.threadId, null) === backend)
    .map(([, meta]) => meta);
  await Promise.all(targets.map(({ threadId, planItemId }) => refreshPlanComments(threadId, planItemId)));
}

function activeListenerThreadIds(): Set<string> {
  const active = new Set<string>();
  for (const scope of listenerThreadScopes) {
    const id = scope();
    if (id) active.add(id);
  }
  return active;
}

function evictOldPlanCacheEntries(): void {
  const cache = cacheState.current;
  const entries = Object.entries(cache);
  if (entries.length <= MAX_CACHED_THREADS) return;
  const retainedThreadIds = activeListenerThreadIds();
  const evictionCandidates = entries
    .filter(([threadId]) => !retainedThreadIds.has(threadId))
    .sort(([, a], [, b]) => (entryAccess.get(a) ?? 0) - (entryAccess.get(b) ?? 0));
  for (const [threadId] of evictionCandidates.slice(0, entries.length - MAX_CACHED_THREADS)) {
    delete cache[threadId];
    disposeRefreshScheduler(threadId);
  }
}

function evictOldPlanCommentCacheEntries(): void {
  const commentCache = commentCacheState.current;
  const entries = Object.entries(commentCache);
  if (entries.length <= MAX_CACHED_PLAN_COMMENTS) return;
  const evictionCandidates = entries
    .sort(([, a], [, b]) => (entryAccess.get(a) ?? 0) - (entryAccess.get(b) ?? 0));
  for (const [key] of evictionCandidates.slice(0, entries.length - MAX_CACHED_PLAN_COMMENTS)) {
    delete commentCache[key];
    commentMetaByKey.delete(key);
  }
}

function upsertItemIntoCache(item: Item): boolean {
  const wasNewEntry = cacheState.current[item.threadId] === undefined;
  const entry = entryForThread(item.threadId);
  const existingIdx = entry.items.findIndex((e) => e.id === item.id);
  if (existingIdx >= 0) {
    const existing = entry.items[existingIdx];
    if (existing && itemsAreEqual(existing, item)) {
      return false;
    }
    const replaced = entry.items.slice();
    replaced[existingIdx] = item;
    replaced.sort(comparePlanItemPosition);
    entry.items = replaced;
  } else {
    entry.items = [...entry.items, item].sort(comparePlanItemPosition);
  }
  entryInFlightUpserts.get(entry)?.add(item.id);
  // Sync upserts can land for any thread the backend pushes events for,
  // including threads with no observer. Without this, the cache could grow
  // past MAX_CACHED_THREADS in a long-running session because eviction
  // otherwise only runs in refreshThreadProposedPlans's success branch.
  if (wasNewEntry) evictOldPlanCacheEntries();
  return true;
}

export function scheduleThreadProposedPlansRefresh(threadId: string | null | undefined): void {
  if (!threadId) return;
  let scheduler = refreshSchedulers.get(threadId);
  if (!scheduler) {
    scheduler = createRefreshScheduler({
      name: `proposedPlans:${threadId}`,
      delayMs: REFRESH_DEBOUNCE_MS,
      maxWaitMs: REFRESH_MAX_WAIT_MS,
      run: async () => {
        await refreshThreadProposedPlans(threadId);
      },
    });
    refreshSchedulers.set(threadId, scheduler);
  }
  scheduler.request();
}

// Module-level handler, NOT defined inside retainProposedPlanEventListener:
// the registration is a refcounted singleton that outlives individual
// retainers, and a callback created inside the retain call would close over
// the FIRST caller's `threadIdScope` argument forever — pinning that
// caller's component scope chain (and through it the pane's entire DOM
// tree) until the last release, long after that pane closed. Found via the
// DOM-retention probe (chatview-dom-retention.test.ts).
function handlePlanItemUpsert(item: Item): void {
  if (item.payloadKind !== 'proposed_plan' || item.parentId) return;
  // Synchronous insert ensures observers (PlanSidebar, Composer) see the
  // new plan immediately — without this, getThreadCurrentProposedPlan
  // returns stale data for ~100ms until the debounced refresh resolves.
  // That window forced PlanSidebar to read pane.items as a fallback,
  // which coupled it to chat streaming. See Composer.svelte / PlanSidebar.svelte.
  const changed = upsertItemIntoCache(item);
  if (!changed) return;
  if (listenerThreadScopes.size > 0) {
    let matched = false;
    for (const scope of listenerThreadScopes) {
      if (scope() === item.threadId) {
        matched = true;
        break;
      }
    }
    if (!matched) return;
  }
  scheduleThreadProposedPlansRefresh(item.threadId);
}

export function retainProposedPlanEventListener(threadIdScope?: () => string | null | undefined): () => void {
  listenerRefCount.current += 1;
  if (threadIdScope) {
    listenerThreadScopes.add(threadIdScope);
  }
  cancelItemUpsert.current ??= onItemUpsert(handlePlanItemUpsert);

  let released = false;
  return () => {
    if (released) return;
    released = true;
    if (threadIdScope) {
      listenerThreadScopes.delete(threadIdScope);
    }
    listenerRefCount.current -= 1;
    if (listenerRefCount.current > 0) return;
    cancelItemUpsert.current?.();
    cancelItemUpsert.current = null;
    for (const threadId of refreshSchedulers.keys()) {
      disposeRefreshScheduler(threadId);
    }
    for (const entry of Object.values(cacheState.current)) {
      entry.loaded = false;
    }
  };
}

/**
 * Test-only entry point that exercises the same sync-insert path used by the
 * onItemUpsert listener, without requiring the test to drive the event bus.
 * Production code MUST go through retainProposedPlanEventListener so the
 * cache stays the single source of truth.
 */
export function upsertProposedPlanForTests(item: Item): void {
  if (item.payloadKind !== 'proposed_plan' || item.parentId) return;
  upsertItemIntoCache(item);
}

/** Diagnostic accounting (memoryReport). */
export function proposedPlanCacheStats(): {
  threads: number;
  items: number;
  commentEntries: number;
  comments: number;
} {
  const cache = cacheState.current;
  const commentCache = commentCacheState.current;
  let items = 0;
  for (const entry of Object.values(cache)) items += entry.items.length;
  let comments = 0;
  const commentEntries = Object.values(commentCache);
  for (const entry of commentEntries) comments += entry.comments.length;
  return {
    threads: Object.keys(cache).length,
    items,
    commentEntries: commentEntries.length,
    comments,
  };
}

export function clearProposedPlansForThread(threadId: string): void {
  const cache = cacheState.current;
  const commentCache = commentCacheState.current;
  disposeRefreshScheduler(threadId);
  delete cache[threadId];
  for (const [key, meta] of commentMetaByKey) {
    if (meta.threadId !== threadId) continue;
    delete commentCache[key];
    commentMetaByKey.delete(key);
  }
  for (const key of planMarkdownCache.keys()) {
    const sep = key.indexOf('\0');
    const owner = sep === -1 ? key : key.slice(0, sep);
    if (owner === threadId) planMarkdownCache.delete(key);
  }
}

registerIdleCacheTrimmer(() => {
  const cache = cacheState.current;
  const commentCache = commentCacheState.current;
  const activeThreads = activeListenerThreadIds();
  for (const threadId of Object.keys(cache)) {
    if (activeThreads.has(threadId)) continue;
    delete cache[threadId];
  }
  for (const [threadId, scheduler] of refreshSchedulers) {
    if (activeThreads.has(threadId)) continue;
    scheduler.dispose();
    refreshSchedulers.delete(threadId);
  }
  for (const [key, meta] of commentMetaByKey) {
    if (activeThreads.has(meta.threadId)) continue;
    delete commentCache[key];
    commentMetaByKey.delete(key);
  }
  planMarkdownCache.clear();
});
