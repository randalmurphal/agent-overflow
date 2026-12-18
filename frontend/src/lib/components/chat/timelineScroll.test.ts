import { describe, expect, it, vi } from 'vitest';
import { makeItem } from '../../../test/helpers/chat';
import { groupItemsBySubagent, nodeContainsItem } from '../../utils/subagentGrouping';
import { filterRedundantNotifications } from '../../utils/notificationFilter';
import {
  autoLoadZonesDisjoint,
  bottomEdgeGeometry,
  captureTimelineAnchor,
  captureTimelineTailAnchor,
  createAutoLoadGate,
  createBottomClearance,
  isWithinBottomTriggerZone,
  isWithinTopTriggerZone,
  resolveVisibleTimelineNode,
  type AutoLoadGateState,
  type TimelineGeometry,
  type TimelineTailGeometry,
} from './timelineScroll';

describe('reclaiming bottom clearance', () => {
  const row = {
    height: 555, viewportHeight: 200, width: 390, windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
  };

  it('uses measured room even if the new row was estimated exactly', () => {
    const request = vi.fn((_callback: FrameRequestCallback) => 1);
    const release = vi.fn();
    const clearance = createBottomClearance(() => 320, { request, cancel: vi.fn() });
    clearance.update({ ...row, windowMeasured: false });
    const stop = clearance.whenAvailable(35, release);
    expect(request).not.toHaveBeenCalled();
    clearance.update(row);
    clearance.update({ ...row, height: 575 });
    expect(request).toHaveBeenCalledOnce();
    expect(release).not.toHaveBeenCalled();
    request.mock.calls[0][0](16);
    expect(release).toHaveBeenCalledOnce();
    stop();
  });

  it('counts the remaining room, including a sample delivered before registration', () => {
    const request = vi.fn(() => 7);
    const cancel = vi.fn();
    let top = 320;
    const clearance = createBottomClearance(() => top, { request, cancel });
    clearance.update({ ...row, height: 540 });
    const stop = clearance.whenAvailable(35, vi.fn());
    top += 5;
    clearance.update(row);
    expect(request).not.toHaveBeenCalled();
    stop();
    clearance.update({ ...row, height: 560 });
    expect(request).not.toHaveBeenCalled();
    const abort = clearance.whenAvailable(35, vi.fn());
    expect(request).toHaveBeenCalledOnce();
    abort();
    expect(cancel).toHaveBeenCalledWith(7);
  });

  it('waits for the next measurement if the glide takes a step before release', () => {
    const request = vi.fn((_callback: FrameRequestCallback) => 1);
    const release = vi.fn();
    let top = 320;
    const clearance = createBottomClearance(() => top, { request, cancel: vi.fn() });
    const stop = clearance.whenAvailable(35, release);
    clearance.update(row);
    top += 3;
    request.mock.calls[0][0](16);
    expect(release).not.toHaveBeenCalled();
    clearance.update({ ...row, height: 575 });
    request.mock.calls[1][0](32);
    expect(release).toHaveBeenCalledOnce();
    stop();
  });

  it('keeps the latest reservation when the preceding one is cancelled', () => {
    const request = vi.fn((_callback: FrameRequestCallback) => 1);
    const release = vi.fn();
    const clearance = createBottomClearance(() => 0, { request, cancel: vi.fn() });
    const stale = clearance.whenAvailable(40, vi.fn());
    const stop = clearance.whenAvailable(35, release);
    stale();
    clearance.update(row);
    expect(request).toHaveBeenCalledOnce();
    request.mock.calls[0][0](16);
    expect(release).toHaveBeenCalledOnce();
    stop();
  });
});

function geometry(indexForOffset: number, offsetForIndex: number): TimelineGeometry {
  return {
    findItemIndex: vi.fn(() => indexForOffset),
    getItemOffset: vi.fn(() => offsetForIndex),
  };
}

function tailGeometry(
  spec: { index: number; offset: number; size: number; viewport: number },
): TimelineTailGeometry {
  return {
    findItemIndex: vi.fn(() => spec.index),
    getItemOffset: vi.fn(() => spec.offset),
    sizeAt: vi.fn(() => spec.size),
    getViewportSize: vi.fn(() => spec.viewport),
  };
}

function gateState(overrides: Partial<AutoLoadGateState> = {}): AutoLoadGateState {
  return {
    hasMore: true,
    loading: false,
    stalled: false,
    floorCursor: { turnIndex: 10, itemIndex: 0 },
    restoredThreadId: 'thread-1',
    threadId: 'thread-1',
    inTriggerZone: () => true,
    ...overrides,
  };
}

