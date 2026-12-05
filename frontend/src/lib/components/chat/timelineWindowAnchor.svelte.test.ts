// Unit coverage for the anchored timeline-height transactions. The
// physics-visible outcome (glide vs snap) lives in the real-Chromium
// suites, and the takeover arbitration itself is the controller's
// (utils/scroll/index.svelte.test.ts). These lock the DECISIONS this
// module makes: which takeover priority each transaction's bottom
// restore requests — the unasked prune always yields
// (bug-report-20260801T214455Z — a claimed bottom landing mid-chase
// collapsed the spring's remaining distance into an instant one-line
// hop), viewport-bottom transactions carry their caller's priority —
// and that the virtualized placement rides the `write` callback. They
// also lock the release timing: a viewport-bottom transaction's pause
// outlives the measurement flush (two rAFs past the restore), so the
// release repin can never hand the toggle's still-measuring height
// delta to an engaged spring (bug-report-20260802T011749Z — the
// 1px-at-a-time crawl across the whole pane).

import { describe, expect, it, vi } from 'vitest';
import { tick } from 'svelte';
import { createTimelineWindowAnchor } from './timelineWindowAnchor.svelte';
import type { ThreadPane } from '../../stores/thread.svelte';
import type {
  RequestBottomOptions,
  UseStickToBottomController,
} from '../../utils/scroll/index.svelte';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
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
  const observe = vi.fn();
  const markAtBottom = vi.fn();
  const saveScrollSnapshot = vi.fn();
  const release = vi.fn();
  // Faithful to the controller contract this module programs against:
  // a 'yield' while the program is engaged hands off to the
  // live-content path; every other resolution places via the caller's
  // `write`. The arbitration itself is controller-owned and tested
  // there — this stub only mirrors its observable shape.
  const requestBottom = vi.fn((opts: RequestBottomOptions) => {
    if (opts.takeover === 'yield' && autoScrollInFlight) {
      observe('live-content');
      return;
    }
    opts.write?.();
  });
  const stick = {
    isSticky: holdingBottom,
    escapedFromLock: false,
    isAtBottom: holdingBottom,
    pauseAutoScroll: vi.fn(() => release),
    observe,
    markAtBottom,
    requestBottom,
    autoScrollInFlight: () => autoScrollInFlight,
  } as unknown as UseStickToBottomController;

  const nodes = [leaf('a'), leaf('b'), leaf('c')];
  let token = 0;
  const anchor = createTimelineWindowAnchor({
    getPane: () => ({ switchGeneration: 1, hasMoreNewer }) as ThreadPane,
    stick,
    getListRef: () =>
      ({
        scrollToIndex,
        getScrollOffset,
        getViewportSize: () => 200,
        findItemIndex: () => 0,
        getItemOffset: () => 0,
        sizeAt: () => 250,
      }) as unknown as TimelineVirtualizerHandle,
    getScrollEl: () => document.createElement('div'),
    getRevealedNodes: () => nodes,
    findTimelineNodeIndex: (id) => nodes.findIndex((n) => n.kind === 'leaf' && n.item.id === id),
    saveScrollSnapshot,
    beginHold: () => ++token,
    isHoldCurrent: (t) => t === token,
  });
  return {
    anchor,
    scrollToIndex,
    getScrollOffset,
    observe,
    markAtBottom,
    requestBottom,
    saveScrollSnapshot,
    release,
  };
}

async function settleRestore(): Promise<void> {
  await tick();
  await Promise.resolve();
}

