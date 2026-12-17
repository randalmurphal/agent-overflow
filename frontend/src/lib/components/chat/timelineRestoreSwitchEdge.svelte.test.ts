// The switch-edge classification in timelineRestore.svelte.ts — which
// transition the timeline just observed, and the choreography each one
// owes the scroll controller.
//
// These run against a REAL controller rather than a spy object on
// purpose: the thing that broke in production was not "which method did
// we call" but "the restore was refused by the consent gate, so the
// surface stayed at scrollTop=0 while claiming the bottom". Only the
// controller's own gate can witness that, so the assertions are the
// reader-visible outcome (where the viewport ended up, whether content
// is hidden behind the warm gate) with the call spies as support.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { tick } from 'svelte';
import type { ThreadPane } from '../../stores/thread.svelte';
import type { TimelineNode } from '../../utils/subagentGrouping';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
import {
  createUseStickToBottomController,
  type UseStickToBottomController,
} from '../../utils/scroll/index.svelte';
import { connectTestList } from '../../utils/scroll/testGeometry';
import { MockResizeObserver, stubGeometry, type Geometry } from '../../utils/scroll/testGeometry';
import { createTimelineRestore, type TimelineRestore } from './timelineRestore.svelte';
import { createTimelineWindowAnchor } from './timelineWindowAnchor.svelte';
import type { PaneSession, TimelineWindow } from '../../stores/threadPaneRoles';
import {
  getThreadScrollSnapshot,
  setThreadScrollSnapshot,
} from '../../utils/threadScrollSnapshots';

const ROW_PX = 100;

function leaf(id: string): TimelineNode {
  return { kind: 'leaf', item: { id } } as unknown as TimelineNode;
}

/** Content 1000px tall in a 600px viewport → bottom target 400. */
function makeGeometry(): Geometry {
  return { scrollHeight: 1000, clientHeight: 600, scrollTop: 0, contentHeight: 1000 };
}

interface Harness {
  restore: TimelineRestore;
  stick: UseStickToBottomController;
  geom: Geometry;
  scrollEl: HTMLDivElement;
  onWarmupArmed: ReturnType<typeof vi.fn>;
  persistSizePriorsExact: ReturnType<typeof vi.fn>;
  resetAutoLoadGates: ReturnType<typeof vi.fn>;
  /** Mutate the pane the restore session reads through its getter. */
  pane: {
    threadId: string | null;
    thread?: { isDraft: boolean };
    scrollStateKey: string | null;
    items: unknown[];
    loading: boolean;
    hasMoreNewer: boolean;
    loadUntilItem(itemId: string): Promise<'loaded' | 'missing'>;
  };
  /** Withhold the virtualizer handle, as a pre-mount flush does. */
  setListRefPresent(present: boolean): void;
  setWindowVerified(verified: boolean): void;
  /** One engine-sourced sample, as the virtualizer's subscription replays it. */
  deliverGeometry(height?: number): void;
  destroy(): void;
}

