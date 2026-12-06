// Timeline viewport guards and anchored height transactions.
//
// `canPreserveTimelineWindow` and `visibleTimelineItemIds` are the read-only
// seams used by window cuts. The pane keeps mutation ownership: a cut keeps
// every visible row and buffers around them, and the viewport vetoes any cut
// that would still remove the row under the reader. The virtualizer handles
// coordinate preservation for surviving keyed rows.
//
// `preserveViewportBottom` runs a reader-requested height change, then
// collapsing or expanding — and holds the BOTTOM, so the change opens upward
// and the rows they were reading do not move down the page. It also keeps the
// spring out of it: an expand while stuck at the bottom would otherwise reach
// the controller as content growth and animate across the whole delta.
//
// Both reach callers through `PaneScrollController` (MessageTimeline's
// `paneScrollController` adapter), so a caller needs the pane, not the
// timeline.

import { tick } from 'svelte';
import type { PreserveViewportBottomOptions } from '../../stores/thread.svelte';
import type { PaneSession, TimelineWindow } from '../../stores/threadPaneRoles';
import type {
  RequestBottomTakeover,
  UseStickToBottomController,
} from '../../utils/scroll/index.svelte';
import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
import { collectTimelineNodeItemIds, type TimelineNode } from '../../utils/subagentGrouping';
import {
  captureTimelineAnchor,
  captureTimelineTailAnchor,
  type TimelineTailAnchor,
} from './timelineScroll';

type ViewportBottomIntent =
  | {
      mode: 'bottom';
      switchGeneration: number;
      takeover: RequestBottomTakeover;
    }
  | {
      mode: 'tail-anchor';
      switchGeneration: number;
      anchor: TimelineTailAnchor;
    }
  | {
      mode: 'engine';
      switchGeneration: number;
    };

export interface TimelineWindowAnchorOptions {
  getPane(): PaneSession & TimelineWindow;
  stick: UseStickToBottomController;
  getListRef(): TimelineVirtualizerHandle | undefined;
  getScrollEl(): HTMLDivElement | undefined;
  getRevealedNodes(): TimelineNode[];
  findTimelineNodeIndex(itemId: string): number;
  saveScrollSnapshot(): void;
  /** The restore session's hold lifetime (`TimelineRestore`). */
  beginHold(): number;
  isHoldCurrent(token: number): boolean;
}

export interface TimelineWindowAnchor {
  canPreserveTimelineWindow(keepsItem: (itemId: string) => boolean): boolean;
  visibleTimelineItemIds(): ReadonlySet<string> | null;
  restoreBottomEdge(takeover: RequestBottomTakeover): void;
  preserveViewportBottom(change: () => void, opts?: PreserveViewportBottomOptions): void;
}