// The viewport-bottom release is deferred past the measurement flush
// (two rAFs). This helper's own two rAFs are scheduled strictly after
// the module's, so by the time they fire the deferred release has run;
// the trailing microtask drains the resolve continuation.
async function settleMeasurementFlush(): Promise<void> {
  await new Promise<void>((resolve) => {
    requestAnimationFrame(() => requestAnimationFrame(() => resolve()));
  });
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
    const stick = {
      isSticky: holdingBottom,
      escapedFromLock: !holdingBottom,
      isAtBottom: holdingBottom,
      pauseAutoScroll: vi.fn(() => vi.fn()),
      observe: vi.fn(),
      markAtBottom: vi.fn(),
      requestBottom: vi.fn(),
      autoScrollInFlight: () => false,
    } as unknown as UseStickToBottomController;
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
        }) as unknown as TimelineVirtualizerHandle,
      getScrollEl: () => document.createElement('div'),
      getRevealedNodes: () => nodes,
      findTimelineNodeIndex: () => 0,
      saveScrollSnapshot: vi.fn(),
      beginHold: () => 1,
      isHoldCurrent: () => true,
    });
  }

  it('is null while the reader holds the bottom', () => {
    const anchor = harness({ holdingBottom: true, nodes: [leaf('a'), leaf('b')] });
    expect(anchor.visibleTimelineItemIds()).toBeNull();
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

describe('preserveViewportBottom — takeover priority', () => {
  it("an unasked transaction's yield stands down for the engaged program", async () => {
    const h = makeHarness({ autoScrollInFlight: true });
    h.anchor.preserveViewportBottom(() => {}, { takeover: 'yield' });
    await settleRestore();

    expect(h.requestBottom).toHaveBeenCalledWith(
      expect.objectContaining({ takeover: 'yield' }),
    );
    expect(h.scrollToIndex).not.toHaveBeenCalled();
    expect(h.observe).toHaveBeenCalledWith('live-content');
    expect(h.saveScrollSnapshot).toHaveBeenCalled();
    await settleMeasurementFlush();
    expect(h.release).toHaveBeenCalled();
  });

  it('a reader-asked transaction claims the bottom even mid-program', async () => {
    const h = makeHarness({ autoScrollInFlight: true });
    h.anchor.preserveViewportBottom(() => {});
    await settleRestore();

    // Default takeover is 'claim': the reader clicked this height
    // change, and user intent always may retarget — the clicked delta
    // never animates.
    expect(h.requestBottom).toHaveBeenCalledWith(
      expect.objectContaining({ takeover: 'claim' }),
    );
    expect(h.scrollToIndex).toHaveBeenCalledWith(2, { align: 'end' });
    expect(h.markAtBottom).toHaveBeenCalled();
    expect(h.saveScrollSnapshot).toHaveBeenCalled();

    // The pause outlives the measurement flush: the toggled run's height
    // has not measured yet — it lands one rendering update later via the
    // virtualizer's ResizeObserver, and the convergence pass places the
    // delta in that same update. Releasing here would let the release
    // repin's yield hand that delta to the engaged spring, whose first
    // tick kills the pending index scroll (bug-report-20260802T011749Z:
    // 500-2000ms crawls starting ≤6ms after each toggle while a turn
    // streamed).
    expect(h.release).not.toHaveBeenCalled();
    await settleMeasurementFlush();
    expect(h.release).toHaveBeenCalled();
  });

  it("an unasked 'yield' transaction while not holding bottom skips tail-anchor capture and scrollToIndex", async () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: false });
    h.anchor.preserveViewportBottom(() => {}, { takeover: 'yield' });
    await settleRestore();

    expect(h.getScrollOffset).not.toHaveBeenCalled();
    expect(h.requestBottom).not.toHaveBeenCalled();
    expect(h.scrollToIndex).not.toHaveBeenCalled();
    expect(h.saveScrollSnapshot).not.toHaveBeenCalled();
    expect(h.release).not.toHaveBeenCalled();
    await settleMeasurementFlush();
    expect(h.release).toHaveBeenCalled();
  });

  it("a reader-asked 'claim' transaction while not holding bottom restores the captured tail anchor", async () => {
    const h = makeHarness({ autoScrollInFlight: false, holdingBottom: false });
    h.anchor.preserveViewportBottom(() => {});
    await settleRestore();

    expect(h.getScrollOffset).toHaveBeenCalledTimes(1);
    expect(h.requestBottom).not.toHaveBeenCalled();
    // Viewport bottom is 0 + 200 = 200; node 'a' (index 0) spans 0..250,
    // so offsetBottom = 250 - 200 = 50.
    expect(h.scrollToIndex).toHaveBeenCalledWith(0, { align: 'end', offset: -50 });
    expect(h.saveScrollSnapshot).toHaveBeenCalledTimes(1);
    await settleMeasurementFlush();
    expect(h.release).toHaveBeenCalled();
  });
});

describe('preserveViewportBottom — release timing', () => {
  it('a change() throw releases the pause synchronously', () => {
    const h = makeHarness({ autoScrollInFlight: false });
    expect(() =>
      h.anchor.preserveViewportBottom(() => {
        throw new Error('boom');
      }),
    ).toThrow('boom');
    expect(h.release).toHaveBeenCalled();
  });
});
