// stores/threadPaneRowUiHandles.test.ts
//
// threadRowUiState.svelte.ts through the pane: the per-row, per-payload and
// per-group handles the pane hands out have to be STABLE across lookups so
// a remounted row keeps its expansion and attachment state. The store's own
// eviction and retention rules are threadRowUiState.svelte.test.ts.

import { beforeEach, describe, expect, it } from 'vitest';
import { createThreadPane } from './thread.svelte';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { makeItem, mountedExpansion } from '../../test/helpers/chat';
import { installThreadPaneTestEnv } from '../../test/helpers/threadPane';

describe('threadRowUiState (pane handles)', () => {
  beforeEach(installThreadPaneTestEnv);

  it('remounts an enriched item with its original expansion', () => {
    const pane = createThreadPane();
    const item = makeItem({ id: 'tool:5:0', kind: 'tool_call', payloadId: 'p-foo' });
    pane.upsertItem(item);
    const before = pane.retainExpansionStateFor(item);
    before.release();
    const after = mountedExpansion(pane.retainExpansionStateFor({ ...item, updatedAt: 999 }));
    expect(after).toBe(before.handle);
  });

  it('payload-keyed expansion handles reload when their version changes', async () => {
    let version = 1;
    const preview = setBindingMock('GetPayloadPreview', async () => ({
      data: version === 1 ? 'payload v1' : 'payload v2',
      nextOffset: 10,
      totalSize: 10,
      isComplete: true,
    }));

    const pane = createThreadPane();
    const first = mountedExpansion(pane.retainExpansionStateForPayload(
      'p-versioned',
      'thread-1',
      { payloadVersion: version },
    ));
    await first.expand();
    expect(first.displayData).toBe('payload v1');

    version = 2;
    const second = mountedExpansion(pane.retainExpansionStateForPayload(
      'p-versioned',
      'thread-1',
      { payloadVersion: version },
    ));
    expect(second).toBe(first);

    await second.ensureLoaded();
    expect(second.displayData).toBe('payload v2');
    expect(preview).toHaveBeenCalledTimes(2);
  });

  it('subagent group expansion state is keyed by groupKey and survives lookup', () => {
    const pane = createThreadPane();
    expect(pane.isSubagentGroupExpanded('group-1')).toBe(false);
    pane.toggleSubagentGroupExpanded('group-1');
    expect(pane.isSubagentGroupExpanded('group-1')).toBe(true);
    expect(pane.isSubagentGroupExpanded('group-2')).toBe(false);
    pane.toggleSubagentGroupExpanded('group-1');
    expect(pane.isSubagentGroupExpanded('group-1')).toBe(false);
  });

  it('attachmentCacheFor returns a stable view per itemId; survives lookup', () => {
    // Why: pre-rebuild, UserMessage.svelte allocated blob URLs in its
    // own onDestroy-revoking factory. The window's overscan eviction would
    // unmount + remount the row on a back-scroll, refetching every
    // attachment from Go. The pane-owned cache survives remount; the
    // factory seeds from it and writes loaded previews back.
    const pane = createThreadPane();
    const cacheA = pane.attachmentCacheFor('item-1');
    cacheA.set('att-1', {
      id: 'att-1',
      filename: 'a.png',
      mimeType: 'image/png',
      width: 0,
      height: 0,
      originalBytes: 1,
      menuTag: {},
      url: 'data:img',
    });
    const cacheA2 = pane.attachmentCacheFor('item-1');
    expect(cacheA2.get('att-1')).toBeTruthy();
    expect(cacheA2.get('att-1')?.url).toBe('data:img');
    // Different itemId = isolated cache.
    const cacheB = pane.attachmentCacheFor('item-2');
    expect(cacheB.get('att-1')).toBeUndefined();
  });
});
