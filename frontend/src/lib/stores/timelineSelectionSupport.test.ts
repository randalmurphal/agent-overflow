import { expect, it } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { stageBackend } from '../../test/helpers/backends';
import { takePinnedBackend, withBackendTarget } from '../transport/backends';
import { noteThread } from '../transport/entityIndex';
import { threadFindBackend } from './timelineSelectionSupport';
import { GetTimelineNavTicks, SearchThreadItems, ListItemsAfterCursor, ListItemsBeforeCursor, ListThreadSliceAround } from './bindings';

const cursor = { turnIndex: 0, itemIndex: 0, itemId: 'first' };

it('routes main-thread and scoped reads to the matching bindings', async () => {
  const around = setBindingMock('ListThreadSliceAround', async () => ({}));
  const before = setBindingMock('ListItemsBeforeCursor', async () => ({}));
  const after = setBindingMock('ListItemsAfterCursor', async () => ({}));
  const navTicks = setBindingMock('GetTimelineNavTicks', async () => ({ runs: [] }));
  await ListThreadSliceAround('thread', '', 20, { runWindowRows: 8 });
  await ListItemsBeforeCursor('thread', cursor, 20, {});
  await ListItemsAfterCursor('thread', cursor, 20, {});
  await GetTimelineNavTicks('thread');
  expect(around).toHaveBeenCalledExactlyOnceWith('thread', '', 20, { runWindowRows: 8, selection: {} });
  expect(before).toHaveBeenCalledExactlyOnceWith('thread', cursor, 20, { selection: {} });
  expect(after).toHaveBeenCalledExactlyOnceWith('thread', cursor, 20, { selection: {} });
  expect(navTicks).toHaveBeenCalledWith('thread', {});

  await GetTimelineNavTicks('thread', { scopeRootId: 'agent' });
  expect(navTicks).toHaveBeenCalledWith('thread', { scopeRootId: 'agent' });
});

it('preserves an explicit RPC target without consuming the routing pin', async () => {
  stageBackend({ id: 'remote' });
  const rpc = setBindingMock('ListThreadSliceAround', async () => {
    expect(takePinnedBackend()).toBe('remote');
    return {};
  });
  await withBackendTarget('remote', () => ListThreadSliceAround('thread', '', 20, {}, { scopeRootId: 'agent' }));
  expect(rpc).toHaveBeenCalledOnce();
});

it('resolves threadFindBackend from thread ownership and routes scoped find calls', async () => {
  const main = setBindingMock('SearchThreadItems', async () => []);
  const scoped = setBindingMock('SearchTimelineItems', async () => []);
  stageBackend({ id: 'remote' });
  noteThread('thread', 'remote');
  expect(threadFindBackend('thread')).toBe('remote');
  await SearchThreadItems('thread', 'needle', 10);
  await SearchThreadItems('thread', 'needle', 10, { scopeRootId: 'agent' });
  expect(main).toHaveBeenCalledExactlyOnceWith('thread', 'needle', 10, null);
  expect(scoped).toHaveBeenCalledExactlyOnceWith('thread', 'needle', { scopeRootId: 'agent' }, 10, null);
});
