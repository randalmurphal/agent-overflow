import { beforeEach, describe, expect, it } from 'vitest';
import { buildPane, makeItem, makeThread } from '../../test/helpers/chat';
import { installThreadPaneTestEnv } from '../../test/helpers/threadPane';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { applyItemStreamEvent } from './eventsItemStream';
import { applyQueueFlushed, applyQueueStateChanged } from './eventsQueue';
import { getFlushedForThread, getQueueForThread } from './sendQueue.svelte';
import type { ThreadPane } from './thread.svelte';

function userRow(pane: ThreadPane, sendId: string, overrides: Parameters<typeof makeItem>[0] = {}) {
  return makeItem({ id: `user:${sendId}`, threadId: pane.threadId!, kind: 'user_text', role: 'user',
    status: 'completed', summary: 'Hello', meta: JSON.stringify({ sendId }), ...overrides });
}
function queued(threadId: string, sendId: string) {
  return { id: `queue:${sendId}`, threadId, sendId, message: 'Hello', attachmentIds: [], enqueuedAt: 1 };
}
function flushed(threadId: string, sendId: string) {
  return { threadId, items: [{ queueItemId: `queue:${sendId}`, userItemId: `user:${sendId}`, sendId, message: 'Hello' }] };
}
/** Answer the pane's next window read with `items` and an idle live state. */
function answerWindowRead(threadId: string, items: ReturnType<typeof makeItem>[]): void {
  const cursor = (item: ReturnType<typeof makeItem>) => ({ turnIndex: item.turnIndex, itemIndex: item.itemIndex ?? 0, itemId: item.id });
  setBindingMock('ListThreadSliceAround', async () => ({ items, oldestTurnIndex: items[0].turnIndex,
    newestTurnIndex: items[items.length - 1].turnIndex, hasMore: false, hasMoreOlder: false, hasMoreNewer: false,
    oldestCursor: cursor(items[0]), newestCursor: cursor(items[items.length - 1]) }));
  setBindingMock('GetThreadLiveState', async () => ({ threadId, activeTurn: null, queueItems: [], flushedItems: [] }));
}
async function awaitingPane(items: ReturnType<typeof makeItem>[] = []): Promise<ThreadPane> {
  const pane = await buildPane(makeThread(), items);
  expect(pane.sendAwaitingConfirmation).toBe(false);
  pane.awaitSendConfirmation('mine');
  expect(pane.sendAwaitingConfirmation).toBe(true);
  return pane;
}