function makeHarness(nodes: TimelineNode[]): Harness {
  const scrollEl = document.createElement('div');
  const contentEl = document.createElement('div');
  scrollEl.appendChild(contentEl);
  document.body.appendChild(scrollEl);
  const geom = makeGeometry();
  stubGeometry(scrollEl, contentEl, geom);

  const onWarmupArmed = vi.fn();
  const persistSizePriorsExact = vi.fn();
  let restoreRef: TimelineRestore | undefined;
  const stick = createUseStickToBottomController({
    onWarmupArmed,
    onAttributedReaderInput: () => restoreRef?.noteReaderGesture(),
  });
  const publish = connectTestList(stick);
  stick.attach(scrollEl, 'virtualizer');
  onWarmupArmed.mockClear();

  const pane = {
    threadId: null as string | null,
    scrollStateKey: null as string | null,
    items: [] as unknown[],
    loading: false,
    hasMoreNewer: false,
    loadUntilItem: async (itemId: string) =>
      nodes.some((node) => (node as { item?: { id?: string } }).item?.id === itemId) ? 'loaded' : 'missing',
    releaseEndedNavigation: () => {},
  };
  let listRefPresent = true;
  let windowVerified = true;

  // Only the geometry queries the restore session actually reaches for:
  // the snapshot capture's anchor (findItemIndex + getItemOffset) and
  // the offset it captures at.
  const listRef = {
    getScrollOffset: () => geom.scrollTop,
    findItemIndex: (offset: number) => Math.min(Math.floor(offset / ROW_PX), nodes.length - 1),
    getItemOffset: (index: number) => index * ROW_PX,
    scrollToIndex: () => {},
  } as unknown as TimelineVirtualizerHandle;

  const resetAutoLoadGates = vi.fn();

  const restore = createTimelineRestore({
    getPane: () => pane as unknown as ThreadPane,
    stick,
    getListRef: () => (listRefPresent ? listRef : undefined),
    getScrollEl: () => scrollEl,
    getRevealedNodes: () => nodes,
    getGroupedNodes: () => nodes,
    windowVerified: () => windowVerified,
    resolveTimelineNode: (itemId, list) => {
      const index = list.findIndex((node) => (node as { item?: { id?: string } }).item?.id === itemId);
      return index < 0 ? null : { index, itemId };
    },
    persistSizePriorsExact,
    resetAutoLoadGates,
  });
  restoreRef = restore;

  return {
    restore,
    stick,
    geom,
    scrollEl,
    onWarmupArmed,
    persistSizePriorsExact,
    resetAutoLoadGates,
    pane,
    setListRefPresent(present: boolean) {
      listRefPresent = present;
    },
    setWindowVerified(verified: boolean) {
      windowVerified = verified;
    },
    deliverGeometry(height = geom.contentHeight) {
      publish({
        height,
        width: 800,
        windowMeasured: false,
        maxFirstMeasureCorrectionPx: 0,
        viewportHeight: geom.clientHeight,
      });
    },
    destroy() {
      stick.detach();
      scrollEl.remove();
    },
  };
}

/** Mount the pane on a thread, the way pane.switchThread leaves it. */
function mountThread(h: Harness, threadId: string, itemCount = 3): void {
  h.pane.threadId = threadId;
  h.pane.scrollStateKey = threadId;
  h.pane.items = Array.from({ length: itemCount }, (_, i) => ({ id: `${threadId}-${i}` }));
  h.pane.loading = false;
}

