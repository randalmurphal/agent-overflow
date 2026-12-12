// The controller supplies travel and gestures. Automatic placement
// and layout compensation cannot initiate another edge request.

import { tick } from 'svelte';
import type {
  PaneSession,
  ScrollHost,
  TimelineSource,
  TimelineWindow,
} from '../../stores/threadPaneRoles';
import type { UseStickToBottomController } from '../../utils/scroll/index.svelte';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
import type { TimelineNode } from '../../utils/subagentGrouping';
import { ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS } from '../../stores/threadPaneShared';
import {
  autoLoadZonesDisjoint,
  bottomEdgeGeometry,
  createAutoLoadGate,
  isWithinBottomTriggerZone,
  isWithinTopTriggerZone,
  type AutoLoadZoneThresholds,
} from './timelineScroll';

// Auto-load trigger thresholds, shared by both edges. Older: when the
// user scrolls within AUTO_LOAD_OFFSET_PX of the TOP and the topmost
// rendered row is one of the first AUTO_LOAD_INDEX_THRESHOLD nodes, fire
// `pane.loadOlder()`. Newer: the mirror at the BOTTOM fires
// `pane.loadNewer()`. Either way the next batch slots in before the user
// runs out of buffer. The index gate keeps an idle small-thread render
// from auto-loading just because the whole thing fits in viewport.
//
// Older additionally fires from an upward gesture (wheel, key, touch)
// regardless of geometry: a window whose rows collapse into a few runs
// can be shorter than the zones, and a reader parked at scrollTop 0
// produces no scroll event at all. Intent is the gate there, so the
// gesture is only honored when it moves toward the top.
const AUTO_LOAD_OFFSET_PX = 800;
const AUTO_LOAD_INDEX_THRESHOLD = 5;
const AUTO_LOAD_ZONE: AutoLoadZoneThresholds = {
  offsetThreshold: AUTO_LOAD_OFFSET_PX,
  indexThreshold: AUTO_LOAD_INDEX_THRESHOLD,
};

type PagingList = Pick<TimelineVirtualizerHandle,
  'getViewportSize' | 'getScrollSize' | 'getScrollOffset' | 'findItemIndex' | 'scrollToIndex'>;
type Viewport = Pick<HTMLDivElement, 'scrollHeight' | 'clientHeight'>;

export interface TimelinePagingOptions {
  getPane(): PaneSession & TimelineWindow & ScrollHost & Pick<TimelineSource, 'items'>;
  stick: Pick<UseStickToBottomController, 'readAt' | 'jumpToBottom'>;
  getListRef(): PagingList | undefined;
  getScrollEl(): Viewport | undefined;
  getRevealedNodes(): TimelineNode[];
  getRestoredThreadId(): string | null;
  /** The restore session's navigation lifetime (`TimelineRestore`). */
  beginNavigation(): () => boolean;
  saveScrollSnapshot(): void;
}

export interface TimelinePaging {
  readerMove(offset: number, delta: number): boolean;
  /** Arm both edges. Upward input probes even if already clamped at the top. */
  readerGesture(direction: -1 | 0 | 1): boolean;
  /**
   * Height-driven fill, run from the quiet scheduler. A page is sized in
   * rows, and a window whose rows collapse into a few activity runs can
   * be shorter than the viewport plus both auto-load zones — a height at
   * which no scroll offset ever reaches a trigger, so the reader sits
   * under a "Load older" button with most of the screen empty. Pages one
   * section per pass until the window is tall enough, there is nothing
   * more to page, or the window holds what retention would cut anyway.
   * Returns whether it started a load.
   *
   * Estimates can make a tall window look short. Wait for measured rows.
   */
  maybeFillViewport(): boolean;
  /** True when measurement unblocks a deferred fill. */
  noteMeasurement(measured: boolean): boolean;
  handleLoadOlder(): Promise<void>;
  handleLoadNewer(): Promise<void>;
  jumpToLatest(): Promise<void>;
  resetGates(): void;
}

function pageGates() {
  return { older: createAutoLoadGate(), newer: createAutoLoadGate() };
}

