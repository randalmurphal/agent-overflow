import { describe, expect, it, onTestFinished, vi } from 'vitest';
import { tick } from 'svelte';
import { installFakeRafClock } from '../../../test/helpers/fakeRafClock';
import { createTimelineWindowAnchor } from './timelineWindowAnchor.svelte';
import type { ThreadPane } from '../../stores/thread.svelte';
import { createUseStickToBottomController } from '../../utils/scroll/index.svelte';
import { stubGeometry } from '../../../test/helpers/scrollGeometry';
import type { TimelineNode } from '../../utils/subagentGrouping';
import type { Item } from '../../types/models';

function leaf(id: string): TimelineNode {
  return { kind: 'leaf', item: { threadId: 't1', id } as Item } as TimelineNode;
}

function makeHarness({
  autoScrollInFlight,
  holdingBottom = true,
  hasMoreNewer = false,
}: {
  autoScrollInFlight: boolean;
  holdingBottom?: boolean;
  hasMoreNewer?: boolean;
}) {
  const scrollToIndex = vi.fn();
  const getScrollOffset = vi.fn(() => 0);
  const saveScrollSnapshot = vi.fn();
  const stick = createUseStickToBottomController({ lastLiveContentAt: () => performance.now() });
  const scrollEl = document.createElement('div');
  const geometry = { scrollHeight: 750, clientHeight: 200, scrollTop: 0, contentHeight: 750 };
  stubGeometry(scrollEl, document.createElement('div'), geometry);
  stick.attach(scrollEl, 'virtualizer');
  onTestFinished(stick.detach);
  if (holdingBottom) stick.jumpToBottom();
  else stick.stopFollowing();
  if (autoScrollInFlight) {
    stick.skipWarmup();
    geometry.scrollHeight += 100;
    stick.observe('live-content');
    expect(stick.autoScrollInFlight()).toBe(true);
  }

  const nodes = [leaf('a'), leaf('b'), leaf('c')];
  const hold = new AbortController();
  let commit!: () => void;
  const measured = new Promise<void>((resolve) => { commit = resolve; });
  const anchor = createTimelineWindowAnchor({
    getPane: () => ({ switchGeneration: 1, hasMoreNewer }) as ThreadPane,
    stick,
    getListRef: () =>
      ({
        scrollToIndex,
        holdForRowMeasurements: () => measured,
        getScrollOffset,
        getViewportSize: () => 200,
        findItemIndex: () => 0,
        getItemOffset: () => 0,
        sizeAt: () => 250,
      }),
    getScrollEl: () => scrollEl,
    getRevealedNodes: () => nodes,
    findTimelineNodeIndex: (id) => nodes.findIndex((n) => n.kind === 'leaf' && n.item.id === id),
    saveScrollSnapshot,
    beginHold: () => hold.signal,
  });
  async function commitMeasurement(): Promise<void> {
    await settleRestore();
    commit();
    await settleRestore();
  }
  return { anchor, stick, geometry, scrollEl, scrollToIndex, getScrollOffset, saveScrollSnapshot, commitMeasurement };
}

async function settleRestore(): Promise<void> {
  await tick();
  await Promise.resolve();
}

describe('canPreserveTimelineWindow', () => {
  it('accepts every retention plan while the reader holds the bottom', () => {
    const h = makeHarness({ autoScrollInFlight: false });
    const keepsItem = vi.fn(() => false);

    expect(h.anchor.canPreserveTimelineWindow(keepsItem)).toBe(true);
    expect(keepsItem).not.toHaveBeenCalled();
  });

  it('requires a scrolled-up reader\'s visible anchor to survive', () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: false });
    const keepsItem = vi.fn((itemId: string) => itemId === 'a');

    expect(h.anchor.canPreserveTimelineWindow(keepsItem)).toBe(true);
    expect(keepsItem).toHaveBeenCalledWith('a');
  });

  it('protects visible mid-history rows when hasMoreNewer is true even if stick.isSticky is true', () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: true, hasMoreNewer: true });
    const keepsItem = vi.fn(() => false);

    expect(h.anchor.canPreserveTimelineWindow(keepsItem)).toBe(false);
    expect(keepsItem).toHaveBeenCalledWith('a');
  });
});