describe('timeline restore switch edges', () => {
  let originalRO: typeof ResizeObserver | undefined;
  let harness: Harness | undefined;

  beforeEach(() => {
    MockResizeObserver.instances = [];
    originalRO = globalThis.ResizeObserver;
    (globalThis as unknown as { ResizeObserver: typeof MockResizeObserver }).ResizeObserver =
      MockResizeObserver;
  });

  afterEach(() => {
    harness?.destroy();
    harness = undefined;
    if (originalRO) {
      (globalThis as unknown as { ResizeObserver: typeof ResizeObserver }).ResizeObserver = originalRO;
    }
  });

  it('arms warm-up and the restore snap on the FIRST mount of a populated pane', () => {
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-first-mount');

    h.restore.handleSwitchEdgePre('thread-first-mount', 0);

    expect(h.onWarmupArmed).toHaveBeenCalledTimes(1);
    expect(h.resetAutoLoadGates).toHaveBeenCalledTimes(1);
    expect(h.stick.owner).toBe('restoring');
    expect(h.stick.isWarm).toBe(false);

    h.restore.maybeRestoreAfterFlush();

    // The restore executed: finishRestore('bottom') passed the
    // consent gate and landed the viewport on the bottom target.
    expect(h.restore.restoredThreadId).toBe('thread-first-mount');
    expect(h.geom.scrollTop).toBe(400);
    expect(h.stick.owner).toBe('following');
  });

  it('restores a cached thread only after its window is verified', () => {
    const h = (harness = makeHarness([leaf('a'), leaf('b'), leaf('c')]));
    mountThread(h, 'thread-pending');
    h.setWindowVerified(false);
    h.restore.handleSwitchEdgePre('thread-pending', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.restore.restoredThreadId).toBeNull();
    expect(h.geom.scrollTop).toBe(0);

    h.setWindowVerified(true);
    h.restore.maybeRestoreAfterFlush();
    expect(h.restore.restoredThreadId).toBe('thread-pending');
    expect(h.geom.scrollTop).toBe(400);
  });

  it('reaches the true bottom on the first geometry sample alone', () => {
    // The Fix A + Fix B integration: the virtualizer's subscription
    // replays one sample before the restore effect runs, and nothing
    // else arrives. The surface must still end up at the true bottom —
    // no second geometry change to rescue it.
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-first-sample');

    h.restore.handleSwitchEdgePre('thread-first-sample', 0);
    // The replayed sample lands while the defensive escape is up, so it
    // deliberately writes nothing.
    h.deliverGeometry();
    expect(h.geom.scrollTop).toBe(0);

    h.restore.maybeRestoreAfterFlush();

    expect(h.geom.scrollTop).toBe(400);
  });

  it('materializes a placeholder without the warm gate or a restore snap', () => {
    const nodes: TimelineNode[] = [];
    const h = (harness = makeHarness(nodes));

    // Draft placeholder first: no thread, nothing to anchor against.
    h.restore.handleSwitchEdgePre(null, 0);
    expect(h.stick.owner).toBe('following');

    mountThread(h, 'thread-materialized', 1);
    h.pane.thread = { isDraft: true };
    h.restore.handleSwitchEdgePre('thread-materialized', 0);

    // Optimistic: the row renders immediately (warm gate skipped), the
    // controller claims the bottom, and no restore consent is armed
    // because there is no measurement cascade to restore across.
    expect(h.onWarmupArmed).not.toHaveBeenCalled();
    expect(h.stick.isWarm).toBe(true);
    expect(h.stick.owner).toBe('following');
  });

  it('re-arms and resets the restore session on a thread switch', () => {
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-one');
    h.restore.handleSwitchEdgePre('thread-one', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.restore.restoredThreadId).toBe('thread-one');
    h.onWarmupArmed.mockClear();

    mountThread(h, 'thread-two');
    h.restore.handleSwitchEdgePre('thread-two', 0);

    expect(h.restore.restoredThreadId).toBeNull();
    expect(h.onWarmupArmed).toHaveBeenCalledTimes(1);
    expect(h.stick.owner).toBe('restoring');
    expect(h.stick.isWarm).toBe(false);

    h.geom.scrollTop = 0;
    h.restore.maybeRestoreAfterFlush();
    expect(h.geom.scrollTop).toBe(400);
  });

  it('takes the same path for a same-thread re-switch, and no path at all for a repeat edge', () => {
    // A forced in-place reload (revert / refresh) keeps pane.threadId
    // and bumps pane.switchGeneration.
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-reload');
    h.restore.handleSwitchEdgePre('thread-reload', 0);
    h.restore.maybeRestoreAfterFlush();
    h.onWarmupArmed.mockClear();
    h.resetAutoLoadGates.mockClear();

    // The effect.pre re-running over an unchanged edge must do nothing.
    h.restore.handleSwitchEdgePre('thread-reload', 0);
    expect(h.onWarmupArmed).not.toHaveBeenCalled();
    expect(h.resetAutoLoadGates).not.toHaveBeenCalled();
    expect(h.restore.restoredThreadId).toBe('thread-reload');

    h.restore.handleSwitchEdgePre('thread-reload', 1);
    expect(h.restore.restoredThreadId).toBeNull();
    expect(h.onWarmupArmed).toHaveBeenCalledTimes(1);
    expect(h.stick.owner).toBe('restoring');
  });

  it('leaves the reader alone when a gesture escapes between the arm and the restore', () => {
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-escaped');

    h.restore.handleSwitchEdgePre('thread-escaped', 0);
    // A real upward wheel on the surface: it clears the one-shot restore
    // consent the arm just set (utils/scroll/intent.ts § Restore-snap
    // consent), which is the load-bearing distinguisher between the
    // arm's own defensive escape and a user who has actually escaped.
    h.scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, bubbles: true }));
    h.geom.scrollTop = 120;

    h.restore.maybeRestoreAfterFlush();

    expect(h.geom.scrollTop).toBe(120);

    // And a repeat pass over the same edge (the effect.pre re-running on
    // any pane read) must not re-arm and snap them down either.
    h.restore.handleSwitchEdgePre('thread-escaped', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.geom.scrollTop).toBe(120);
  });

  it('does not start a saved-anchor lookup after the reader has moved during verification', async () => {
    const h = (harness = makeHarness([leaf('a'), leaf('b'), leaf('c')]));
    mountThread(h, 'verifying');
    setThreadScrollSnapshot('verifying', { kind: 'anchor', itemId: 'c', offsetTop: 40 });
    const load = vi.spyOn(h.pane, 'loadUntilItem');
    h.setWindowVerified(false);
    h.restore.handleSwitchEdgePre('verifying', 0);
    h.restore.maybeRestoreAfterFlush();
    h.scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
    h.geom.scrollTop = 120;
    h.scrollEl.dispatchEvent(new Event('scroll'));
    h.setWindowVerified(true);
    h.restore.maybeRestoreAfterFlush();
    await tick();
    expect(load).not.toHaveBeenCalled();
    expect(h.stick.owner).toBe('reading');
    expect(h.geom.scrollTop).toBe(120);
  });

  it('starts following a new thread while an old anchor lookup is still outstanding', async () => {
    const h = (harness = makeHarness([leaf('a'), leaf('b'), leaf('c')]));
    mountThread(h, 'outgoing');
    setThreadScrollSnapshot('outgoing', { kind: 'anchor', itemId: 'b', offsetTop: 40 });
    let complete!: () => void;
    h.pane.loadUntilItem = () => new Promise((resolve) => { complete = () => resolve('missing'); });
    h.restore.handleSwitchEdgePre('outgoing', 0);
    h.restore.maybeRestoreAfterFlush();
    await tick();
    expect(complete).toBeTypeOf('function');

    mountThread(h, 'incoming');
    h.restore.handleSwitchEdgePre('incoming', 1);
    h.restore.maybeRestoreAfterFlush();
    expect(h.stick.isSticky).toBe(true);
    h.geom.scrollHeight += 64;
    h.stick.observe('content');
    expect(h.geom.scrollTop).toBe(464);
    complete();
    await tick();
    expect(h.geom.scrollTop).toBe(464);
  });

  it('a newer navigation ends the restore even if its page has no rows to land on', async () => {
    const h = (harness = makeHarness([leaf('a'), leaf('b')]));
    mountThread(h, 'paging');
    setThreadScrollSnapshot('paging', { kind: 'anchor', itemId: 'b', offsetTop: 40 });
    h.restore.handleSwitchEdgePre('paging', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.stick.owner).toBe('restoring');
    h.restore.beginNavigation();
    await tick();
    expect(h.stick.owner).toBe('reading');
  });

  it('a scroll inside the pending window does not overwrite the anchor snapshot', async () => {
    // The anchor path sets `restoredThreadId` before its awaits, so the
    // restored-guard no longer stops a save. A scroll event landing in
    // that window carries the switch's own motion, not a reader
    // position, and saving it would destroy the snapshot the in-flight
    // restore is still trying to reach.
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-anchor-hold');
    setThreadScrollSnapshot('thread-anchor-hold', { kind: 'anchor', itemId: 'c', offsetTop: 40 });

    h.restore.handleSwitchEdgePre('thread-anchor-hold', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.stick.owner).toBe('restoring');

    // The switch's own scroll event, before the restore's awaits resolve.
    h.geom.scrollTop = 0;
    h.restore.saveScrollSnapshot();

    expect(getThreadScrollSnapshot('thread-anchor-hold')).toEqual({
      kind: 'anchor',
      itemId: 'c',
      offsetTop: 40,
    });

    await tick();
    await tick();
    await tick();
    expect(h.stick.owner).toBe('reading');
  });

  it('a no-listref bail leaves no restore consent behind', async () => {
    // The virtualizer handle can go away across the restore's own
    // `await tick()`. That bail places nothing, so it owes the consent:
    // left armed, the chip stays hidden and every later non-restore
    // placement is refused.
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-no-listref');
    setThreadScrollSnapshot('thread-no-listref', { kind: 'anchor', itemId: 'c', offsetTop: 40 });

    h.restore.handleSwitchEdgePre('thread-no-listref', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.stick.owner).toBe('restoring');

    h.setListRefPresent(false);
    await tick();
    await tick();

    expect(h.stick.owner).toBe('reading');
    expect(h.geom.scrollTop).toBe(0);
  });
  it('tracks the reading line on each move without copying measured rows', () => {
    const h = (harness = makeHarness([leaf('a'), leaf('b'), leaf('c')]));
    mountThread(h, 'thread-cadence');
    h.restore.handleSwitchEdgePre('thread-cadence', 0);
    h.restore.maybeRestoreAfterFlush();
    h.stick.stopFollowing();
    h.persistSizePriorsExact.mockClear();

    h.geom.scrollTop = 133;
    h.restore.saveScrollSnapshot();
    expect(getThreadScrollSnapshot('thread-cadence')).toEqual({ kind: 'anchor', itemId: 'b', offsetTop: -33 });
    h.geom.scrollTop = 87;
    h.restore.saveScrollSnapshot();
    expect(getThreadScrollSnapshot('thread-cadence')).toEqual({ kind: 'anchor', itemId: 'a', offsetTop: -87 });
    expect(h.persistSizePriorsExact).not.toHaveBeenCalled();
  });

  it('saves the end of an older loaded window as an anchor until newer history is loaded', () => {
    const h = (harness = makeHarness([leaf('a'), leaf('b'), leaf('c')]));
    mountThread(h, 'older-window');
    h.restore.handleSwitchEdgePre('older-window', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.stick.owner).toBe('following');
    h.pane.hasMoreNewer = true;
    h.restore.saveScrollSnapshot();
    expect(getThreadScrollSnapshot('older-window')?.kind).toBe('anchor');
    h.pane.hasMoreNewer = false;
    h.restore.saveScrollSnapshot();
    expect(getThreadScrollSnapshot('older-window')).toEqual({ kind: 'bottom' });
  });

  it('cancels an async anchor restore when a real wheel or selection scroll lands during loadUntilItem', async () => {
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-anchor-cancel');
    setThreadScrollSnapshot('thread-anchor-cancel', { kind: 'anchor', itemId: 'missing-until-loaded', offsetTop: 40 });

    let resolveLoad: ((status: 'loaded' | 'missing') => void) | undefined;
    h.pane.loadUntilItem = () => new Promise<'loaded' | 'missing'>((resolve) => {
      resolveLoad = resolve;
    });

    h.restore.handleSwitchEdgePre('thread-anchor-cancel', 0);
    h.restore.maybeRestoreAfterFlush();
    await tick();
    expect(resolveLoad).toBeTypeOf('function');

    // Real selection autoscroll sequence while loadUntilItem is in flight.
    document.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, buttons: 1, pointerType: 'mouse' }));
    const fakeRange = { commonAncestorContainer: h.scrollEl } as unknown as Range;
    const selSpy = vi.spyOn(window, 'getSelection').mockReturnValue({
      rangeCount: 1,
      getRangeAt: () => fakeRange,
    } as unknown as Selection);
    try {
      h.geom.scrollTop = 180;
      h.scrollEl.dispatchEvent(new Event('scroll'));
    } finally {
      selSpy.mockRestore();
      document.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, buttons: 0, pointerType: 'mouse' }));
    }

    // Resolving as 'missing' would fall back to restoreToBottom() without the
    // attributed-input -> gesture-epoch guard.
    resolveLoad!('missing');
    await tick();
    await tick();

    expect(h.geom.scrollTop).toBe(180);
    expect(h.stick.owner).toBe('reading');
  });

  it('preserveViewportBottom yields without restoring when a reader gesture lands during its tick', async () => {
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-preserve-bottom-yield');
    h.restore.handleSwitchEdgePre('thread-preserve-bottom-yield', 0);
    h.restore.maybeRestoreAfterFlush();
    expect(h.stick.owner).toBe('following');

    const scrollToIndex = vi.fn();
    const listRef = {
      getScrollOffset: () => h.geom.scrollTop,
      getViewportSize: () => h.geom.clientHeight,
      findItemIndex: (offset: number) => Math.min(Math.floor(offset / ROW_PX), nodes.length - 1),
      getItemOffset: (index: number) => index * ROW_PX,
      sizeAt: () => ROW_PX,
      scrollToIndex,
    } as unknown as TimelineVirtualizerHandle;

    const anchor = createTimelineWindowAnchor({
      getPane: () => ({ ...h.pane, switchGeneration: 0, hasMoreNewer: false }) as unknown as PaneSession & TimelineWindow,
      stick: h.stick,
      getListRef: () => listRef,
      getScrollEl: () => h.scrollEl,
      getRevealedNodes: () => nodes,
      findTimelineNodeIndex: (itemId) =>
        nodes.findIndex((node) => (node as { item?: { id?: string } }).item?.id === itemId),
      saveScrollSnapshot: () => h.restore.saveScrollSnapshot(),
      beginHold: () => h.restore.beginHold(),
    });

    const change = vi.fn();
    anchor.preserveViewportBottom(change, { source: 'reader', runId: 'a' });
    expect(change).toHaveBeenCalledTimes(1);

    // Real reader wheel-up lands before the post-tick restore runs.
    h.scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, bubbles: true }));
    h.geom.scrollTop = 220;
    h.scrollEl.dispatchEvent(new Event('scroll'));

    await tick();
    await tick();
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));

    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(h.geom.scrollTop).toBe(220);
    expect(h.stick.owner).toBe('reading');
  });

  it('thread -> placeholder resets cached scroll metrics and observer baseline', () => {
    const nodes = [leaf('a'), leaf('b'), leaf('c')];
    const h = (harness = makeHarness(nodes));
    mountThread(h, 'thread-populated');
    h.restore.handleSwitchEdgePre('thread-populated', 0);
    h.restore.maybeRestoreAfterFlush();
    // Simulate a populated thread whose cached metrics report scrollable overflow (1000 > 600)
    // and whose scrollTop was moved to 0 before clicking New thread.
    h.deliverGeometry(1000);
    h.geom.scrollTop = 0;

    // Click New thread (thread -> placeholder): handleSwitchEdgePre runs while
    // scrollEl still carries the outgoing thread's 1000px geometry.
    h.pane.threadId = null;
    h.pane.scrollStateKey = null;
    h.pane.items = [];
    h.restore.handleSwitchEdgePre(null, 1);

    // Virtualizer unmounts on placeholder, shrinking the DOM to non-scrollable.
    h.setListRefPresent(false);
    h.geom.scrollHeight = 600;
    h.geom.contentHeight = 600;
    h.geom.scrollTop = 0;

    // Wheel-up / PageUp on the empty new-thread screen must NOT read stale
    // cached scrollHeight > clientHeight and escape stick-to-bottom.
    h.scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, bubbles: true }));
    h.scrollEl.dispatchEvent(new KeyboardEvent('keydown', { key: 'PageUp', bubbles: true }));
    expect(h.stick.owner).toBe('following');

    // Sending the first message materializes a new thread; its first geometry
    // delivery must take the firstFire snap path (not diff against the old
    // thread's 1000px baseline).
    h.pane.thread = { isDraft: true };
    h.pane.threadId = 'thread-new';
    h.pane.scrollStateKey = 'thread-new';
    h.pane.items = [leaf('first')];
    h.restore.handleSwitchEdgePre('thread-new', 2);
    h.setListRefPresent(true);
    h.geom.scrollHeight = 800;
    h.geom.contentHeight = 800;
    h.geom.scrollTop = 0;
    h.deliverGeometry(800);
    expect(h.geom.scrollTop).toBe(200);
    expect(h.stick.owner).toBe('following');
  });

});