export function createTimelineWindowAnchor(
  options: TimelineWindowAnchorOptions,
): TimelineWindowAnchor {
  // The reader is on the timeline's latest tail (no newer history unloaded),
  // so the bottom edge IS the anchor and no node has to be named to hold it.
  function holdingBottom(): boolean {
    return !options.getPane().hasMoreNewer && options.stick.isSticky;
  }

  function canPreserveTimelineWindow(keepsItem: (itemId: string) => boolean): boolean {
    const currentListRef = options.getListRef();
    const revealedNodes = options.getRevealedNodes();
    if (!currentListRef || !options.getScrollEl()) return true;
    if (holdingBottom() || revealedNodes.length === 0) return true;
    const anchor = captureTimelineAnchor(
      revealedNodes,
      currentListRef,
      currentListRef.getScrollOffset(),
      { clampIndex: true },
    );
    return anchor !== null && keepsItem(anchor.itemId);
  }

  // Every item the viewport shows, run and group members included. Null
  // while holding the bottom: the tail is the anchor there, and a cut
  // keeps the newest rows without naming any.
  function visibleTimelineItemIds(): ReadonlySet<string> | null {
    const currentListRef = options.getListRef();
    const scrollEl = options.getScrollEl();
    const revealedNodes = options.getRevealedNodes();
    if (!currentListRef || !scrollEl || revealedNodes.length === 0) return null;
    if (holdingBottom()) return null;
    const offset = currentListRef.getScrollOffset();
    const firstRaw = currentListRef.findItemIndex(offset);
    if (firstRaw < 0) return null;
    const lastIndex = revealedNodes.length - 1;
    const first = Math.min(firstRaw, lastIndex);
    const bottom = Math.max(0, offset + currentListRef.getViewportSize() - 1);
    const lastRaw = currentListRef.findItemIndex(bottom);
    const last = lastRaw < 0 ? lastIndex : Math.min(Math.max(lastRaw, first), lastIndex);
    const ids = new Set<string>();
    for (let index = first; index <= last; index += 1) {
      collectTimelineNodeItemIds(revealedNodes[index], ids);
    }
    return ids;
  }

  // Every restore in this module preserves intent: scrollToIndex writes are
  // tagged programmatic at the controller chokepoint, so no escape flip and no
  // external-scroll wrap is needed. They are also self-converging — the
  // virtualizer re-targets across several passes as measurements land — which
  // is what lets a single `tick()` be enough to schedule them.
  //
  // The bottom restore goes through the controller's `requestBottom`
  // arbitration: a 'yield' while the bottom-follow program is engaged hands
  // the trip to it instead of writing a bottom the reader is still gliding
  // toward (the paused hand-off then no-ops on the controller's pause gate,
  // and the lease release that follows performs the real yield — current
  // restores run before their `release()`). The virtualized placement rides
  // the `write` callback so the engine converges its measurement passes.
  function restoreBottomEdge(takeover: RequestBottomTakeover): void {
    options.stick.requestBottom({
      takeover,
      write: () => {
        const revealedNodes = options.getRevealedNodes();
        const lastIndex = revealedNodes.length - 1;
        if (lastIndex >= 0) {
          options.getListRef()?.scrollToIndex(lastIndex, { align: 'end' });
        }
        options.stick.markAtBottom();
      },
    });
    options.saveScrollSnapshot();
  }

  // The viewport-bottom pause must outlive the flush in which the toggled
  // run's new height MEASURES, not just the flush that mounts it. `tick()`
  // resolves after the DOM flush, but the row's height lands one rendering
  // update later (the virtualizer's ResizeObserver), and the restore's
  // `scrollToIndex` places that measured delta through its convergence pass
  // in the same update. Releasing at `tick()` handed the delta to the
  // streaming spring instead: the release repin yields, an engaged program
  // (a live turn's chase or armed structural spring) answers with the
  // live-content path, and its first tick reads as a takeover that kills the
  // pending index scroll — so the reader's clicked delta glided for up to
  // two seconds at tail speed (bug-report-20260802T011749Z:
  // spring chases starting ≤6ms after each toggle while a turn streamed).
  // Two rAFs, not one: the first fires at the START of the rendering update
  // that measures; the second is the first moment strictly after the
  // convergence write. Streamed growth that lands inside the held window is
  // not lost — the release repin's yield hands it to the spring exactly as
  // before, at most two frames later than it used to.
  function waitForMeasurementFlush(): Promise<void> {
    if (typeof requestAnimationFrame !== 'function') return Promise.resolve();
    return new Promise((resolve) => {
      requestAnimationFrame(() => requestAnimationFrame(() => resolve()));
    });
  }

  function restoreTailAnchor(anchor: TimelineTailAnchor): void {
    const idx = options.findTimelineNodeIndex(anchor.itemId);
    if (idx < 0) return;
    // `end` targets the node's bottom against the viewport's; the offset gives
    // back the gap it had, so the row lands exactly where the reader left it.
    options.getListRef()?.scrollToIndex(idx, {
      align: 'end',
      offset: -anchor.offsetBottom,
    });
    options.saveScrollSnapshot();
  }

  async function restoreAfterViewportBottomChange(
    intent: ViewportBottomIntent,
    token: number,
    release: () => void,
  ): Promise<void> {
    try {
      await tick();
      if (!options.isHoldCurrent(token)) return;
      if (options.getPane().switchGeneration !== intent.switchGeneration) return;

      if (intent.mode === 'bottom') {
        // An unasked transaction (the auto-collapse gate) can race a
        // streamed append landing in the flushes between its change and
        // this restore. Claiming the bottom then would include the new
        // row — the glide the append armed finds zero distance and the
        // row teleports in (bug-report-20260731T141600Z) — so unasked
        // transactions restore with `'yield'` and the armed spring (or
        // the one already chasing) owns the trip; the pinned pre-append
        // view needs no write of its own, the browser's clamp and the
        // engine's yielded compensation keep it in place. Reader-asked
        // transactions claim: their contract is that the clicked delta
        // never animates.
        restoreBottomEdge(intent.takeover);
        return;
      }
      if (intent.mode === 'tail-anchor') {
        if (!options.getListRef()) return;
        restoreTailAnchor(intent.anchor);
      }
    } finally {
      await waitForMeasurementFlush();
      release();
    }
  }

  function preserveViewportBottom(
    change: () => void,
    opts?: PreserveViewportBottomOptions,
  ): void {
    const listRef = options.getListRef();
    if (!listRef || !options.getScrollEl()) {
      change();
      return;
    }

    const switchGeneration = options.getPane().switchGeneration;
    const takeover: RequestBottomTakeover = opts?.takeover ?? 'claim';
    let intent: ViewportBottomIntent;
    if (holdingBottom()) {
      intent = { mode: 'bottom', switchGeneration, takeover };
    } else if (takeover === 'claim') {
      const anchorOffset =
        options.stick.liveScrollTopForMutation?.() ?? listRef.getScrollOffset();
      const anchor = captureTimelineTailAnchor(
        options.getRevealedNodes(),
        listRef,
        anchorOffset,
      );
      intent = anchor
        ? { mode: 'tail-anchor', switchGeneration, anchor }
        : { mode: 'engine', switchGeneration };
    } else {
      // Unasked ('yield') transactions while not holding bottom never issue
      // an absolute scrollToIndex placement: offscreen above-viewport shrinks
      // are handled by TimelineVirtualizer's relative engine compensation.
      intent = { mode: 'engine', switchGeneration };
    }

    // The pause is what keeps the spring out of this. Without it the growth
    // reaches the controller as "content grew while sticky" and it animates
    // across the whole delta — which for a collapse-all is most of the
    // conversation, and the reader watches their own click scroll past them.
    const release = options.stick.pauseAutoScroll();
    const token = options.beginHold();
    try {
      change();
    } catch (err) {
      release();
      throw err;
    }
    void restoreAfterViewportBottomChange(intent, token, release);
  }

  return {
    canPreserveTimelineWindow,
    visibleTimelineItemIds,
    restoreBottomEdge,
    preserveViewportBottom,
  };
}