describe('visibleTimelineItemIds', () => {
  function run(id: string, children: string[]): TimelineNode {
    return {
      kind: 'activity_run',
      runId: id,
      children: children.map(leaf),
    } as unknown as TimelineNode;
  }

  function harness({
    holdingBottom,
    nodes,
    offset = 0,
    viewport = 100,
    rowHeight = 40,
  }: {
    holdingBottom: boolean;
    nodes: TimelineNode[];
    offset?: number;
    viewport?: number;
    rowHeight?: number;
  }) {
    const stick = createUseStickToBottomController();
    if (!holdingBottom) stick.stopFollowing();
    return createTimelineWindowAnchor({
      getPane: () => ({ switchGeneration: 1 }) as ThreadPane,
      stick,
      getListRef: () =>
        ({
          scrollToIndex: vi.fn(),
          getScrollOffset: () => offset,
          getViewportSize: () => viewport,
          findItemIndex: (px: number) => Math.min(Math.floor(px / rowHeight), nodes.length - 1),
          getItemOffset: (index: number) => index * rowHeight,
          sizeAt: () => rowHeight,
          holdForRowMeasurements: async () => {},
        }),
      getScrollEl: () => document.createElement('div'),
      getRevealedNodes: () => nodes,
      findTimelineNodeIndex: () => 0,
      saveScrollSnapshot: vi.fn(),
      beginHold: () => new AbortController().signal,
    });
  }

  it('is null while the reader holds the bottom', () => {
    const anchor = harness({ holdingBottom: true, nodes: [leaf('a'), leaf('b')] });
    expect(anchor.visibleTimelineItemIds()).toBeNull();
  });

  it('stays null while bottom follow is temporarily paused (reconnect recovery or layout hold)', () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: true });
    const recovery = h.stick.beginReconnectRecovery();
    // Pause makes `isSticky` false without transferring ownership to the reader.
    expect(h.stick.isSticky).toBe(false);
    expect(h.stick.owner).toBe('following');
    expect(h.anchor.visibleTimelineItemIds()).toBeNull();
    expect(h.anchor.canPreserveTimelineWindow(() => false)).toBe(true);
    recovery.cancel();

    const releasePause = h.stick.pauseAutoScroll();
    expect(h.stick.isSticky).toBe(false);
    expect(h.anchor.visibleTimelineItemIds()).toBeNull();
    releasePause();
  });

  it('returns visible items when hasMoreNewer is true even while owner is following', () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: true, hasMoreNewer: true });
    expect(h.stick.owner).toBe('following');
    expect(h.anchor.visibleTimelineItemIds()).not.toBeNull();
  });

  it('reports every node the viewport spans, run members included', () => {
    const nodes = [leaf('a'), run('r', ['b', 'c', 'd']), leaf('e'), leaf('f')];
    // offset 40..140 covers nodes 1..3 (rows are 40px).
    const anchor = harness({ holdingBottom: false, nodes, offset: 40, viewport: 100 });
    expect([...anchor.visibleTimelineItemIds()!].sort()).toEqual(['b', 'c', 'd', 'e', 'f']);
  });

  it('keeps an offset on a row boundary from claiming the row below', () => {
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    // offset 0..80 ends exactly at node 2's top: only a and b are visible.
    const anchor = harness({ holdingBottom: false, nodes, offset: 0, viewport: 80 });
    expect([...anchor.visibleTimelineItemIds()!].sort()).toEqual(['a', 'b']);
  });
});

describe('preserveViewportBottom', () => {
  it('keeps a streamed append in motion across an automatic collapse', async () => {
    // Auto-collapse runs only at rest. A wire append can arrive before
    // the transaction has restored the measured end.
    const h = makeHarness({ autoScrollInFlight: false });
    h.stick.skipWarmup();
    h.anchor.preserveViewportBottom(() => { h.geometry.scrollHeight -= 20; }, { source: 'automatic', runIds: ['a'] });
    h.stick.markStructuralContentPending();
    h.geometry.scrollHeight += 100;
    await settleRestore();
    expect(h.scrollToIndex).not.toHaveBeenCalled();
    expect(h.stick.isSticky).toBe(false);
    await h.commitMeasurement();
    expect(h.stick.isSticky).toBe(true);
    expect(h.stick.autoScrollInFlight()).toBe(true);
    expect(h.geometry.scrollTop).toBeLessThan(630);
  });

  it('places a clicked height change immediately and holds it through measurement', async () => {
    const clock = installFakeRafClock();
    const h = makeHarness({ autoScrollInFlight: true });
    h.anchor.preserveViewportBottom(() => {}, { source: 'reader', runId: 'a' });
    await settleRestore();
    expect(h.scrollToIndex).toHaveBeenCalledExactlyOnceWith(2, { align: 'end' });
    expect(h.stick.autoScrollInFlight()).toBe(false);
    for (let frame = 0; frame < 4; frame++) {
      clock.tick();
      await tick();
    }
    expect(h.stick.isSticky).toBe(false);
    expect(h.saveScrollSnapshot).toHaveBeenCalledOnce();
    await h.commitMeasurement();
    expect(h.stick.isSticky).toBe(true);
  });

  it('leaves automatic changes above the reader to engine compensation', async () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: false });
    h.anchor.preserveViewportBottom(() => {}, { source: 'automatic', runIds: ['a'] });
    await h.commitMeasurement();
    expect(h.getScrollOffset).not.toHaveBeenCalled();
    expect(h.scrollToIndex).not.toHaveBeenCalled();
    expect(h.saveScrollSnapshot).not.toHaveBeenCalled();
    expect(h.stick.owner).toBe('reading');
  });

  it('restores a clicked tail anchor from the live viewport', async () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: false });
    h.geometry.scrollTop = 15;
    h.anchor.preserveViewportBottom(() => {}, { source: 'reader', runId: 'a' });
    await h.commitMeasurement();
    // The first row ends at 250, 35 px beyond the visible range of 15..215.
    expect(h.scrollToIndex).toHaveBeenCalledExactlyOnceWith(0, { align: 'end', offset: -35 });
    expect(h.saveScrollSnapshot).toHaveBeenCalledOnce();
    expect(h.stick.owner).toBe('reading');
  });

  it('yields a pending toggle to native travel before its wheel arrives', async () => {
    const h = makeHarness({ autoScrollInFlight: false });
    h.anchor.preserveViewportBottom(() => {
      h.geometry.scrollTop -= 90;
      h.scrollEl.dispatchEvent(new Event('scroll'));
    }, { source: 'reader', runId: 'a' });
    await settleRestore();
    expect(h.scrollToIndex).not.toHaveBeenCalled();
    h.scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -90 }));
    await h.commitMeasurement();
    expect(h.stick.owner).toBe('reading');
    expect(h.geometry.scrollTop).toBe(460);
  });

  it('releases immediately if the change throws', () => {
    const h = makeHarness({ autoScrollInFlight: false });
    expect(() => h.anchor.preserveViewportBottom(() => {
      throw new Error('boom');
    }, { source: 'reader', runId: 'a' })).toThrow('boom');
    expect(h.stick.isSticky).toBe(true);
  });
});
