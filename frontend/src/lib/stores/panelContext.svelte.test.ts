import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { flushSync } from 'svelte';
import { probeReactivity } from '../../test/helpers/reactivity.svelte';
import { makePanelContext } from './panelContext.svelte';
import { createThreadPane } from './thread.svelte';
import { registerPaneForTest } from './panes.svelte';
import {
  setMainPaneLayoutForTest,
  setPaneLayoutItemsForTest,
  getPaneLayoutItems,
} from './paneLayout.svelte';
import {
  installCompanionPanes,
  isCompanionOpen,
} from './companionPanes.svelte';
import {
  agentScopeForPane,
  agentStateForPane,
} from './agentPane.svelte';
import { installPaneMocks, makeItem, makeThread } from '../../test/helpers/chat';

async function mountedPane(items = [makeItem({ id: 'item-1' })]) {
  installPaneMocks(items);
  const pane = createThreadPane({ paneId: 'main' });
  registerPaneForTest('main', pane);
  await pane.switchThread(makeThread({ id: 'thread-1' }));
  setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 560 }]);
  return pane;
}

beforeEach(() => {
  setMainPaneLayoutForTest();
  installCompanionPanes();
});

afterEach(() => {
  setMainPaneLayoutForTest();
});

describe('makePanelContext', () => {
  it('projects the timeline accessors the agent body renders from', async () => {
    const pane = await mountedPane([makeItem({ id: 'item-1' }), makeItem({ id: 'item-2', itemIndex: 1 })]);
    const ctx = makePanelContext(pane, () => {});

    expect(ctx.items.map((item) => item.id)).toEqual(['item-1', 'item-2']);
    expect(ctx.getItemById('item-2')?.id).toBe('item-2');
    expect(ctx.getItemById('missing')).toBeUndefined();
    const completion = probeReactivity(() => ctx.items.find(item => item.completionOf === 'item-1'));
    try {
      expect(completion.latest).toBeUndefined();
      pane.upsertItem({ ...pane.items[1], kind: 'tool_completion', completionOf: 'item-1', rev: 2 });
      flushSync();
      expect(completion.latest?.id).toBe('item-2');
    } finally {
      completion.dispose();
    }
  });

  it('keeps object identity stable while the pane reassigns its thread', async () => {
    const pane = await mountedPane();
    const ctx = makePanelContext(pane, () => {});
    const before = ctx.thread;

    pane.replaceThread(makeThread({ id: 'thread-1', title: 'Renamed' }));

    // The ctx object is captured once by the panel shell; the getters are
    // what must see the new thread, not a rebuilt object.
    expect(ctx.thread).not.toBe(before);
    expect(ctx.thread?.title).toBe('Renamed');
    expect(ctx.threadId).toBe('thread-1');
  });

  it('closes the agent pane and drops its scope', async () => {
    const pane = await mountedPane();
    const ctx = makePanelContext(pane, () => {});
    pane.openAgentPane('launch-1', 'code-review');
    expect(agentStateForPane('main', 'thread-1').scopeItemId).toBe('launch-1');
    expect(pane.showAgentPane).toBe(true);

    ctx.closeAgentPane();

    expect(pane.showAgentPane).toBe(false);
    expect(isCompanionOpen('main', 'agent')).toBe(false);
    expect(agentScopeForPane('main', 'thread-1')).toBeNull();
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['main']);
  });
});
