// One throwing pane, timeline surface, or item-upsert subscriber must never
// drop the remaining events in the same flush batch. Each boundary catches,
// reports via reportFrontendDiagnostic, and lets sibling consumers finish.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';


import { buildPane, makeItem, makeThread } from '../../test/helpers/chat';
import { installThreadPaneTestEnv } from '../../test/helpers/threadPane';
import {
  ITEM_EVENT_FLUSH_MAX_EVENTS,
  applyItemStreamEvent,
  flushItemEventQueue,
  resetItemEventQueue,
} from './eventsItemStream';
import { onItemUpsert } from './itemUpserts';
import { pendingItemEventsSettled } from './itemEventSettlement';
import { registerTimelineSurface, type TimelineMutation } from './timelineSurfaces';
import { setFrontendDiagnosticObserverForTest } from '../utils/frontendErrorCapture';
const reportFrontendDiagnostic = vi.fn();
import type { Item } from '../types/models';

const reported = vi.mocked(reportFrontendDiagnostic);

beforeEach(() => {
  installThreadPaneTestEnv();
  reported.mockClear();
});

afterEach(() => {
  resetItemEventQueue();
});

describe('eventsItemStream error isolation', () => {
  it('delivers remaining upserts, deltas, patches, metas and removals to pane B when pane A throws', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [
      makeItem({ id: 'a-live', threadId: 'thread-a', turnIndex: 1, itemIndex: 0, kind: 'assistant_text', status: 'streaming', summary: '' }),
      makeItem({ id: 'a-tool', threadId: 'thread-a', turnIndex: 1, itemIndex: 1, kind: 'tool_call', toolName: 'Bash', status: 'running', summary: 'run' }),
      makeItem({ id: 'a-drop', threadId: 'thread-a', turnIndex: 1, itemIndex: 2, kind: 'tool_call', toolName: 'Bash', status: 'running', summary: 'drop' }),
    ], 'pane-a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [
      makeItem({ id: 'b-live', threadId: 'thread-b', turnIndex: 1, itemIndex: 0, kind: 'assistant_text', status: 'streaming', summary: '' }),
      makeItem({ id: 'b-tool', threadId: 'thread-b', turnIndex: 1, itemIndex: 1, kind: 'tool_call', toolName: 'Bash', status: 'running', summary: 'run' }),
      makeItem({ id: 'b-drop', threadId: 'thread-b', turnIndex: 1, itemIndex: 2, kind: 'tool_call', toolName: 'Bash', status: 'running', summary: 'drop' }),
    ], 'pane-b');

    vi.spyOn(paneA, 'applyProviderItemUpserts').mockImplementation(() => { throw new Error('pane A upsert boom'); });
    vi.spyOn(paneA, 'applyItemDelta').mockImplementation(() => { throw new Error('pane A delta boom'); });
    vi.spyOn(paneA, 'applyItemPatch').mockImplementation(() => { throw new Error('pane A patch boom'); });
    vi.spyOn(paneA, 'applyItemMeta').mockImplementation(() => { throw new Error('pane A meta boom'); });
    vi.spyOn(paneA, 'removeItemById').mockImplementation(() => { throw new Error('pane A remove boom'); });

    applyItemStreamEvent({
      action: 'upsert',
      threadId: 'thread-a',
      item: makeItem({ id: 'a-new', threadId: 'thread-a', turnIndex: 1, itemIndex: 3, kind: 'assistant_text', summary: 'a' }),
    });
    applyItemStreamEvent({
      action: 'upsert',
      threadId: 'thread-b',
      item: makeItem({ id: 'b-new', threadId: 'thread-b', turnIndex: 1, itemIndex: 3, kind: 'assistant_text', summary: 'b' }),
    });
    applyItemStreamEvent({ action: 'delta', threadId: 'thread-a', itemId: 'a-live', kind: 'assistant_text', delta: 'x', updatedAt: 10 });
    applyItemStreamEvent({ action: 'delta', threadId: 'thread-b', itemId: 'b-live', kind: 'assistant_text', delta: 'hello', updatedAt: 11 });
    applyItemStreamEvent({ action: 'patch', threadId: 'thread-a', itemId: 'a-tool', kind: 'tool_call', patch: { rev: 1, status: 'completed', updatedAt: 12 } });
    applyItemStreamEvent({ action: 'patch', threadId: 'thread-b', itemId: 'b-tool', kind: 'tool_call', patch: { rev: 1, status: 'completed', updatedAt: 13 } });
    applyItemStreamEvent({ action: 'meta', threadId: 'thread-a', itemId: 'a-tool', kind: 'tool_call', meta: '{"a":1}', updatedAt: 14 });
    applyItemStreamEvent({ action: 'meta', threadId: 'thread-b', itemId: 'b-tool', kind: 'tool_call', meta: '{"b":2}', updatedAt: 15 });
    applyItemStreamEvent({ action: 'remove', threadId: 'thread-a', itemId: 'a-drop' });
    applyItemStreamEvent({ action: 'remove', threadId: 'thread-b', itemId: 'b-drop' });

    expect(() => flushItemEventQueue()).not.toThrow();
    paneB.__flushItemSmoothersForTest();

    expect(paneB.getItemById('b-new')?.summary).toBe('b');
    expect(paneB.getItemById('b-live')?.summary).toBe('hello');
    expect(paneB.getItemById('b-tool')).toMatchObject({ status: 'completed', meta: '{"b":2}' });
    expect(paneB.getItemById('b-drop')).toBeUndefined();

    expect(reported).toHaveBeenCalledWith('Item upsert pane update failed', 'pane A upsert boom');
    expect(reported).toHaveBeenCalledWith('Item delta pane update failed', 'pane A delta boom');
    expect(reported).toHaveBeenCalledWith('Item row pane update failed', 'pane A patch boom');
    expect(reported).toHaveBeenCalledWith('Item row pane update failed', 'pane A meta boom');
    expect(reported).toHaveBeenCalledWith('Item removal pane update failed', 'pane A remove boom');
  });

  it('isolates a throwing timeline surface from sibling surfaces in the same batch', () => {
    const received: TimelineMutation[] = [];
    const unregisterA = registerTimelineSurface({
      snapToReceived: () => {},
      threadId: 'thread-s',
      backend: () => undefined,
      refresh: async () => {},
      apply: () => { throw new Error('surface A boom'); },
    });
    const unregisterB = registerTimelineSurface({
      snapToReceived: () => {},
      threadId: 'thread-s',
      backend: () => undefined,
      refresh: async () => {},
      apply: (mutation) => { received.push(mutation); },
    });

    try {
      applyItemStreamEvent({
        action: 'upsert',
        threadId: 'thread-s',
        item: makeItem({ id: 'item-1', threadId: 'thread-s', turnIndex: 1, itemIndex: 0, kind: 'assistant_text', summary: 'hi' }),
      });
      applyItemStreamEvent({
        action: 'delta',
        threadId: 'thread-s',
        itemId: 'item-1',
        kind: 'assistant_text',
        delta: '!',
        updatedAt: 5,
      });

      expect(() => flushItemEventQueue()).not.toThrow();
      expect(received.map((m) => m.kind)).toEqual(['upsert', 'delta']);
      expect(reported).toHaveBeenCalledWith('Timeline surface mutation failed', 'surface A boom');
    } finally {
      unregisterA();
      unregisterB();
    }
  });

  it('isolates a throwing reveal snap on a hidden page from sibling timelines and the queue tail', async () => {
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'pane-a');
    const paneB = await buildPane(makeThread({ id: 'thread-b' }), [
      makeItem({ id: 'b-live', threadId: 'thread-b', turnIndex: 1, itemIndex: 0, kind: 'assistant_text', status: 'streaming', summary: '' }),
    ], 'pane-b');
    vi.spyOn(paneA, 'snapSmoothersToReceived').mockImplementation(() => { throw new Error('pane A snap boom'); });
    const paneBSnap = vi.spyOn(paneB, 'snapSmoothersToReceived');
    const surfaceBSnap = vi.fn();
    const unregisterA = registerTimelineSurface({
      snapToReceived: () => { throw new Error('surface A snap boom'); },
      threadId: 'thread-s',
      backend: () => undefined,
      refresh: async () => {},
      apply: () => {},
    });
    const unregisterB = registerTimelineSurface({
      snapToReceived: surfaceBSnap,
      threadId: 'thread-s',
      backend: () => undefined,
      refresh: async () => {},
      apply: () => {},
    });
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' });

    try {
      // One event more than a flush takes, so the first flush leaves a tail.
      for (let i = 0; i <= ITEM_EVENT_FLUSH_MAX_EVENTS; i++) {
        applyItemStreamEvent({ action: 'delta', threadId: 'thread-b', itemId: 'b-live', kind: 'assistant_text', delta: 'x', updatedAt: 10 + i });
      }

      expect(() => flushItemEventQueue()).not.toThrow();
      expect(paneBSnap).toHaveBeenCalled();
      expect(surfaceBSnap).toHaveBeenCalled();
      expect(paneB.getItemById('b-live')?.summary).toHaveLength(ITEM_EVENT_FLUSH_MAX_EVENTS);
      expect(reported).toHaveBeenCalledWith('Timeline reveal snap failed', 'pane A snap boom');
      expect(reported).toHaveBeenCalledWith('Timeline surface reveal snap failed', 'surface A snap boom');

      // The scheduled flush takes the tail, and every queued event settles.
      await vi.waitFor(() => expect(paneB.getItemById('b-live')?.summary).toHaveLength(ITEM_EVENT_FLUSH_MAX_EVENTS + 1));
      expect(pendingItemEventsSettled()).toBeUndefined();
    } finally {
      delete (document as unknown as Record<string, unknown>).visibilityState;
      unregisterA();
      unregisterB();
    }
  });

  it('isolates a throwing item-upsert subscriber from sibling subscribers in the same batch', () => {
    const receivedByB: string[] = [];
    const unsubA = onItemUpsert(() => { throw new Error('subscriber A boom'); });
    const unsubB = onItemUpsert((item: Item) => { receivedByB.push(item.id); });

    try {
      applyItemStreamEvent({
        action: 'upsert',
        threadId: 'thread-sub',
        item: makeItem({ id: 'first', threadId: 'thread-sub', turnIndex: 1, itemIndex: 0, kind: 'assistant_text', summary: '1' }),
      });
      applyItemStreamEvent({
        action: 'upsert',
        threadId: 'thread-sub',
        item: makeItem({ id: 'second', threadId: 'thread-sub', turnIndex: 1, itemIndex: 1, kind: 'assistant_text', summary: '2' }),
      });

      expect(() => flushItemEventQueue()).not.toThrow();
      expect(receivedByB).toEqual(['first', 'second']);
      expect(reported).toHaveBeenCalledWith('Item upsert subscriber failed', 'subscriber A boom');
    } finally {
      unsubA();
      unsubB();
    }
  });
});

beforeEach(() => {
  reportFrontendDiagnostic.mockClear();
  setFrontendDiagnosticObserverForTest(reportFrontendDiagnostic);
});
