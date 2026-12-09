import { errString } from '../utils/errors';
import { GetThreadItemProjectionSource } from './bindings';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import { payloadVersionKey } from '../utils/payloadDataCache';
import { createStore } from '../utils/store.svelte';

/**
 * The client half of the wire projection's recovery route.
 *
 * The backend bounds what an item window carries (internal/itemwire):
 * values it removes are named by a marker on the row, and the complete
 * stored value stays one RPC away. This module is that RPC — bounded,
 * deduped, and deliberately NOT part of the row.
 *
 * ## Why the fetched value never goes back into the row
 *
 * A row is the shape the wire delivered. Merging a fetched patch into
 * `item.payloadMeta` would produce a fourth thing: a row that is neither
 * what the backend sent nor what it stores, carrying a marker that no
 * longer describes it. Three consequences make that a bug rather than a
 * convenience:
 *
 *  - The replica (IndexedDB) and the L1 window cache persist rows. A
 *    merged row written there is an elided row masquerading as a
 *    complete one — it would paint on a later cold open with no marker
 *    to tell the card its patch is partial, and nothing would fetch.
 *  - `reconcileItemWindow` preserves row identity with `===` so
 *    unchanged rows do not repaint. Rewriting rows on fetch would
 *    invalidate that identity and repaint the window.
 *  - The invariant the marker rests on — a row is elided if and only if
 *    it says so — survives only while nothing edits rows after arrival.
 *
 * So markers are render-time signals. The row keeps its marker for its
 * whole life, this cache holds the fetched value, and the component
 * composes the two at render. A cached-elided row and a
 * fetched-full-on-expand row therefore coexist without a merge: the row
 * is the same object in both cases, and only this cache differs.
 *
 * ## Bounds
 *
 * Keyed by (threadId, itemId, version) exactly like payloadDataCache, so
 * an item update invalidates cleanly. Bytes-aware LRU rather than an
 * entry count, evicted per thread on switch/close/delete alongside the
 * highlight spans. Nothing here is persisted.
 */

/**
 * ~2 MB of recovered field text. An entry is one item's stored
 * `payloadMeta` plus its preview spans — single-digit KB for the diff
 * rows that reach this path — so this holds a few hundred expanded
 * cards, well past any thread's visible working set, while bounding the
 * heap if a reader expands their way through a long session.
 */
export const ITEM_PROJECTION_SOURCE_MAX_BYTES = 2 * 1024 * 1024;
const ITEM_PROJECTION_SOURCE_MAX_ENTRIES = 512;
const ITEM_PROJECTION_ERROR_FLOOR_BYTES = 64;

export interface ItemProjectionSource {
  /** Complete stored `items.meta`. Empty when the row had none. */
  meta: string;
  /** Complete stored `payloadMeta`, previews and all. */
  payloadMeta: string;
  /** Complete stored `payloads.preview_spans`. */
  payloadPreviewSpans: string;
}

export interface ItemProjectionSourceState {
  readonly source: ItemProjectionSource | null;
  readonly loading: boolean;
  readonly error: string | null;
}

const IDLE_STATE: ItemProjectionSourceState = Object.freeze({ source: null, loading: false, error: null });
const LOADING_STATE: ItemProjectionSourceState = Object.freeze({ source: null, loading: true, error: null });

interface SourceEntry {
  /** What readers see for this entry; one frozen object per stored value. */
  state: ItemProjectionSourceState;
  bytes: number;
}

const store = createStore();
const entries = store.collection(new Map<string, SourceEntry>());
// Active fetches track whether their thread was cleared while in flight so a
// late response or rejection never repopulates an abandoned entry.
const inFlight = store.collection(new Map<string, { cleared: boolean }>());
const retainedCounts = store.collection(new Map<string, number>());
// Keys whose owning thread was cleared (pane switch/close) while another pane
// still retained them; dropped immediately once the last holder releases.
const evictOnRelease = store.collection(new Set<string>());

/**
 * Reactivity: one signal per key holds what `readItemProjectionSource`
 * returns, so a landed fetch, release, trim or clear wakes only the cards
 * reading that key. A key with neither an entry nor a fetch has no box.
 */
