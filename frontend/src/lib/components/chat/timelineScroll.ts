import type { TimelineCursorLike } from '../../stores/threadItems';
import type { Item } from '../../types/models';
import type { AnimationFrameBatcher } from '../../utils/animationFrameBatcher';
import { nowMs } from '../../utils/clock';
import { notificationCoverIds } from '../../utils/notificationFilter';
import type { ContentGeometrySample } from '../../utils/virtual/types';
import {
  findTimelineNodeIndex,
  timelineNodeItemId,
  visibleTimelineItemIdForItem,
  type TimelineNode,
} from '../../utils/subagentGrouping';

// A row can be in the estimated total before the spacer mounts. Test the
// measured space below the reader, even when the estimate was exact.
export function createBottomClearance(offset: () => number | undefined, frames: AnimationFrameBatcher) {
  let sample: ContentGeometrySample | undefined;
  let check: (() => void) | undefined;

  function update(next: ContentGeometrySample | undefined) {
    sample = next;
    check?.();
  }

  // One composer per timeline. Resizing its reserved row replaces the wait.
  function whenAvailable(px: number, notify: () => void) {
    let frame: number | undefined;
    function fits() {
      if (check !== measure || !sample?.windowMeasured) return false;
      const top = offset();
      return top !== undefined && Math.round(sample.height) - Math.round(sample.viewportHeight) - top >= px;
    }
    function measure() {
      if (frame !== undefined || !fits()) return;
      // Leave the row's ResizeObserver delivery before resizing the
      // composer. The glide may have moved in the meantime.
      frame = frames.request(() => {
        frame = undefined;
        if (!fits()) return;
        check = undefined;
        notify();
      });
    }
    check = measure;
    measure();
    return () => {
      if (check === measure) check = undefined;
      if (frame !== undefined) frames.cancel(frame);
    };
  }

  return { update, whenAvailable };
}

export interface TimelineAnchor {
  itemId: string;
  offsetTop: number;
}

/**
 * A node held by its BOTTOM edge instead of its top.
 *
 * Which edge is held decides which way a height change moves the page. Holding
 * a node above the change keeps the timeline growing downward, which is right
 * when rows are being removed out from under a reader who is not looking at
 * them (the window prune). Holding a node at the viewport's bottom sends the
 * change upward instead, which is right when the reader ASKED for it: a run
 * they expanded should reveal itself above the rows they are already reading,
 * not shove those rows down the page.
 */
export interface TimelineTailAnchor {
  itemId: string;
  /** Node bottom minus viewport bottom — 0 when the two are flush. */
  offsetBottom: number;
}

export interface TimelineGeometry {
  findItemIndex(offset: number): number;
  getItemOffset(index: number): number;
}

/** Adds what a bottom-edge anchor needs on top of `TimelineGeometry`. */
export interface TimelineTailGeometry extends TimelineGeometry {
  getViewportSize(): number;
  sizeAt(index: number): number;
}

/**
 * Lazy geometry predicate. Returns true when the viewport sits inside the
 * prefetch zone at the loading edge — near the top for an older-gate, near
 * the bottom for a newer-gate. The gate calls this LAST, only after the
 * cheap state gates pass, so the per-scroll-frame engine index lookup it
 * performs stays off the hot path while the gate is disarmed, mid-load, or
 * at a stalled edge.
 */
export type AutoLoadTriggerZone = () => boolean;

export interface AutoLoadGateState {
  hasMore: boolean;
  loading: boolean;
  /**
   * The window's progress guard for this edge (`olderStalled` /
   * `newerStalled`): its last page failed or left it where it was, and the
   * edge has not moved since. The window owns the edges, so it owns this.
   */
  stalled: boolean;
  /**
   * Floor cursor in the load direction: the oldest loaded item for an
   * older-gate, the newest loaded for a newer-gate.
   */
  floorCursor: TimelineCursorLike | null;
  restoredThreadId: string | null;
  threadId: string | null;
  inTriggerZone: AutoLoadTriggerZone;
}

export interface AutoLoadGate {
  shouldLoad(state: AutoLoadGateState): boolean;
  /** Suppress the scroll caused by a page's own position correction. */
  disarm(): void;
  armOnGesture(): void;
}

export interface AutoLoadZoneThresholds {
  offsetThreshold: number;
  indexThreshold: number;
}

// A fresh gesture can page immediately. A coasting gesture waits before
// fetching another page on the same edge.
const AUTO_LOAD_COOLDOWN_MS = 350;

/**
 * Where a row lands in a node list. `itemId` is the row the node holds:
 * the target itself, the agent launch whose card folds it, or the
 * lifecycle row whose card replaces its hidden bell. A jump points an
 * activity run at this id, never at a row the run does not hold.
 */
export interface ResolvedTimelineNode {
  index: number;
  itemId: string;
}

/**
 * Resolve `itemId` to the node that shows it: the node holding it, else
 * the launch that folds it (`visibleTimelineItemIdForItem`), else, for a
 * bell the notification filter hid, the first of its covering rows that
 * resolves (`notificationCoverIds`). Null when no node shows it.
 */
export function resolveVisibleTimelineNode(
  nodes: readonly TimelineNode[],
  items: readonly Item[],
  itemId: string,
): ResolvedTimelineNode | null {
  const own = resolveThroughAncestry(nodes, items, itemId);
  if (own) return own;
  for (const cover of notificationCoverIds(items, itemId)) {
    const covered = resolveThroughAncestry(nodes, items, cover);
    if (covered) return covered;
  }
  return null;
}