describe('timelineScroll', () => {
  describe('autoLoadZonesDisjoint', () => {
    const thresholds = { offsetThreshold: 800, indexThreshold: 5 };

    it('refuses a range where the top and bottom zones overlap', () => {
      // The giant-single-run incident: ~150px of outer range put every
      // offset inside BOTH zones, so any scroll event auto-paged and the
      // head-prune evicted the live streaming tail.
      expect(autoLoadZonesDisjoint(150, thresholds)).toBe(false);
      expect(autoLoadZonesDisjoint(1599, thresholds)).toBe(false);
    });

    it('accepts exactly-disjoint and longer ranges', () => {
      expect(autoLoadZonesDisjoint(1600, thresholds)).toBe(true);
      expect(autoLoadZonesDisjoint(30000, thresholds)).toBe(true);
    });
  });

  it('resolves hidden Codex child rows back to their visible timeline row', () => {
    const spawn = makeItem({
      id: 'codex-agent',
      kind: 'tool_call',
      toolName: 'collab_agent',
      meta: JSON.stringify({ toolName: 'collab_agent', input: { tool: 'spawn_agent' } }),
    });
    const child = makeItem({
      id: 'child-answer',
      itemIndex: 1,
      kind: 'assistant_text',
      parentId: spawn.id,
      summary: 'hidden child',
    });
    const items = [spawn, child];
    const nodes = groupItemsBySubagent(items);

    expect(resolveVisibleTimelineNode(nodes, items, 'child-answer')).toEqual({ index: 0, itemId: 'codex-agent' });
    expect(resolveVisibleTimelineNode(nodes, items, 'missing')).toBeNull();
  });

  it('lands on the scoped launch until its result card is revealed', () => {
    const parentId = 'outer';
    const launch = makeItem({ id: 'nested', parentId, kind: 'tool_call', toolName: 'Agent', isBackground: true });
    const result = makeItem({
      id: 'done', parentId, itemIndex: 1, kind: 'tool_completion', toolName: 'Agent', completionOf: launch.id,
    });
    const items = [launch, result];
    const nodes = groupItemsBySubagent(items, parentId);
    expect(resolveVisibleTimelineNode(nodes.slice(0, 1), items, result.id)).toEqual({ index: 0, itemId: launch.id });
    expect(resolveVisibleTimelineNode(nodes, items, result.id)).toEqual({ index: 1, itemId: result.id });
  });

  it('resolves a bell the notification filter hid to the row that hides it', () => {
    const call = makeItem({
      id: 'bash', kind: 'tool_call', toolName: 'Bash', status: 'completed',
      meta: JSON.stringify({ task_id: 'T1' }),
    });
    const bell = makeItem({
      id: 'bell', itemIndex: 1, kind: 'notification', summary: 'Background command completed',
      meta: JSON.stringify({ task_id: 'T1' }),
    });
    const completion = makeItem({
      id: 'done', itemIndex: 2, kind: 'tool_completion', toolName: 'Bash',
      meta: JSON.stringify({ task_id: 'T1' }),
    });
    const items = [call, bell, completion];
    const nodes = groupItemsBySubagent(filterRedundantNotifications(items));
    expect(nodes.some((node) => nodeContainsItem(node, 'bell'))).toBe(false);

    expect(resolveVisibleTimelineNode(nodes, items, 'bell')).toEqual({
      index: nodes.findIndex((node) => nodeContainsItem(node, 'done')),
      itemId: 'done',
    });
    // A cover that renders nowhere is skipped for the next one.
    const withoutCompletion = nodes.filter((node) => !nodeContainsItem(node, 'done'));
    expect(resolveVisibleTimelineNode(withoutCompletion, items, 'bell')).toEqual({
      index: withoutCompletion.findIndex((node) => nodeContainsItem(node, 'bash')),
      itemId: 'bash',
    });
    expect(resolveVisibleTimelineNode([], items, 'bell')).toBeNull();
  });

  it('captures an anchor at the current scroll offset', () => {
    const nodes = groupItemsBySubagent([
      makeItem({ id: 'a', summary: 'first' }),
      makeItem({ id: 'b', itemIndex: 1, summary: 'second' }),
    ]);
    const g = geometry(1, 240);

    expect(captureTimelineAnchor(nodes, g, 200)).toEqual({
      itemId: 'b',
      offsetTop: 40,
    });
    expect(g.findItemIndex).toHaveBeenCalledWith(200);
    expect(g.getItemOffset).toHaveBeenCalledWith(1);
  });

  it('optionally clamps anchor capture to the loaded node window', () => {
    const nodes = groupItemsBySubagent([
      makeItem({ id: 'a', summary: 'first' }),
      makeItem({ id: 'b', itemIndex: 1, summary: 'second' }),
    ]);
    const g = geometry(100, 240);

    expect(captureTimelineAnchor(nodes, g, 200)).toBeNull();
    expect(captureTimelineAnchor(nodes, g, 200, { clampIndex: true })).toEqual({
      itemId: 'b',
      offsetTop: 40,
    });
    expect(g.getItemOffset).toHaveBeenLastCalledWith(1);
  });

  it('captures a tail anchor from the node under the viewport bottom', () => {
    const nodes = groupItemsBySubagent([
      makeItem({ id: 'a', summary: 'first' }),
      makeItem({ id: 'b', itemIndex: 1, summary: 'second' }),
    ]);
    const g = tailGeometry({ index: 1, offset: 400, size: 120, viewport: 300 });

    // Viewport bottom is 200 + 300 = 500; node 'b' runs 400..520, so its own
    // bottom sits 20px past the edge — the gap a restore has to give back.
    expect(captureTimelineTailAnchor(nodes, g, 200)).toEqual({
      itemId: 'b',
      offsetBottom: 20,
    });
    // `bottom - 1`: an offset exactly on a boundary belongs to the node below,
    // which is the one the reader cannot see yet.
    expect(g.findItemIndex).toHaveBeenCalledWith(499);
  });

  it('anchors the tail flush when a node ends exactly at the viewport bottom', () => {
    const nodes = groupItemsBySubagent([makeItem({ id: 'a', summary: 'first' })]);
    const g = tailGeometry({ index: 0, offset: 200, size: 300, viewport: 300 });

    expect(captureTimelineTailAnchor(nodes, g, 200)?.offsetBottom).toBe(0);
  });

  it('clamps a tail anchor to the loaded node window', () => {
    // The engine's index space can outrun the projected nodes mid-prune. The
    // head anchor makes clamping opt-in; the tail anchor is only ever used for
    // a deliberate height change, where returning null would silently drop the
    // reader's position instead.
    const nodes = groupItemsBySubagent([
      makeItem({ id: 'a', summary: 'first' }),
      makeItem({ id: 'b', itemIndex: 1, summary: 'second' }),
    ]);
    const g = tailGeometry({ index: 100, offset: 400, size: 120, viewport: 300 });

    expect(captureTimelineTailAnchor(nodes, g, 200)).toEqual({
      itemId: 'b',
      offsetBottom: 20,
    });
  });

  it('returns null when the virtualizer cannot map the viewport bottom', () => {
    const nodes = groupItemsBySubagent([makeItem({ id: 'a', summary: 'first' })]);
    const g = tailGeometry({ index: -1, offset: 0, size: 0, viewport: 300 });

    expect(captureTimelineTailAnchor(nodes, g, 200)).toBeNull();
  });

  it('returns null when virtualizer cannot map the offset to a row', () => {
    const nodes = groupItemsBySubagent([makeItem({ id: 'a', summary: 'first' })]);

    expect(captureTimelineAnchor(nodes, geometry(-1, 0), 200)).toBeNull();
  });

  // ============================================================
  // Trigger-zone geometry (pure helpers)
  // ============================================================

  it('isWithinTopTriggerZone defers the index probe until the offset pre-check passes', () => {
    const thresholds = { offsetThreshold: 800, indexThreshold: 5 };

    const probePastOffset = vi.fn(() => 0);
    expect(isWithinTopTriggerZone(800, thresholds, probePastOffset)).toBe(false);
    expect(probePastOffset).not.toHaveBeenCalled();

    expect(isWithinTopTriggerZone(799, thresholds, () => 5)).toBe(true);
    expect(isWithinTopTriggerZone(799, thresholds, () => 6)).toBe(false);
  });

  it('isWithinBottomTriggerZone mirrors the top zone at the bottom edge', () => {
    const thresholds = { offsetThreshold: 800, indexThreshold: 5 };

    const probePastDistance = vi.fn(() => 0);
    expect(isWithinBottomTriggerZone(800, 100, thresholds, probePastDistance)).toBe(false);
    expect(probePastDistance).not.toHaveBeenCalled();

    // count=100 → last index 99; within 5 of the end means index >= 94.
    expect(isWithinBottomTriggerZone(799, 100, thresholds, () => 94)).toBe(true);
    expect(isWithinBottomTriggerZone(799, 100, thresholds, () => 93)).toBe(false);
    expect(isWithinBottomTriggerZone(799, 100, thresholds, () => 99)).toBe(true);
  });

  it('bottomEdgeGeometry derives distance-from-bottom and the bottom-row probe offset', () => {
    // At max scroll (scrollTop = scrollHeight - clientHeight) distance is 0
    // and the probe lands at the last scrollable pixel.
    expect(bottomEdgeGeometry(1000, 600, 400)).toEqual({
      distanceFromBottom: 0,
      bottomProbeOffset: 999,
    });
    // Mid-scroll: 1000 - 600 - 250 = 150 px from the bottom; probe at the
    // viewport's bottom edge.
    expect(bottomEdgeGeometry(1000, 600, 250)).toEqual({
      distanceFromBottom: 150,
      bottomProbeOffset: 849,
    });
  });

  // ============================================================
  // Auto-load gate — cheap gates / geometry deferral
  // ============================================================

  it.each([
    ['missing more', { hasMore: false }],
    ['active load', { loading: true }],
    // The window's progress guard: the edge's last page went nowhere.
    ['stalled edge', { stalled: true }],
    ['null floor', { floorCursor: null }],
    ['unrestored thread', { restoredThreadId: null }],
    ['wrong restored thread', { restoredThreadId: 'thread-2' }],
  ])('does not auto-load for %s before the trigger-zone probe', (_, overrides) => {
    const gate = createAutoLoadGate();
    const inTriggerZone = vi.fn(() => true);

    expect(gate.shouldLoad(gateState({ ...overrides, inTriggerZone }))).toBe(false);
    expect(inTriggerZone).not.toHaveBeenCalled();
  });

  it('does not load when outside the trigger zone', () => {
    const gate = createAutoLoadGate();

    expect(gate.shouldLoad(gateState({ inTriggerZone: () => false }))).toBe(false);
  });

  it('probes the trigger zone only after the cheap gates pass', () => {
    const gate = createAutoLoadGate();
    const inTriggerZone = vi.fn(() => true);

    // A cheap gate fails → probe never runs.
    expect(gate.shouldLoad(gateState({ loading: true, inTriggerZone }))).toBe(false);
    expect(inTriggerZone).not.toHaveBeenCalled();

    // Cheap gates pass → probe runs exactly once.
    expect(gate.shouldLoad(gateState({ inTriggerZone }))).toBe(true);
    expect(inTriggerZone).toHaveBeenCalledTimes(1);
  });

  // ============================================================
  // Auto-load gate — disarm / re-arm state machine
  // ============================================================
  // Without these guards the floor-progress check let the auto-load cascade
  // walk the whole thread: each load advanced the floor, the progress
  // comparison flipped back to allow, the post-load programmatic scroll
  // fired the gate again, and so on. The shape requires a real user gesture
  // (or the 350ms cooldown fallback) to re-arm.

  it('disarm() blocks shouldLoad even when geometry and progress would pass', () => {
    const gate = createAutoLoadGate();

    expect(gate.shouldLoad(gateState({ floorCursor: { turnIndex: 10, itemIndex: 0 } }))).toBe(true);

    gate.disarm();

    // Even with a fresh floor (would normally satisfy the progress guard),
    // the gate refuses while disarmed. This is the cascade prevention.
    expect(gate.shouldLoad(gateState({ floorCursor: { turnIndex: 8, itemIndex: 0 } }))).toBe(false);
    expect(gate.shouldLoad(gateState({ floorCursor: { turnIndex: 5, itemIndex: 0 } }))).toBe(false);
  });

  it('armOnGesture() re-enables shouldLoad after disarm', () => {
    const gate = createAutoLoadGate();

    expect(gate.shouldLoad(gateState({ floorCursor: { turnIndex: 10, itemIndex: 0 } }))).toBe(true);
    gate.disarm();
    expect(gate.shouldLoad(gateState({ floorCursor: { turnIndex: 8, itemIndex: 0 } }))).toBe(false);

    // A real user gesture (wheel / touchmove / keydown wired by
    // MessageTimeline.svelte) re-arms exactly once.
    gate.armOnGesture();
    expect(gate.shouldLoad(gateState({ floorCursor: { turnIndex: 8, itemIndex: 0 } }))).toBe(true);
  });

  it('admits momentum at the deadline of the most recent page', () => {
    vi.useFakeTimers({ toFake: ['performance'] });
    try {
      const gate = createAutoLoadGate();
      gate.disarm();
      vi.advanceTimersByTime(100);
      gate.armOnGesture();
      expect(gate.shouldLoad(gateState())).toBe(true);
      gate.disarm();
      vi.advanceTimersByTime(349);
      expect(gate.shouldLoad(gateState())).toBe(false);
      vi.advanceTimersByTime(1);
      expect(gate.shouldLoad(gateState())).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });
});
