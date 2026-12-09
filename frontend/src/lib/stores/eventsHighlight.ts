// highlight:live and highlight:diff_seed event domain: backend-pushed syntax
// spans for streaming code fences and persisted diffs. Fan-in target of
// events.ts's setupEventListeners.
//
// Pushes only land once the origin proves it speaks this page's span
// schema; a push that fails the check or names a thread this client does
// not know is dropped, and its consumers recover through the highlight RPC
// (live code also through its sequence numbers: liveCodeSpans.svelte.ts).
// A fence's first live push carries no spans, so it lands at once.
import {
  applyLiveCode,
  resyncLiveCodeRows,
  retainLiveCodeThreads,
  stopLiveCodeFence,
  type HighlightLiveCodeEvent,
} from './liveCodeSpans.svelte';
import {
  seedPayloadPatchSpans,
  type PatchSpanSeedWire,
} from './diffSpanCache.svelte';
import { ensureSyntaxClassNames, syntaxClassNamesReady } from './syntaxSpans';
import { getThreadById } from './threads.svelte';
import type { EventOrigin } from '../transport/handle';
import { assertHighlightSource, provenHighlightSource, requireHighlightSchema } from './highlightService';
import { HOME_BACKEND } from '../transport/backendKey';
import { backendKeyForOrigin } from '../transport/backends';
import { onClientLeaseChange } from '../transport/lease';
import { onBackendRecovery } from './transportRecovery';
import { onWatchedThreadsComposed } from './watchedThreads';
import { wailsEventOn } from './wailsEvents';
import { createAnimationFrameBatcher } from '../utils/animationFrameBatcher';
import { createStore } from '../utils/store.svelte';

export type { HighlightLiveCodeEvent };

const HIGHLIGHT_LIVE_FLUSH_MAX_DELAY_MS = 50;
const highlightLiveBatcher = createAnimationFrameBatcher('highlight-live-flush', 'dom-update');

interface QueuedHighlightLive {
  readonly evt: HighlightLiveCodeEvent;
  readonly origin: EventOrigin | undefined;
}

const store = createStore();
const pendingHighlightLive = store.value<QueuedHighlightLive[]>(() => []);
// Cancels the flush frame requested for the queue.
const highlightLiveFrame = store.value<(() => void) | null>(() => null);
// Cancels the fallback timer that flushes the queue if frames stall.
const highlightLiveTimer = store.value<(() => void) | null>(() => null);
const highlightLiveDueAt = store.value(() => 0);

function onHighlightLiveFallbackTimer(): void {
  highlightLiveTimer.current = null;
  if (highlightLiveDueAt.current === 0 || pendingHighlightLive.current.length === 0) {
    highlightLiveDueAt.current = 0;
    return;
  }
  const remaining = highlightLiveDueAt.current - Date.now();
  if (remaining > 0) {
    highlightLiveTimer.current = store.lifetime.timeout(onHighlightLiveFallbackTimer, remaining);
    return;
  }
  flushPendingHighlightLive();
}

function requestHighlightLiveFrame(): () => void {
  if (typeof requestAnimationFrame !== 'function') return store.lifetime.timeout(flushPendingHighlightLive, 0);
  const handle = highlightLiveBatcher.request(flushPendingHighlightLive);
  return () => highlightLiveBatcher.cancel(handle);
}

function cancelHighlightLiveSchedule(clearTimer = false): void {
  highlightLiveFrame.current?.();
  highlightLiveFrame.current = null;
  highlightLiveDueAt.current = 0;
  if (clearTimer) {
    highlightLiveTimer.current?.();
    highlightLiveTimer.current = null;
  }
}

/**
 * Drains queued wire `highlight:live` pushes. Called from the rAF batcher and
 * ahead of `flushItemEventQueue` so a fence's first push still lands before its
 * text delta without flushing Svelte mid-frame on WebSocket receipt.
 */
export function flushPendingHighlightLive(): void {
  cancelHighlightLiveSchedule();
  if (pendingHighlightLive.current.length === 0) return;
  const batch = pendingHighlightLive.current;
  pendingHighlightLive.current = [];
  for (let i = 0; i < batch.length; i++) {
    applyHighlightLive(batch[i].evt, batch[i].origin);
  }
}

function enqueueHighlightLive(evt: HighlightLiveCodeEvent, origin?: EventOrigin): void {
  pendingHighlightLive.current.push({ evt, origin });
  if (highlightLiveFrame.current !== null) return;
  highlightLiveFrame.current = requestHighlightLiveFrame();
  highlightLiveDueAt.current = Date.now() + HIGHLIGHT_LIVE_FLUSH_MAX_DELAY_MS;
  if (highlightLiveTimer.current === null) {
    highlightLiveTimer.current = store.lifetime.timeout(onHighlightLiveFallbackTimer, HIGHLIGHT_LIVE_FLUSH_MAX_DELAY_MS);
  }
}

/** Wire payload of `highlight:diff_seed` (Go: HighlightDiffSeedEvent):
 * patch-aligned spans for a just-persisted inline-diff tool result's
 * preview files, keyed for the diff span cache. */
