// Send-queue mirror event domain: applying the backend's authoritative
// per-thread queue snapshots (state changed / flushed / restored) onto the
// frontend's Zone 1 send-queue store. Fan-in target of events.ts's
// setupEventListeners.
import {
  applyFlushedLifecycle,
  getFlushedForThread,
  flushMarkAt,
  markItemsFlushed,
  noteQueueFrame,
  queueItemFromWire,
  removeRestoredQueueItems,
  replaceQueueForThread,
  type FlushedLifecycle,
} from './sendQueue.svelte';
import { applySettledFrame, applySettlementToFlush } from './flushSettlement';
import type {
  QueueFlushedItem,
  QueuedItem as WireQueuedItem,
} from '../generated/eventContracts';
import { ingestPanes } from './panes.svelte';
import { getComposerDraftForPane } from './composerDraftRegistry.svelte';
import { applySendsPendingFrame } from './threadStatuses.svelte';
import { applyItemStreamEvent } from './eventsItemStream';
import type { BackendKey } from '../transport/backendKey';

export interface QueueStateChangedPayload {
  threadId: string;
  items: WireQueuedItem[] | null;
}

export interface QueueFlushedPayload {
  threadId: string;
  items: QueueFlushedItem[] | null;
}

/** `provider:sends_pending`: whether the thread holds a message the
 * provider has not echoed yet. Reaches every client, pane or not. */
export interface SendsPendingPayload {
  threadId: string;
  pending: boolean;
  /** The newest `provider:queue_flushed` sequence the answer saw. Absent
   * from a backend that does not report it. */
  flushedThrough?: number;
}

export interface QueueRestoredPayload {
  threadId: string;
  reason: string;
  queueItemIds?: string[] | null;
  userItemIds?: string[] | null;
}

/** `provider:command_lifecycle` — the provider's delivery ack for a
 * message AO wrote to its stdin. Claude-only and CLI-version-dependent;
 * a session that never emits these leaves Zone 2 exactly as it was
 * before this channel existed. */
export interface CommandLifecyclePayload {
  threadId: string;
  commandUuid: string;
  userItemId?: string;
  state: string;
  delivery?: string;
}

function isFlushedLifecycleState(value: string): value is FlushedLifecycle['state'] {
  return value === 'queued'
    || value === 'started'
    || value === 'completed'
    || value === 'cancelled'
    || value === 'discarded';
}

function asFlushedDelivery(value: string | undefined): FlushedLifecycle['delivery'] {
  return value === 'mid_turn' || value === 'new_turn' ? value : undefined;
}

export function applyCommandLifecycle(evt: CommandLifecyclePayload | undefined): void {
  if (!evt || !evt.threadId || !evt.state || !isFlushedLifecycleState(evt.state)) return;
  // No userItemId means the backend could not correlate the ack to a row
  // (a uuid from a previous process, or one it never registered). There
  // is nothing to attach it to, and guessing would attach it to the
  // wrong message.
  if (!evt.userItemId) return;
  applyFlushedLifecycle(evt.threadId, evt.userItemId, {
    state: evt.state,
    delivery: asFlushedDelivery(evt.delivery),
  });
}

export function applyQueueStateChanged(evt: QueueStateChangedPayload | undefined): void {
  if (!evt || !evt.threadId) return;
  const items = (evt.items ?? []).map(queueItemFromWire);
  replaceQueueForThread(evt.threadId, items);
  noteQueueFrame(evt.threadId);
  for (const pane of ingestPanes()) {
    if (pane.threadId !== evt.threadId) continue;
    for (const item of items) pane.confirmSend(evt.threadId, item.sendId);
  }
}

// `backend` and `sequence` place the frame in its stream, which is what a
// later answer that nothing is pending settles it by.
export function applyQueueFlushed(
  evt: QueueFlushedPayload | null | undefined,
  backend?: BackendKey,
  sequence?: number,
): void {
  if (!evt || !evt.threadId || !evt.items || evt.items.length === 0) return;
  const mark = backend === undefined ? undefined : flushMarkAt(backend, sequence);
  markItemsFlushed(evt.threadId, evt.items, mark);
  if (mark) applySettlementToFlush(evt.threadId, mark);
  for (const pane of ingestPanes()) {
    if (pane.threadId !== evt.threadId) continue;
    for (const item of evt.items) {
      pane.confirmSend(evt.threadId, item.sendId);
    }
    // The row can already be on screen when this frame lands: the eager
    // quiet persist emits `queue_flushed` before its `item_event`, but a
    // replay off the event ring re-delivers the frame long after the row
    // mounted. `markItemsFlushed` adds unconditionally (it cannot know),
    // and the pane takes back what it renders — in this same synchronous
    // handler, so Zone 2 and the timeline are never both showing it.
    pane.syncRenderedFlushRows();
  }
}

export function applyQueueRestored(evt: QueueRestoredPayload | undefined): void {
  if (!evt || !evt.threadId) return;
  for (const item of getFlushedForThread(evt.threadId)) {
    if (!item.sendId || !(evt.queueItemIds?.includes(item.queueItemId) || evt.userItemIds?.includes(item.userItemId))) continue;
    for (const pane of ingestPanes()) {
      if (pane.threadId === evt.threadId) pane.cancelSendConfirmation(item.sendId);
    }
  }
  removeRestoredQueueItems(evt.threadId, {
    queueItemIds: evt.queueItemIds ?? [],
    userItemIds: evt.userItemIds ?? [],
  });
  // The backend deleted these rows when it restored their content to the
  // draft. Their removal joins the item stream, behind an upsert of the
  // same row that is still waiting for the render flush.
  for (const itemId of evt.userItemIds ?? []) {
    applyItemStreamEvent({ action: 'remove', threadId: evt.threadId, itemId });
  }
  for (const pane of ingestPanes()) {
    if (pane.threadId !== evt.threadId) continue;
    const draft = getComposerDraftForPane(pane.paneId);
    if (draft) {
      void draft.reloadFromBackend(evt.threadId);
    }
  }
}

// A gap marker on the channel arrives here too, with no payload: its
// sequence is what orders RegisterQueueItem's answers after the loss.
export function applySendsPendingEvent(
  evt: SendsPendingPayload | null | undefined,
  backend: BackendKey,
  sequence: number | undefined,
): void {
  // Before the status ordering, which drops a frame older than a
  // RegisterQueueItem answer: what a frame settles stays settled.
  if (evt?.threadId && !evt.pending) applySettledFrame(evt.threadId, backend, evt.flushedThrough);
  applySendsPendingFrame(evt, backend, sequence);
}