describe('a dispatched send awaiting its confirmation', () => {
  beforeEach(installThreadPaneTestEnv);

  it('applies its confirmation before the next frame without overtaking earlier rows', async () => {
    const pane = await awaitingPane();
    const earlier = userRow(pane, 'theirs', { turnIndex: 0 });
    const row = userRow(pane, 'mine', { turnIndex: 1 });
    applyItemStreamEvent({ action: 'upsert', threadId: pane.threadId!, item: earlier });
    expect(pane.items).toEqual([]);
    expect(pane.sendAwaitingConfirmation).toBe(true);
    applyItemStreamEvent({ action: 'upsert', threadId: pane.threadId!, item: row });
    expect(pane.sendAwaitingConfirmation).toBe(false);
    expect(pane.items).toEqual([earlier, row]);
  });

  it('is confirmed by its pushed row when the window does not admit the row', async () => {
    const pane = await awaitingPane([makeItem({ id: 'loaded', turnIndex: 5 })]);
    // Below the loaded window's floor: the row is real but not held here.
    expect(pane.applyProviderItemUpserts([userRow(pane, 'mine', { turnIndex: 0 })])).toBeNull();
    expect(pane.items.map((item) => item.id)).toEqual(['loaded']);
    expect(pane.sendAwaitingConfirmation).toBe(false);
  });

  it('is not confirmed by another send’s row or an assistant row, pushed or read', async () => {
    const pane = await awaitingPane();
    const threadId = pane.threadId!;
    const assistant = (id: string) => makeItem({ id, threadId, turnIndex: 1, meta: JSON.stringify({ sendId: 'mine' }) });
    pane.applyProviderItemUpserts([userRow(pane, 'theirs')]);
    pane.applyProviderItemUpserts([assistant('assistant')]);
    pane.upsertItems([userRow(pane, 'theirs', { id: 'user:read' }), assistant('assistant:read')]);
    answerWindowRead(threadId, [userRow(pane, 'theirs'), assistant('assistant')]);
    await pane.refreshFromBackend(true);
    expect(pane.items.map((item) => item.id)).toEqual(['user:theirs', 'assistant']);
    expect(pane.sendAwaitingConfirmation).toBe(true);
  });

  it('is confirmed by its row merged from a history read', async () => {
    const pane = await awaitingPane([makeItem({ id: 'loaded', turnIndex: 0 })]);
    const row = userRow(pane, 'mine', { turnIndex: 1 });
    pane.upsertItems([row]);
    expect(pane.items.map((item) => item.id)).toEqual(['loaded', row.id]);
    expect(pane.sendAwaitingConfirmation).toBe(false);
  });

  it('is confirmed by a window read that installs its row after its frame was lost', async () => {
    const pane = await awaitingPane();
    const row = userRow(pane, 'mine');
    answerWindowRead(pane.threadId!, [row]);
    await pane.refreshFromBackend(true);
    expect(pane.items.map((item) => item.id)).toEqual([row.id]);
    expect(pane.sendAwaitingConfirmation).toBe(false);
  });

  it('is confirmed by a queue state naming it', async () => {
    const pane = await awaitingPane();
    applyQueueStateChanged({ threadId: pane.threadId!, items: [queued(pane.threadId!, 'theirs')] });
    expect(pane.sendAwaitingConfirmation).toBe(true);
    applyQueueStateChanged({ threadId: pane.threadId!, items: [queued(pane.threadId!, 'theirs'), queued(pane.threadId!, 'mine')] });
    expect(pane.sendAwaitingConfirmation).toBe(false);
    expect(getQueueForThread(pane.threadId).map((item) => item.sendId)).toEqual(['theirs', 'mine']);
    expect(pane.items).toEqual([]);
  });

  it('waits for the row after a flush naming it', async () => {
    const pane = await awaitingPane();
    applyQueueFlushed(flushed(pane.threadId!, 'theirs'));
    expect(pane.sendAwaitingConfirmation).toBe(true);
    applyQueueFlushed(flushed(pane.threadId!, 'mine'));
    expect(pane.sendAwaitingConfirmation).toBe(true);
    expect(pane.items).toEqual([]);
  });

  it('is not confirmed by queue events of another thread carrying the same send id', async () => {
    const pane = await awaitingPane();
    applyQueueStateChanged({ threadId: 'another-thread', items: [queued('another-thread', 'mine')] });
    applyQueueFlushed(flushed('another-thread', 'mine'));
    expect(pane.sendAwaitingConfirmation).toBe(true);
  });

  it.each(['queueItems', 'flushedItems'] as const)('distinguishes a queued send from an unconfirmed write in %s', async (field) => {
    const pane = await awaitingPane();
    const threadId = pane.threadId!;
    const live = (sendId: string) => ({ threadId, activeTurn: null,
      queueItems: field === 'queueItems' ? [queued(threadId, sendId)] : [],
      flushedItems: field === 'flushedItems' ? flushed(threadId, sendId).items : [] });
    setBindingMock('GetThreadLiveState', async () => live('theirs'));
    await pane.refreshFromBackend();
    expect(pane.sendAwaitingConfirmation).toBe(true);
    setBindingMock('GetThreadLiveState', async () => live('mine'));
    await pane.refreshFromBackend();
    expect(pane.sendAwaitingConfirmation).toBe(field === 'flushedItems');
  });

  it('is confirmed directly only for its own send on its own thread', async () => {
    const pane = await awaitingPane();
    pane.confirmSend('another-thread', 'mine');
    pane.confirmSend(pane.threadId!, 'theirs');
    pane.confirmSend(pane.threadId!, undefined);
    expect(pane.sendAwaitingConfirmation).toBe(true);
    pane.confirmSend(pane.threadId!, 'mine');
    expect(pane.sendAwaitingConfirmation).toBe(false);
  });

  it('follows the latest dispatch', async () => {
    const pane = await awaitingPane();
    pane.awaitSendConfirmation('next');
    pane.confirmSend(pane.threadId!, 'mine');
    expect(pane.sendAwaitingConfirmation).toBe(true);
    pane.confirmSend(pane.threadId!, 'next');
    expect(pane.sendAwaitingConfirmation).toBe(false);
  });

  it('does not carry into another thread', async () => {
    const pane = await awaitingPane();
    const other = makeThread({ id: 'thread-2' });
    setBindingMock('SwitchThread', async () => other);
    await pane.switchThread(other);
    expect(pane.threadId).toBe('thread-2');
    expect(pane.sendAwaitingConfirmation).toBe(false);
  });

  it('ends when the pane is cleared', async () => {
    const pane = await awaitingPane();
    pane.clear();
    expect(pane.sendAwaitingConfirmation).toBe(false);
  });
});

describe('an agent message in the send queue', () => {
  beforeEach(installThreadPaneTestEnv);

  // The queue carries the backend's classification of an agent's message and
  // its sender, through the live event and the snapshot alike, so the
  // composer's preview can leave it out and the Agents rail can name it.
  it('keeps its classification and sender through the event and the snapshot', async () => {
    const pane = await buildPane();
    const agent = {
      ...queued(pane.threadId!, 'thread-wake:k'), id: 'queue:wake', agentMessage: true, origin: 'agent-thread',
      originThread: { threadId: 't-w', title: 'Worker', kind: 'wake' },
    };
    applyQueueStateChanged({ threadId: pane.threadId!, items: [agent, queued(pane.threadId!, 'mine')] } as never);
    const [wake, mine] = getQueueForThread(pane.threadId);
    expect(wake).toMatchObject({ agentMessage: true, originThread: { threadId: 't-w', title: 'Worker', kind: 'wake' } });
    expect(mine.agentMessage).toBeUndefined();

    setBindingMock('GetThreadLiveState', async () => ({ threadId: pane.threadId, queueItems: [agent], deferredItems: [],
      flushedItems: [{ queueItemId: 'queue:f', userItemId: 'user:0:flush:f', message: 'm', agentMessage: true }] }));
    await pane.refreshFromBackend();
    expect(getQueueForThread(pane.threadId)[0]?.agentMessage).toBe(true);
    expect(getFlushedForThread(pane.threadId)[0]?.agentMessage).toBe(true);
  });
});