export interface HighlightDiffSeedEvent {
  threadId: string;
  files: PatchSpanSeedWire[] | null;
}

function isCount(value: unknown): value is number {
  return Number.isInteger(value) && (value as number) >= 0;
}

function validLiveCodeEvent(evt: HighlightLiveCodeEvent): boolean {
  if (!evt || typeof evt.threadId !== 'string' || !evt.threadId || typeof evt.itemId !== 'string' || !evt.itemId) {
    return false;
  }
  if (!isCount(evt.fence) || !isCount(evt.from) || !isCount(evt.seq) || evt.seq === 0) return false;
  if (typeof evt.lang !== 'string' || typeof evt.final !== 'boolean') return false;
  if (evt.contentKey !== undefined && typeof evt.contentKey !== 'string') return false;
  if (evt.head !== undefined && typeof evt.head !== 'string') return false;
  const hashes = evt.lineHashes ?? [];
  const lines = evt.lines ?? [];
  return Array.isArray(hashes) && Array.isArray(lines) && hashes.length === lines.length;
}

export function applyHighlightLive(evt: HighlightLiveCodeEvent, origin?: EventOrigin): void {
  if (!validLiveCodeEvent(evt) || !getThreadById(evt.threadId)) return;
  const backend = backendKeyForOrigin(origin?.backendId ?? '');
  // A fence's first push precedes its text and names no span class: it
  // applies at once, so the fence's hosts wait for spans instead of
  // requesting them. Later pushes apply at once when the origin's schema is
  // already proven. Pushes that wait resume in arrival order, all before the
  // next event: they wait on the same promises, which settle together.
  const firstPush = evt.seq === 1 && (evt.lines ?? []).every((line) => !line.r?.length);
  if (firstPush || (syntaxClassNamesReady() && provenHighlightSource(backend))) {
    applyLiveCode(evt, backend);
    return;
  }
  void requireHighlightSchema(backend)
    .then(async (source) => {
      await ensureSyntaxClassNames();
      assertHighlightSource(source);
      if (getThreadById(evt.threadId)) applyLiveCode(evt, backend);
    })
    .catch((error) => {
      console.warn('events: live code span ingest failed', error);
      // The fence's later pushes build on this one; its hosts request spans.
      stopLiveCodeFence(evt.threadId, evt.itemId, evt.fence);
    });
}

/**
 * Subscribes live code spans and the moments their pushes may have been
 * lost: a replayed reconnect and a return from a background lease withhold
 * or drop frames without a gap on this ephemeral channel, so the rows ask
 * for keyframes; a thread leaving the watched set takes its rows along.
 */
export function setupHighlightLiveEvents(): () => void {
  const offLive = wailsEventOn('highlight:live', enqueueHighlightLive);
  const offRecovery = onBackendRecovery((backend, phase) => {
    if (phase === 'complete') {
      flushPendingHighlightLive();
      resyncLiveCodeRows(backend);
    }
  });
  const offLease = onClientLeaseChange((state) => {
    if (state === 'active') {
      flushPendingHighlightLive();
      resyncLiveCodeRows();
    }
  });
  const offWatched = onWatchedThreadsComposed((watched) => {
    if (pendingHighlightLive.current.length > 0) {
      pendingHighlightLive.current = pendingHighlightLive.current.filter((q) => watched.has(q.evt.threadId));
      if (pendingHighlightLive.current.length === 0) cancelHighlightLiveSchedule();
    }
    retainLiveCodeThreads(watched);
  });
  return () => {
    offLive();
    offRecovery();
    offLease();
    offWatched();
    cancelHighlightLiveSchedule(true);
    pendingHighlightLive.current = [];
  };
}

export function applyHighlightDiffSeed(evt: HighlightDiffSeedEvent, origin?: EventOrigin): void {
  if (!evt || !Array.isArray(evt.files)) return;
  // Only seed threads this client currently knows: thread deletion
  // removes the row from the store in the same pass that evicts the
  // diff span cache (threads.svelte.ts removeThread), so a seed whose
  // worker outraced the backend's delete (span write succeeded, thread
  // gone before the emit) lands here AFTER cleanup and must not
  // re-register entries for it. A live seed always originates from an
  // active turn on a known thread; a seed racing boot before the
  // thread list hydrates just misses and the RPC path covers.
  if (!getThreadById(evt.threadId ?? '')) return;
  // The push usually races the diff card's own HighlightPatch request;
  // whichever lands first inserts, the other is a no-op or an
  // identical overwrite — colors paint at the earlier of the two.
  // Ingest is best-effort by contract (it never rejects).
  void requireHighlightSchema(origin?.backendId ?? HOME_BACKEND)
    .then((source) => {
      assertHighlightSource(source);
      if (getThreadById(evt.threadId ?? '')) return seedPayloadPatchSpans(evt.threadId ?? '', evt.files);
    })
    .catch((error) => console.warn('events: highlight diff seed ingest failed', error));
}