const signals = createKeyedSignalRegistry<ItemProjectionSourceState>(IDLE_STATE);

store.onReset(() => {
  // A fetch still out at reset settles into a cleared, unretained key.
  for (const pending of inFlight.values()) pending.cleared = true;
  signals.reset();
});

/** Publish `key`'s state after its entry or fetch changed. */
function publish(key: string): void {
  const entry = entries.get(key);
  if (entry) signals.set(key, entry.state);
  else if (inFlight.has(key)) signals.set(key, LOADING_STATE);
  else signals.drop(key);
}

function sourceKey(threadId: string, itemId: string, version: unknown): string {
  return JSON.stringify([threadId, itemId, payloadVersionKey(version)]);
}

function threadPrefix(threadId: string): string {
  const encoded = JSON.stringify([threadId]);
  return `${encoded.slice(0, -1)},`;
}

function evictUnretained(
  maxEntries: number,
  maxBytes: number,
  preserveKey?: string,
): void {
  let unretainedCount = 0;
  let unretainedBytes = 0;
  for (const [k, e] of entries) {
    if ((retainedCounts.get(k) ?? 0) === 0) {
      unretainedCount += 1;
      unretainedBytes += e.bytes;
    }
  }
  for (const [candidate, entry] of entries) {
    if (unretainedCount <= maxEntries && unretainedBytes <= maxBytes) break;
    if (candidate === preserveKey) continue;
    if ((retainedCounts.get(candidate) ?? 0) > 0) continue;
    entries.delete(candidate);
    evictOnRelease.delete(candidate);
    publish(candidate);
    unretainedCount -= 1;
    unretainedBytes -= entry.bytes;
  }
}

function storeEntry(key: string, source: ItemProjectionSource | null, error: string | null): void {
  entries.delete(key);
  const bytes = source
    ? source.meta.length + source.payloadMeta.length + source.payloadPreviewSpans.length
    : Math.max(ITEM_PROJECTION_ERROR_FLOOR_BYTES, error?.length ?? ITEM_PROJECTION_ERROR_FLOOR_BYTES);
  // Drop an unretained entry that exceeds the reusable byte budget so it does
  // not flush every warm entry; keep it while actively retained by an open
  // card and reclaim it once the last holder releases.
  if (bytes > ITEM_PROJECTION_SOURCE_MAX_BYTES && (retainedCounts.get(key) ?? 0) === 0) {
    publish(key);
    return;
  }
  entries.set(key, { state: Object.freeze({ source, loading: false, error }), bytes });
  publish(key);
  evictUnretained(ITEM_PROJECTION_SOURCE_MAX_ENTRIES, ITEM_PROJECTION_SOURCE_MAX_BYTES, key);
}

/**
 * Retain a recovered projection-source entry while a mounted/expanded card is
 * displaying it so normal LRU inserts, idle trims, and sibling-pane switches
 * never evict visible content out from under the reader. Returns an idempotent
 * release function.
 */
export function retainItemProjectionSource(
  threadId: string,
  itemId: string,
  version: unknown,
): () => void {
  if (!threadId || !itemId) return () => {};
  const key = sourceKey(threadId, itemId, version);
  retainedCounts.set(key, (retainedCounts.get(key) ?? 0) + 1);
  let released = false;
  return () => {
    if (released) return;
    released = true;
    const next = (retainedCounts.get(key) ?? 0) - 1;
    if (next > 0) {
      retainedCounts.set(key, next);
      return;
    }
    retainedCounts.delete(key);
    const current = entries.get(key);
    if (evictOnRelease.delete(key) || (current && current.bytes > ITEM_PROJECTION_SOURCE_MAX_BYTES)) {
      if (current) {
        entries.delete(key);
        publish(key);
      }
    }
    evictUnretained(ITEM_PROJECTION_SOURCE_MAX_ENTRIES, ITEM_PROJECTION_SOURCE_MAX_BYTES);
  };
}

