// Catalog answers and pushed rows both race the local list and mounted panes.
import type { Thread } from '../types/models';
import { followAssistantHandOffsInStash } from './companionStash';
import { ingestPanes, moveAssistantPanes } from './panes.svelte';
import { pendingLocalReadMarker } from './threadReadWrites';
import { getThreadById, getThreadLiveActivityAt, getThreads, replaceAllThreads } from './threads.svelte';

/**
 * Merge a backend/wire thread row with newer local state. Read markers,
 * latest-turn completion, and activity timestamps only move forward
 * locally (ChatView's read-mark effect patches lastReadAt ahead of the
 * debounced MarkThreadRead persist), so a row snapshotted before that
 * persist landed must not drag them backward. Explicit unread (0) still
 * wins. See mergeReadMarker.
 */
export function mergeThreadRowWithLocal(
  updated: Thread,
  // Batch callers (reconcileThreadRows) pass a prebuilt id → Thread index
  // so an n-row resync is O(n) instead of n linear getThreadById scans.
  cachedThread: Thread | undefined = getThreadById(updated.id),
): Thread {
  // The wire value is kept apart from the local ones: `lastReadAt` is the
  // one field where the two are not interchangeable, because explicit
  // unread is the SMALLEST value it takes. See mergeReadMarker.
  const localReadMarkers: number[] = [];
  const latestCompletions = [updated.latestTurnCompletedAt];
  // getThreadLiveActivityAt folds in the live streaming box, so a row
  // snapshotted before recent stream beats catches the durable
  // updatedAt up to the newest live bump here.
  const activityMarkers = [updated.updatedAt, getThreadLiveActivityAt(updated)];
  if (cachedThread?.lastReadAt !== undefined) {
    localReadMarkers.push(cachedThread.lastReadAt);
  }
  if (cachedThread?.latestTurnCompletedAt !== undefined) {
    latestCompletions.push(cachedThread.latestTurnCompletedAt);
  }
  if (cachedThread && Number.isFinite(cachedThread.updatedAt)) {
    activityMarkers.push(cachedThread.updatedAt);
  }

  for (const pane of ingestPanes()) {
    if (pane.threadId !== updated.id || !pane.thread) continue;
    if (pane.thread.lastReadAt !== undefined) {
      localReadMarkers.push(pane.thread.lastReadAt);
    }
    if (pane.thread.latestTurnCompletedAt !== undefined) {
      latestCompletions.push(pane.thread.latestTurnCompletedAt);
    }
    if (Number.isFinite(pane.thread.updatedAt)) {
      activityMarkers.push(pane.thread.updatedAt);
    }
  }

  const lastReadAt = mergeReadMarker(updated.id, updated.lastReadAt, localReadMarkers);
  const latestTurnCompletedAt = mergeLatestTurnCompletedAt(latestCompletions);
  const updatedAt = mergeLatestActivityAt(activityMarkers);
  return { ...updated, updatedAt, lastReadAt, latestTurnCompletedAt };
}

/**
 * Reconcile a thread row's read marker: the value the backend just sent
 * against the copies this page load is holding.
 *
 * Three rules, in order, and each one is a different question.
 *
 * 1. A read marker THIS page load is currently writing wins outright,
 *    value and all (`threadReadWrites.ts`). It is the newest thing that
 *    happened to the field and the backend has not answered for it yet,
 *    so no wire row can be later. This is the only rule that can return
 *    an explicit unread, and holding the claim is what earns it.
 * 2. Otherwise a wire 0 wins, because it IS the backend's answer and
 *    every local write has been settled by rule 1. Without this the
 *    field is forward-only and no client but the one that pressed the
 *    button ever sees a thread go unread.
 * 3. Otherwise the newest of everything defined. Local copies can lead
 *    the wire by a debounce interval, and a row snapshotted before the
 *    persist landed must not drag a read thread back to unread.
 *
 * Rule 3 used to be the whole function with "any 0 wins" bolted in front
 * of it, which made a cached 0 permanent: it was folded back into every
 * later merge and absorbed the timestamp another device's read
 * broadcast, for the life of the page.
 */
function mergeReadMarker(
  threadId: string,
  wireReadMarker: number | undefined,
  localReadMarkers: number[],
): number | undefined {
  const pending = pendingLocalReadMarker(threadId);
  if (pending.held) {
    return pending.lastReadAt;
  }
  if (wireReadMarker === 0) {
    return 0;
  }
  if (wireReadMarker === undefined && localReadMarkers.length === 0) {
    return undefined;
  }
  return Math.max(wireReadMarker ?? Number.NEGATIVE_INFINITY, ...localReadMarkers);
}

function mergeLatestTurnCompletedAt(completions: Array<number | undefined>): number | undefined {
  const definedCompletions = completions.filter((value): value is number => value !== undefined);
  if (definedCompletions.length === 0) {
    return undefined;
  }
  return Math.max(...definedCompletions);
}

function mergeLatestActivityAt(activityMarkers: Array<number | undefined>): number {
  const definedActivity = activityMarkers.filter((value): value is number =>
    value !== undefined && Number.isFinite(value));
  if (definedActivity.length === 0) return 0;
  return Math.max(...definedActivity);
}

/**
 * Commit a thread catalog answer. A snapshot races live local state in two
 * directions:
 *
 *   - its lastReadAt can predate the debounced MarkThreadRead persist for a
 *     read-mark the UI already applied, reverting a row the focused pane
 *     just cleared;
 *   - it can carry a completion (latestTurnCompletedAt) whose turn_completed
 *     event fell into a gap, which no pane ever saw.
 *
 * Rows therefore go through the same local-state merge as pushed
 * thread:updated rows, and panes showing a thread converge on the merged
 * copy. The pane fan-out is load-bearing: ChatView's read-mark effect keys
 * off pane.thread, so without it a gap-lost completion leaves the sidebar
 * "Completed" pill stuck on a thread the user is viewing.
 */
export function reconcileThreadRows(rows: Thread[]): void {
  const cachedById = new Map(getThreads().map((thread) => [thread.id, thread]));
  const merged = rows.map((row) => mergeThreadRowWithLocal(row, cachedById.get(row.id)));
  replaceAllThreads(merged);
  const mergedById = new Map(merged.map((thread) => [thread.id, thread]));
  // A pane or hidden companion that recorded a thread as an assistant's
  // current thread, while the list as stored (one current thread per
  // assistant) names another, missed the handoff frame that would have
  // moved it (lost, or sent while this client was away) and moves as that
  // frame would have. Its own record decides, not the list's row, which the
  // successor's listed frame already marks past. One opened on a past
  // thread recorded it as past and stays.
  const currentByAgent = new Map(getThreads().flatMap((thread) => (thread.agentId ? [[thread.agentId, thread] as const] : [])));
  const successorOf = (shown: Thread): Thread | undefined => {
    const current = shown.agentId ? currentByAgent.get(shown.agentId) : undefined;
    return current && current.id !== shown.id ? current : undefined;
  };
  const handedOff = new Map<string, Thread>();
  for (const pane of ingestPanes()) {
    if (!pane.threadId || !pane.thread) continue;
    const successor = successorOf(pane.thread);
    if (successor) handedOff.set(pane.threadId, successor);
    const row = mergedById.get(pane.threadId);
    if (row) pane.replaceThread(row);
  }
  followAssistantHandOffsInStash(successorOf);
  for (const [oldThreadId, successor] of handedOff) moveAssistantPanes(oldThreadId, successor);
}