function resolveThroughAncestry(
  nodes: readonly TimelineNode[],
  items: readonly Item[],
  itemId: string,
): ResolvedTimelineNode | null {
  const direct = findTimelineNodeIndex(nodes, itemId);
  if (direct >= 0) return { index: direct, itemId };
  const visibleItemId = visibleTimelineItemIdForItem(items, itemId);
  if (visibleItemId === itemId) return null;
  const index = findTimelineNodeIndex(nodes, visibleItemId);
  return index >= 0 ? { index, itemId: visibleItemId } : null;
}

export function captureTimelineAnchor(
  nodes: readonly TimelineNode[],
  geometry: TimelineGeometry,
  offset: number,
  opts: { clampIndex?: boolean } = {},
): TimelineAnchor | null {
  const rawIdx = geometry.findItemIndex(offset);
  if (rawIdx < 0) return null;
  const idx = opts.clampIndex ? Math.min(rawIdx, nodes.length - 1) : rawIdx;
  const node = nodes[idx];
  if (!node) return null;
  return {
    itemId: timelineNodeItemId(node),
    offsetTop: geometry.getItemOffset(idx) - offset,
  };
}

/**
 * The node the viewport's bottom edge is resting on, and how far past that edge
 * its own bottom sits.
 *
 * `bottom - 1` rather than `bottom`, because an offset exactly on a node
 * boundary belongs to the node BELOW it — the one the reader cannot see yet.
 * Anchoring to that one would hold the wrong row still by exactly one row.
 */
export function captureTimelineTailAnchor(
  nodes: readonly TimelineNode[],
  geometry: TimelineTailGeometry,
  offset: number,
): TimelineTailAnchor | null {
  const bottom = offset + geometry.getViewportSize();
  const rawIdx = geometry.findItemIndex(Math.max(0, bottom - 1));
  if (rawIdx < 0) return null;
  const idx = Math.min(rawIdx, nodes.length - 1);
  const node = nodes[idx];
  if (!node) return null;
  return {
    itemId: timelineNodeItemId(node),
    offsetBottom: geometry.getItemOffset(idx) + geometry.sizeAt(idx) - bottom,
  };
}

// An overlapping range cannot identify which page to fetch. Upward
// input can still request history, including at a clamped top edge.
export function autoLoadZonesDisjoint(
  scrollRange: number,
  thresholds: AutoLoadZoneThresholds,
): boolean {
  return scrollRange >= thresholds.offsetThreshold * 2;
}

/**
 * Older edge: viewport within `offsetThreshold` px of the top AND the
 * topmost rendered row within the first `indexThreshold` nodes. The
 * `firstVisibleIndex` thunk is invoked only after the cheap offset
 * pre-check passes, keeping the engine lookup off the hot path.
 */
export function isWithinTopTriggerZone(
  offset: number,
  thresholds: AutoLoadZoneThresholds,
  firstVisibleIndex: () => number,
): boolean {
  if (offset >= thresholds.offsetThreshold) return false;
  return firstVisibleIndex() <= thresholds.indexThreshold;
}

/**
 * Newer edge: viewport within `offsetThreshold` px of the bottom AND the
 * bottommost rendered row within the last `indexThreshold` nodes. Mirror of
 * `isWithinTopTriggerZone`; `lastVisibleIndex` is a thunk for the same
 * deferral reason.
 */
export function isWithinBottomTriggerZone(
  distanceFromBottom: number,
  nodeCount: number,
  thresholds: AutoLoadZoneThresholds,
  lastVisibleIndex: () => number,
): boolean {
  if (distanceFromBottom >= thresholds.offsetThreshold) return false;
  return lastVisibleIndex() >= nodeCount - 1 - thresholds.indexThreshold;
}

export interface BottomEdgeGeometry {
  distanceFromBottom: number;
  bottomProbeOffset: number;
}

/**
 * Derives the two bottom-edge quantities the newer trigger needs from raw
 * scroll geometry: how far the viewport is from the scrollable bottom, and
 * the offset to probe for the bottommost rendered row. Pulled out as a pure
 * function so the (sign-error-prone) arithmetic is unit-testable without a
 * live DOM — happy-dom reports zero geometry. `bottomProbeOffset` lands in
 * the composer padding past the last row at max scroll, which clamps the
 * engine lookup to the final index (intended).
 */
export function bottomEdgeGeometry(
  scrollHeight: number,
  clientHeight: number,
  offset: number,
): BottomEdgeGeometry {
  return {
    distanceFromBottom: scrollHeight - clientHeight - offset,
    bottomProbeOffset: offset + clientHeight - 1,
  };
}

/**
 * Direction-agnostic auto-load gate. The older and newer triggers share
 * one arming/cooldown state machine; the edge's state (more, loading,
 * stalled, floor) and the `inTriggerZone` geometry are supplied per
 * `shouldLoad` call.
 */
export function createAutoLoadGate(): AutoLoadGate {
  // A page can never start on expiry alone. Check the deadline when a
  // scroll arrives, including momentum after the last wheel or touch.
  let resumeAt = 0;
  return {
    disarm() { resumeAt = nowMs() + AUTO_LOAD_COOLDOWN_MS; },
    armOnGesture() { resumeAt = 0; },
    shouldLoad(state) {
      if (!state.hasMore || state.loading || state.stalled || !state.floorCursor) return false;
      if (state.restoredThreadId !== state.threadId) return false;
      if (resumeAt && nowMs() < resumeAt) return false;
      return state.inTriggerZone();
    },
  };
}
