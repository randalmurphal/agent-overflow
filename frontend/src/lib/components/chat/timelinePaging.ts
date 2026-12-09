// Load-older / load-newer paging for MessageTimeline: the auto-load
// probes fired from the scroll handler, the explicit "Load older/newer
// messages" buttons, and the "Jump to latest" action. Owns the two
// direction-agnostic auto-load gates (see timelineScroll.ts's
// `createAutoLoadGate`) so each user scroll gesture loads exactly one
// section per direction, not a cascade.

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
import { ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS, type LoadOlderResult } from '../../stores/threadPaneShared';
import {
  autoLoadZonesDisjoint,
  bottomEdgeGeometry,
  createAutoLoadGate,
  isWithinBottomTriggerZone,
  isWithinTopTriggerZone,
  type AutoLoadGate,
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

export interface TimelinePagingOptions {
  getPane(): PaneSession & TimelineWindow & ScrollHost & Pick<TimelineSource, 'items'>;
  stick: UseStickToBottomController;
  getListRef(): TimelineVirtualizerHandle | undefined;
  getScrollEl(): HTMLDivElement | undefined;
  getRevealedNodes(): TimelineNode[];
  /** Whether every row the virtualizer mounted has measured (its latest
   * content-geometry sample's `windowMeasured`). */
  isWindowMeasured(): boolean;
  getRestoredThreadId(): string | null;
  /** The restore session's navigation lifetime (`TimelineRestore`). */
  beginNavigation(): number;
  claimNavigation(token: number): boolean;
  saveScrollSnapshot(): void;
}

export interface TimelinePaging {
  maybeAutoLoadOlder(offset: number): boolean;
  /**
   * Upward user gesture (wheel up, ArrowUp/PageUp/Home, touch drag down).
   * Arms the older gate and probes it at the current offset, so a reader
   * who is already at the top, or in a window too short for the scroll
   * path's geometry, still pages older.
   */
  probeOlderOnUpwardGesture(): boolean;
  maybeAutoLoadNewer(offset: number): boolean;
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
   * Decides on measured rows only. Estimated heights can call a window short
   * that is not, and the load's pause lease would hold a pinned reader where
   * the estimates put the bottom while the rows measure taller under it.
   */
  maybeFillViewport(): boolean;
  /**
   * The window just measured. True when a fill stood down for it, so the
   * caller schedules one more pass; false otherwise.
   */
  noteWindowMeasured(): boolean;
  handleLoadOlder(): Promise<void>;
  handleLoadNewer(): Promise<void>;
  handleLoadNewerAuto(): Promise<void>;
  jumpToLatest(): Promise<void>;
  /** Re-arm both gates on a real user gesture (wheel/touchmove/keydown). */
  armGatesOnUserGesture(): void;
  /** Reset both gates on a thread switch. */
  resetGates(): void;
  /** Unmount: releases both gates' cooldown timers. */
  dispose(): void;
}

export function createTimelinePaging(options: TimelinePagingOptions): TimelinePaging {
  const autoLoadOlderGate = createAutoLoadGate();
  const autoLoadNewerGate = createAutoLoadGate();
  // Last scroll offset the older probe saw; a decreasing offset is the
  // reader moving toward the top, the intent that lets the probe fire in
  // a window too short for disjoint zones.
  let lastOlderProbeOffset: number | null = null;
  // A fill pass stood down because the window had not measured yet.
  let fillAwaitsMeasurement = false;

  // Read-free scroll geometry on the 60Hz scroll path: the virtualizer tracks
  // total content size and content-box viewport size whose difference matches
  // `scrollHeight - clientHeight` (scroller padding cancels from both). Falls
  // back to DOM reads before the first RO delivery or in unit-test stubs.
  function scrollGeometry(
    listRef: TimelineVirtualizerHandle,
    viewport: HTMLDivElement,
  ): { scrollHeight: number; clientHeight: number } {
    if (
      typeof listRef.getViewportSize === 'function'
      && typeof listRef.getTotalSize === 'function'
    ) {
      const clientHeight = listRef.getViewportSize();
      if (clientHeight > 0) {
        const total = listRef.getTotalSize();
        return { scrollHeight: Math.max(total, clientHeight), clientHeight };
      }
    }
    return { scrollHeight: viewport.scrollHeight, clientHeight: viewport.clientHeight };
  }

  // Auto-load-older trigger. Fires `pane.loadOlder()` when the user is
  // reading near the top of the loaded window, so older items page in
  // before they hit a wall. The "Load older messages" button at the top of
  // the timeline is the explicit fallback when auto-load is bypassed (no
  // progress, fast-skip past the threshold, etc.). Returns whether it fired.
  function maybeAutoLoadOlder(offset: number, gestureUp = false): boolean {
    const movingUp = gestureUp
      || (lastOlderProbeOffset !== null && offset < lastOlderProbeOffset);
    lastOlderProbeOffset = offset;
    // Cheap pre-check before building the gate-state object + zone closure
    // on every scroll frame. `shouldLoad`'s own `!hasMore` check remains the
    // authoritative gate; this just keeps the allocation off the hot path.
    const pane = options.getPane();
    const listRef = options.getListRef();
    const viewport = options.getScrollEl();
    if (!listRef || !viewport || !pane.hasMoreHistory) return false;
    // Degenerate geometry: with the top and bottom zones overlapping, a
    // scroll offset alone cannot express WHICH edge the reader is heading
    // for, and auto-firing on any offset there is what evicted a live
    // streaming tail (see autoLoadZonesDisjoint). Direction can: only an
    // upward move fires in that state.
    if (!movingUp) {
      const geom = scrollGeometry(listRef, viewport);
      if (!autoLoadZonesDisjoint(geom.scrollHeight - geom.clientHeight, AUTO_LOAD_ZONE)) {
        return false;
      }
    }
    if (
      !autoLoadOlderGate.shouldLoad({
        hasMore: pane.hasMoreHistory,
        loading: pane.loadingOlder,
        stalled: pane.olderStalled,
        floorCursor: pane.oldestLoadedCursor,
        restoredThreadId: options.getRestoredThreadId(),
        // Identity, not a thread id: restore bookkeeping is keyed by the
        // pane's scroll-state key (see timelineRestore).
        threadId: pane.scrollStateKey,
        inTriggerZone: () =>
          isWithinTopTriggerZone(offset, AUTO_LOAD_ZONE, () => listRef.findItemIndex(offset)),
      })
    )
      return false;
    void handleLoadOlder();
    return true;
  }

  // Auto-load-newer trigger — mirror of older at the bottom edge. Fires
  // `pane.loadNewer()` when the user scrolls within the prefetch zone of
  // the loaded window's bottom while more recent history is unloaded
  // (`hasMoreNewer`, set after a streaming prune dropped newer rows or
  // after a search jump into the middle). Returns whether it fired.
  function maybeAutoLoadNewer(offset: number): boolean {
    // Cheap pre-check (mirror of maybeAutoLoadOlder): `hasMoreNewer` is false
    // for most of a thread's life, so this keeps the gate-state object + zone
    // closure off the per-frame path until the user has actually paged away
    // from the tail. `shouldLoad`'s `!hasMore` check stays authoritative.
    const pane = options.getPane();
    const listRef = options.getListRef();
    const viewport = options.getScrollEl();
    if (!listRef || !viewport || !pane.hasMoreNewer) return false;
    // Same degenerate-geometry stand-down as maybeAutoLoadOlder.
    const geom = scrollGeometry(listRef, viewport);
    if (!autoLoadZonesDisjoint(geom.scrollHeight - geom.clientHeight, AUTO_LOAD_ZONE))
      return false;
    if (
      !autoLoadNewerGate.shouldLoad({
        hasMore: pane.hasMoreNewer,
        loading: pane.loadingNewer,
        stalled: pane.newerStalled,
        floorCursor: pane.newestLoadedCursor,
        restoredThreadId: options.getRestoredThreadId(),
        // Identity, not a thread id: restore bookkeeping is keyed by the
        // pane's scroll-state key (see timelineRestore).
        threadId: pane.scrollStateKey,
        inTriggerZone: () => {
          const edge = bottomEdgeGeometry(geom.scrollHeight, geom.clientHeight, offset);
          return isWithinBottomTriggerZone(
            edge.distanceFromBottom,
            options.getRevealedNodes().length,
            AUTO_LOAD_ZONE,
            () => listRef.findItemIndex(edge.bottomProbeOffset),
          );
        },
      })
    )
      return false;
    void handleLoadNewerAuto();
    return true;
  }

  function maybeFillViewport(): boolean {
    const pane = options.getPane();
    const viewport = options.getScrollEl();
    // A hidden pane reports no height; filling against zero would page
    // the whole thread in behind a screen nobody is looking at.
    if (!options.getListRef() || !viewport || viewport.clientHeight <= 0) return false;
    if (pane.items.length >= ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS) return false;
    // An empty window has nothing to measure.
    if (options.getRevealedNodes().length > 0 && !options.isWindowMeasured()) {
      fillAwaitsMeasurement = true;
      return false;
    }
    fillAwaitsMeasurement = false;
    if (viewport.scrollHeight >= viewport.clientHeight + 2 * AUTO_LOAD_OFFSET_PX) return false;
    // Older first: the reader entered at the tail, so history is what a
    // short window is missing. Newer only exists after a jump away from it.
    // A stalled edge (its last page failed or went nowhere) waits for the
    // edge to move, as auto-load does: this pass reruns on every scheduler
    // lap, and would otherwise send that page again on each one.
    if (pane.hasMoreHistory && !pane.loadingOlder && !pane.olderStalled) {
      void handleLoadOlder();
      return true;
    }
    if (pane.hasMoreNewer && !pane.loadingNewer && !pane.newerStalled) {
      void handleLoadNewerAuto();
      return true;
    }
    return false;
  }

  function noteWindowMeasured(): boolean {
    if (!fillAwaitsMeasurement) return false;
    fillAwaitsMeasurement = false;
    return true;
  }

  // Shared shape behind all three load handlers below, and so behind every
  // page load at an edge (auto-load, the viewport fill, both buttons):
  // pause auto-scroll for the duration of the load, run the caller's load
  // body, then disarm the gate. A thread switch mid-load skips the disarm
  // (that switch already reset the new pane's gate, so disarming here
  // would stomp on the wrong pane's state), and so does a refused page (it
  // applied nothing, so no write follows it; the gate stays armed and the
  // next scroll or gesture probes). Whether the page went anywhere is the
  // window's to record (`olderStalled` / `newerStalled`). Disarming
  // matters because each load's own follow-up write — the older prepend's
  // head-splice compensation, the newer-manual scrollToIndex, or the
  // newer-auto head-prune's compensation — is a PROGRAMMATIC scrollTop
  // write, not a user gesture, and must not re-fire the gate into a load
  // cascade; a real wheel/touch/keydown re-arms it, and the gate's own
  // 350ms cooldown is the fallback for devices where gesture detection
  // misses an event.
  async function withGuardedDisarm(
    gate: AutoLoadGate,
    body: () => Promise<LoadOlderResult['status']>,
  ): Promise<void> {
    const release = options.stick.pauseAutoScroll();
    const switchGenAtStart = options.getPane().switchGeneration;
    let status: LoadOlderResult['status'] | null = null;
    try {
      status = await body();
    } finally {
      release();
      if (options.getPane().switchGeneration === switchGenAtStart && status !== 'stale') gate.disarm();
    }
  }

  // The engine's head mutation holds the reading position through the
  // estimated prepend. The virtualizer keeps the current retained DOM row
  // stationary while newly mounted estimates measure. There is no explicit
  // pre-request restore here. Scroll input keeps the virtualizer's candidate
  // current while the request is in flight, so a user who keeps moving is
  // never pulled back to the request's starting position. The pause lease
  // keeps scrollHeight growth from re-sticking.
  //
  // Intent is not written here. A load is not a reader gesture: the
  // upward-scroll trigger has already escaped through the intent machine,
  // and the viewport fill and the button fire under a reader who may be
  // following the bottom, where the prepend lands above them and leaves
  // them following. Marking escape here showed the jump chip over a
  // bottom-pinned viewport and saved that state as the thread's snapshot.
  async function handleLoadOlder(): Promise<void> {
    if (!options.getListRef()) return;
    const pane = options.getPane();
    await withGuardedDisarm(autoLoadOlderGate, async () => {
      const result = await pane.loadOlder();
      await tick();
      options.saveScrollSnapshot();
      return result.status;
    });
  }

  // Manual "Load newer messages" button. Jumps to the end of the freshly
  // loaded page (align:'end') so the click visibly reveals newer content.
  async function handleLoadNewer(): Promise<void> {
    if (!options.getListRef()) return;
    await withGuardedDisarm(autoLoadNewerGate, async () => {
      const myToken = options.beginNavigation();
      const pane = options.getPane();
      const result = await pane.loadNewer();
      await tick();
      const currentListRef = options.getListRef();
      if (!currentListRef || result.status !== 'loaded') return result.status;
      const lastIndex = options.getRevealedNodes().length - 1;
      if (lastIndex < 0 || !options.claimNavigation(myToken)) return result.status;
      // Explicit navigation into the middle of history (more-newer may
      // remain below): escape bottom follow, then jump.
      options.stick.markEscaped();
      // scrollToIndex(end) below can land in the bottom trigger zone;
      // withGuardedDisarm's disarm keeps that programmatic scroll from
      // auto-firing another load.
      currentListRef.scrollToIndex(lastIndex, { align: 'end' });
      options.saveScrollSnapshot();
      return result.status;
    });
  }

  // Auto-load-newer path. Unlike the manual button it must NOT scroll:
  // newer rows append below the viewport (tail-grow, no shift) so the
  // reading position is unchanged, and loadNewer's head-prune holds position
  // via the engine's head-splice handling. The pause lease guards the
  // transient scrollHeight growth from a restick.
  async function handleLoadNewerAuto(): Promise<void> {
    if (!options.getListRef()) return;
    const pane = options.getPane();
    await withGuardedDisarm(autoLoadNewerGate, async () => {
      const result = await pane.loadNewer();
      await tick();
      options.saveScrollSnapshot();
      return result.status;
    });
  }

  async function jumpToLatest(): Promise<void> {
    const myToken = options.beginNavigation();
    const pane = options.getPane();
    const loaded = pane.hasMoreNewer ? await pane.loadRecentTail() : true;
    await tick();
    if (!loaded || !options.claimNavigation(myToken)) return;
    options.stick.forceStick({ reason: 'user' });
    options.saveScrollSnapshot();
  }

  function probeOlderOnUpwardGesture(): boolean {
    autoLoadOlderGate.armOnGesture();
    const listRef = options.getListRef();
    if (!listRef) return false;
    return maybeAutoLoadOlder(listRef.getScrollOffset(), true);
  }

  function armGatesOnUserGesture(): void {
    autoLoadOlderGate.armOnGesture();
    autoLoadNewerGate.armOnGesture();
  }

  function resetGates(): void {
    autoLoadOlderGate.reset();
    autoLoadNewerGate.reset();
    lastOlderProbeOffset = null;
    fillAwaitsMeasurement = false;
  }

  return {
    maybeAutoLoadOlder,
    probeOlderOnUpwardGesture,
    maybeAutoLoadNewer,
    maybeFillViewport,
    noteWindowMeasured,
    handleLoadOlder,
    handleLoadNewer,
    handleLoadNewerAuto,
    jumpToLatest,
    armGatesOnUserGesture,
    resetGates,
    dispose(): void {
      autoLoadOlderGate.dispose();
      autoLoadNewerGate.dispose();
    },
  };
}