export function createTimelinePaging(options: TimelinePagingOptions): TimelinePaging {
  let gates = pageGates();
  let measurement: 'pending' | 'fill-requested' | 'measured' = 'pending';

  // Use the list's content box. Scroller padding cancels out of the range.
  function scrollGeometry(list: PagingList, viewport: Viewport): Viewport {
    const clientHeight = list.getViewportSize();
    return clientHeight > 0 ? { scrollHeight: list.getScrollSize(), clientHeight } : viewport;
  }

  function maybeAutoLoadOlder(offset: number, movingUp: boolean): boolean {
    const pane = options.getPane();
    const listRef = options.getListRef();
    const viewport = options.getScrollEl();
    if (!listRef || !viewport || !pane.hasMoreHistory) return false;
    const load = gates.older.shouldLoad({
      hasMore: pane.hasMoreHistory,
      loading: pane.loadingOlder,
      stalled: pane.olderStalled,
      floorCursor: pane.oldestLoadedCursor,
      restoredThreadId: options.getRestoredThreadId(),
      threadId: pane.scrollStateKey,
      inTriggerZone: () => {
        if (!isWithinTopTriggerZone(offset, AUTO_LOAD_ZONE, () => listRef.findItemIndex(offset))) return false;
        if (movingUp) return true;
        const { scrollHeight, clientHeight } = scrollGeometry(listRef, viewport);
        return autoLoadZonesDisjoint(scrollHeight - clientHeight, AUTO_LOAD_ZONE);
      },
    });
    if (load) void loadPage('older');
    return load;
  }

  function maybeAutoLoadNewer(offset: number): boolean {
    const pane = options.getPane();
    const listRef = options.getListRef();
    const viewport = options.getScrollEl();
    if (!listRef || !viewport || !pane.hasMoreNewer) return false;
    const load = gates.newer.shouldLoad({
      hasMore: pane.hasMoreNewer,
      loading: pane.loadingNewer,
      stalled: pane.newerStalled,
      floorCursor: pane.newestLoadedCursor,
      restoredThreadId: options.getRestoredThreadId(),
      threadId: pane.scrollStateKey,
      inTriggerZone: () => {
        const { scrollHeight, clientHeight } = scrollGeometry(listRef, viewport);
        if (!autoLoadZonesDisjoint(scrollHeight - clientHeight, AUTO_LOAD_ZONE)) return false;
        const edge = bottomEdgeGeometry(scrollHeight, clientHeight, offset);
        return isWithinBottomTriggerZone(
          edge.distanceFromBottom,
          options.getRevealedNodes().length,
          AUTO_LOAD_ZONE,
          () => listRef.findItemIndex(edge.bottomProbeOffset),
        );
      },
    });
    if (load) void loadPage('newer');
    return load;
  }

  function maybeFillViewport(): boolean {
    const pane = options.getPane();
    const viewport = options.getScrollEl();
    // A hidden pane reports no height; filling against zero would page
    // the whole thread in behind a screen nobody is looking at.
    if (!options.getListRef() || !viewport || viewport.clientHeight <= 0) return false;
    if (pane.items.length >= ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS) return false;
    // An empty window has nothing to measure.
    if (measurement !== 'measured') {
      measurement = options.getRevealedNodes().length > 0 ? 'fill-requested' : 'pending';
      if (measurement === 'fill-requested') return false;
    }
    if (viewport.scrollHeight >= viewport.clientHeight + 2 * AUTO_LOAD_OFFSET_PX) return false;
    // Older first: the reader entered at the tail, so history is what a
    // short window is missing. Newer only exists after a jump away from it.
    // A stalled edge (its last page failed or went nowhere) waits for the
    // edge to move, as auto-load does: this pass reruns on every scheduler
    // lap, and would otherwise send that page again on each one.
    if (pane.hasMoreHistory && !pane.loadingOlder && !pane.olderStalled) {
      void loadPage('older');
      return true;
    }
    if (pane.hasMoreNewer && !pane.loadingNewer && !pane.newerStalled) {
      void loadPage('newer');
      return true;
    }
    return false;
  }

  function noteMeasurement(measured: boolean): boolean {
    const fillDue = measured && measurement === 'fill-requested';
    if (measured) measurement = 'measured';
    else if (measurement === 'measured') measurement = 'pending';
    return fillDue;
  }

  // The virtualizer compensates the head change against the reader's
  // position at delivery. Only the newer button requests a jump.
  async function loadPage(action: 'older' | 'newer' | 'jump-newer'): Promise<void> {
    if (!options.getListRef()) return;
    const current = gates;
    const pane = options.getPane();
    const claim = action === 'jump-newer' ? options.beginNavigation() : null;
    const edge = action === 'older' ? 'older' : 'newer';
    const result = edge === 'older' ? await pane.loadOlder() : await pane.loadNewer();
    if (result.status === 'stale') return;
    await tick();
    if (gates !== current) return;
    current[edge].disarm();

    if (claim) {
      const list = options.getListRef();
      const lastIndex = options.getRevealedNodes().length - 1;
      if (!list || result.status !== 'loaded' || lastIndex < 0 || !claim()) return;
      options.stick.readAt({ list, index: lastIndex, align: 'end' });
    }
    options.saveScrollSnapshot();
  }

  async function jumpToLatest(): Promise<void> {
    const claim = options.beginNavigation();
    const pane = options.getPane();
    const loaded = pane.hasMoreNewer ? await pane.loadRecentTail() : true;
    await tick();
    if (!loaded || !claim()) return;
    options.stick.jumpToBottom();
    options.saveScrollSnapshot();
  }

  function readerGesture(direction: -1 | 0 | 1): boolean {
    gates.older.armOnGesture();
    gates.newer.armOnGesture();
    if (direction >= 0) return false;
    const list = options.getListRef();
    return !!list && maybeAutoLoadOlder(list.getScrollOffset(), true);
  }

  function resetGates(): void {
    gates = pageGates();
    if (measurement === 'fill-requested') measurement = 'pending';
  }

  return {
    readerMove(offset, delta) {
      // The newer edge is eligible only when the zones are disjoint,
      // so an offset in the top band can only ever load older history.
      return offset < AUTO_LOAD_OFFSET_PX
        ? maybeAutoLoadOlder(offset, delta < 0)
        : maybeAutoLoadNewer(offset);
    },
    readerGesture,
    maybeFillViewport,
    noteMeasurement,
    handleLoadOlder: () => loadPage('older'),
    handleLoadNewer: () => loadPage('jump-newer'),
    jumpToLatest,
    resetGates,
  };
}
