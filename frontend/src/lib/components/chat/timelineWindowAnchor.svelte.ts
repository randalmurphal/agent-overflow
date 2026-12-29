// Window retention and activity-run layout use the same mounted row geometry.

import { tick } from 'svelte';
import { reportFrontendDiagnostic } from '../../utils/frontendErrorCapture';
import type { RunLayoutChange } from '../../stores/threadPaneShared';
import type { PaneSession, TimelineWindow } from '../../stores/threadPaneRoles';
import type { UseStickToBottomController } from '../../utils/scroll/index.svelte';
import type { MeasuredTimeline } from '../../utils/virtual/measurementBarrier';
import { collectTimelineNodeItemIds, type TimelineNode } from '../../utils/subagentGrouping';
import {
  captureTimelineAnchor,
  captureTimelineTailAnchor,
  type TimelineTailAnchor,
  type TimelineTailGeometry,
} from './timelineScroll';

type WindowList = TimelineTailGeometry &
  Pick<MeasuredTimeline, 'getScrollOffset' | 'scrollToIndex' | 'holdForRowMeasurements'>;

export interface TimelineWindowAnchorOptions {
  getPane(): PaneSession & TimelineWindow;
  stick: UseStickToBottomController;
  getListRef(): WindowList | undefined;
  getScrollEl(): HTMLDivElement | undefined;
  getRevealedNodes(): TimelineNode[];
  findTimelineNodeIndex(itemId: string): number;
  saveScrollSnapshot(): void;
  /** The restore session's hold lifetime (`TimelineRestore`). */
  beginHold(): AbortSignal;
}

export interface TimelineWindowAnchor {
  canPreserveTimelineWindow(keepsItem: (itemId: string) => boolean): boolean;
  visibleTimelineItemIds(): ReadonlySet<string> | null;
  repinBottom(): void;
  preserveViewportBottom(change: () => void, layout: RunLayoutChange): void;
}

export function createTimelineWindowAnchor(
  options: TimelineWindowAnchorOptions,
): TimelineWindowAnchor {
  // The reader owns the timeline's latest tail (no newer history unloaded),
  // so the bottom edge IS the anchor and no node has to be named to hold it.
  // Key on ownership (`stick.owner === 'following'`), not `stick.isSticky`:
  // a temporary follow pause (reconnect recovery, drawer drag, activity-run
  // layout hold) suspends scroll writes without transferring ownership to the
  // reader, so a refresh or window prune during a pause must keep the tail.
  function holdingBottom(): boolean {
    return !options.getPane().hasMoreNewer && options.stick.owner === 'following';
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
    if (holdingBottom()) return null;
    const currentListRef = options.getListRef();
    const scrollEl = options.getScrollEl();
    const revealedNodes = options.getRevealedNodes();
    if (!currentListRef || !scrollEl || revealedNodes.length === 0) return null;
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

  function repinBottom(source: RunLayoutChange['source']): void {
    const list = options.getListRef();
    const lastIndex = options.getRevealedNodes().length - 1;
    if (!list || lastIndex < 0) return;
    options.stick.repinBottom({ list, lastIndex, source });
    options.saveScrollSnapshot();
  }

  function preserveViewportBottom(change: () => void, layout: RunLayoutChange): void {
    const list = options.getListRef();
    if (!list || !options.getScrollEl()) {
      change();
      return;
    }

    const { stick } = options;
    if (layout.source === 'reader') stick.beginReaderLayout();
    // A second click can supersede a hold before its measurements land.
    // Pausing motion doesn't transfer ownership to the reader.
    const follow = holdingBottom();
    const anchor = !follow && layout.source === 'reader'
      ? captureTimelineTailAnchor(
          options.getRevealedNodes(), list,
          stick.liveScrollTopForMutation() ?? list.getScrollOffset(),
        )
      : null;
    const signal = options.beginHold();
    const release = stick.pauseAutoScroll();
    try {
      change();
    } catch (error) {
      release();
      throw error;
    }
    void settleLayout(signal, layout, follow, anchor).finally(release).catch(error => {
      reportFrontendDiagnostic('timeline: activity layout failed', String(error));
    });
  }

  async function settleLayout(
    signal: AbortSignal,
    layout: RunLayoutChange,
    follow: boolean,
    anchor: TimelineTailAnchor | null,
  ): Promise<void> {
    await tick();
    if (signal.aborted) return;
    const list = options.getListRef();
    if (!list) return;

    if (follow) {
      repinBottom(layout.source);
    } else if (anchor) {
      const index = options.findTimelineNodeIndex(anchor.itemId);
      if (index >= 0) {
        list.scrollToIndex(index, { align: 'end', offset: -anchor.offsetBottom });
        options.saveScrollSnapshot();
      }
    }

    // The clicked height belongs to the layout change through the
    // virtualizer's measurement and index correction, including unchanged
    // sizes. An offscreen automatic collapse needs no forced measurements.
    const nodes = options.getRevealedNodes();
    await list.holdForRowMeasurements(signal, (index) => {
      const node = nodes[index];
      if (node?.kind !== 'activity_run') return false;
      return layout.source === 'reader'
        ? layout.runId === node.runId
        : layout.runIds.includes(node.runId);
    });
  }

  return {
    canPreserveTimelineWindow,
    visibleTimelineItemIds,
    repinBottom: () => repinBottom('automatic'),
    preserveViewportBottom,
  };
}