/** Drop cold unretained projection-source entries on idle/hide. */
export function trimItemProjectionSources(
  maxEntries = 64,
  maxBytes = 512 * 1024,
): void {
  evictUnretained(Math.max(0, maxEntries), Math.max(0, maxBytes));
}

/**
 * Read what is known about one item's stored fields. Tracks this key only,
 * so a caller inside a `$derived` re-evaluates when its own fetch lands or
 * its entry goes; never starts one itself. The returned object is stable
 * while the key's state is unchanged.
 */
export function readItemProjectionSource(
  threadId: string,
  itemId: string,
  version: unknown,
): ItemProjectionSourceState {
  const key = sourceKey(threadId, itemId, version);
  const state = signals.get(key);
  const entry = entries.get(key);
  if (entry) {
    // LRU touch.
    entries.delete(key);
    entries.set(key, entry);
  }
  return state;
}

/**
 * Fetch the stored fields for one item unless they are already cached,
 * already failing, or already in flight.
 *
 * Called from a card's expand, never from its mount: a collapsed card
 * renders nothing the projection removed, so fetching on arrival would
 * spend on the wire exactly what the projection just saved.
 */
export function requestItemProjectionSource(
  threadId: string,
  itemId: string,
  version: unknown,
): void {
  startItemProjectionSourceRequest(threadId, itemId, version, false);
}

function startItemProjectionSourceRequest(
  threadId: string,
  itemId: string,
  version: unknown,
  initialCleared: boolean,
): void {
  if (!threadId || !itemId) return;
  const key = sourceKey(threadId, itemId, version);
  if (entries.has(key) || inFlight.has(key)) return;
  const pending = { cleared: initialCleared };
  inFlight.set(key, pending);
  publish(key);
  void (async () => {
    try {
      const result = (await GetThreadItemProjectionSource(threadId, itemId)) as {
        meta?: string;
        payloadMeta?: string;
        payloadPreviewSpans?: string;
      } | null;
      inFlight.delete(key);
      if (pending.cleared && (retainedCounts.get(key) ?? 0) === 0) {
        publish(key);
        return;
      }
      storeEntry(key, {
        meta: result?.meta ?? '',
        payloadMeta: result?.payloadMeta ?? '',
        payloadPreviewSpans: result?.payloadPreviewSpans ?? '',
      }, null);
      if (pending.cleared) evictOnRelease.add(key);
    } catch (err) {
      inFlight.delete(key);
      if (pending.cleared && (retainedCounts.get(key) ?? 0) === 0) {
        publish(key);
        return;
      }
      // Cached as a failure rather than left absent, so an expanded card
      // shows the error and its retry instead of re-firing the same
      // failing call on every repaint.
      storeEntry(key, null, errString(err));
      if (pending.cleared) evictOnRelease.add(key);
    }
  })();
}

/** Drop a cached failure so the next request re-fetches. */
export function retryItemProjectionSource(
  threadId: string,
  itemId: string,
  version: unknown,
): void {
  const key = sourceKey(threadId, itemId, version);
  const entry = entries.get(key);
  if (!entry || entry.state.error === null) return;
  const wasCleared = evictOnRelease.delete(key);
  entries.delete(key);
  // The request below publishes LOADING_STATE for the key.
  startItemProjectionSourceRequest(threadId, itemId, version, wasCleared);
}

/**
 * Drop everything recovered for `threadId`. Called wherever the
 * highlight spans are dropped — pane switch, pane close, thread delete —
 * because both are render-time caches for rows the pane no longer shows.
 */
export function clearItemProjectionSourcesForThread(threadId: string): void {
  const prefix = threadPrefix(threadId);
  for (const [key, pending] of inFlight) {
    if (key.startsWith(prefix)) pending.cleared = true;
  }
  for (const key of entries.keys()) {
    if (!key.startsWith(prefix)) continue;
    if ((retainedCounts.get(key) ?? 0) > 0) {
      evictOnRelease.add(key);
      continue;
    }
    entries.delete(key);
    evictOnRelease.delete(key);
    publish(key);
  }
}
