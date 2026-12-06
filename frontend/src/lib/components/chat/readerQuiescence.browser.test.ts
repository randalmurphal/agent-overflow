// Real-Chromium outcome for the timeline's quiet work at the edge where a
// reader's scroll goes idle (timelineQuietWork.ts gates its passes on
// `readerScrollActive`). A reader who scrolled a few pixels up during a turn
// stops; the deferred recent-window prune and the activity-run collapse gate
// then run. Neither may move what the reader sees or end their escape.
//
// Wheel input is real (CDP `Input.dispatchMouseEvent`) so the compositor
// scrolls and the events arrive in the browser's own order.
import { expect, it } from 'vitest';
import { cdp } from 'vitest/browser';
import '../../../app.css';
import { makeItem } from '../../../test/helpers/chat';
import { makeSettings } from '../../../test/helpers/settings';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import {
  distanceToBottom,
  mountTimeline,
  setupTimelineHarness,
  waitForQuietBottom,
  type QuietBottomOptions,
} from '../../../test/helpers/timelineBrowserHarness';
import { updateSettingsPatch } from '../../stores/settings.svelte';
import { ACTIVE_TIMELINE_WINDOW_MAX_ITEMS } from '../../stores/threadPaneShared';
import { getThreadScrollSnapshot } from '../../utils/threadScrollSnapshots';
import type { Item } from '../../types/models';

setupTimelineHarness();

const QUIET_BOTTOM: QuietBottomOptions = { epsilonPx: 2, stableFrames: 12, frameBudget: 480 };
const THREAD_ID = 'reader-quiescence-quiet-work';
/** Enough tool rows to overflow the activity-run clip's cap. */
const RUN_ROWS = 20;
/** Rects are fractional (fonts, borders, DPR). */
const DRIFT_PX = 1;

function row(id: string, turnIndex: number, itemIndex: number, kind: 'prose' | 'tool'): Item {
  return makeItem({
    id,
    threadId: THREAD_ID,
    turnIndex,
    itemIndex,
    status: 'completed',
    createdAt: turnIndex * 1000 + itemIndex,
    updatedAt: turnIndex * 1000 + itemIndex,
    ...(kind === 'tool'
      ? { kind: 'tool_call', toolName: 'Bash', summary: `Bash: inspect fixture ${id}` }
      : { kind: 'assistant_text', role: 'assistant', summary: `Reply ${id}, short so a cap-sized transcript mounts fast.` }),
  });
}

/** Page coordinates for a point in this frame (the test runs in an iframe). */
async function wheelAt(x: number, y: number, deltaY: number): Promise<void> {
  const frame = window.frameElement?.getBoundingClientRect();
  const scale = frame ? frame.width / window.innerWidth : 1;
  await cdp().send('Input.dispatchMouseEvent', {
    type: 'mouseWheel',
    x: (frame?.left ?? 0) + x * scale,
    y: (frame?.top ?? 0) + y * scale,
    deltaX: 0,
    deltaY: deltaY * scale,
  });
}

it('quiet work at the reader-idle edge lands the deferred prune and holds the run without moving an escaped reader', async () => {
  setBindingMock('UpdateSettings', async (patch: unknown) =>
    makeSettings(patch as Parameters<typeof makeSettings>[0]));
  await updateSettingsPatch({ activityRunDefault: 'collapsed' });
  const max = ACTIVE_TIMELINE_WINDOW_MAX_ITEMS;
  const live = max + 1;
  const seed: Item[] = [];
  for (let i = 0; i <= max; i++) seed.push(row(`s-${i}`, i, 0, 'prose'));
  const { pane, scrollEl } = await mountTimeline(THREAD_ID, seed, QUIET_BOTTOM);

  // A live turn: a run of tool rows, then prose that settles the run. The
  // settled run is held open while the reader is on it.
  pane.setActiveTurn({ turnId: 'turn-live', turnIndex: live, startedAt: 1 });
  for (let i = 0; i < RUN_ROWS; i++) pane.applyProviderItemUpserts([row(`t-${i}`, live, i, 'tool')]);
  const closing = row('p-live', live, RUN_ROWS, 'prose');
  pane.applyProviderItemUpserts([closing]);
  await waitForQuietBottom(scrollEl, 'live turn settles at the bottom', QUIET_BOTTOM);
  const run = scrollEl.querySelector('[data-testid="activity-run-clip"]')?.closest('[data-run-id]') as HTMLElement | null;
  expect(run, 'the live run renders an open clip').not.toBeNull();
  expect(run!.dataset.collapsed).toBe('false');

  // The reader scrolls a few pixels up, then the turn settles while their
  // gesture is still live: the prune is deferred to quiet.
  // A point over the timeline, inside this frame, and above the run's clip
  // (a nested scroller that would take the wheel itself).
  const box = scrollEl.getBoundingClientRect();
  const point = { x: Math.min(box.left + box.width, window.innerWidth) / 2, y: box.top + 20 };
  const target = document.elementFromPoint(point.x, point.y);
  expect(scrollEl.contains(target), 'the wheel point is over the timeline').toBe(true);
  expect(target?.closest('[data-testid="activity-run-clip"]'), 'the wheel point is outside the clip').toBeNull();
  const topBefore = scrollEl.scrollTop;
  await wheelAt(point.x, point.y, -40);
  await waitFor(() => scrollEl.scrollTop < topBefore - 20, 'the wheel scrolls the timeline up');
  await waitFor(() => getThreadScrollSnapshot(THREAD_ID)?.kind === 'anchor', 'reader escape recorded');
  await raf();
  pane.settleTurn({
    turnId: 'turn-live',
    turnIndex: live,
    startedAt: 1,
    completedAt: 2,
    stopReason: 'end_turn',
    assistantMessageId: null,
    tokenUsage: null,
    aborted: false,
    errorMessage: '',
  });
  expect(pane.hasDeferredRecentWindowPrune, 'settle defers the prune').toBe(true);
  const readerDistance = distanceToBottom(scrollEl);
  expect(readerDistance).toBeGreaterThan(QUIET_BOTTOM.epsilonPx);

  // Sample the closing prose row every frame across the idle edge until the
  // prune has landed and ten more frames have passed.
  const anchor = () => scrollEl.querySelector(`[data-item-id="${closing.id}"]`) as HTMLElement;
  const tops = [anchor().getBoundingClientRect().top];
  let doneFrames = 0;
  for (let i = 0; i < 300 && doneFrames < 10; i++) {
    await raf();
    tops.push(anchor().getBoundingClientRect().top);
    if (!pane.hasDeferredRecentWindowPrune) doneFrames += 1;
  }
  expect(doneFrames, 'the quiet scheduler lands the deferred prune').toBe(10);
  expect(pane.items.length).toBeLessThan(max + 1 + RUN_ROWS + 1);
  for (let i = 1; i < tops.length; i++) {
    expect(Math.abs(tops[i] - tops[i - 1]), `frame ${i} moved the reader`).toBeLessThanOrEqual(DRIFT_PX);
  }
  expect(Math.abs(tops[tops.length - 1] - tops[0])).toBeLessThanOrEqual(DRIFT_PX);
  expect(run!.isConnected && run!.dataset.collapsed, 'the run the reader is on stays open').toBe('false');
  expect(getThreadScrollSnapshot(THREAD_ID)?.kind, 'the reader is still escaped').toBe('anchor');
  expect(Math.abs(distanceToBottom(scrollEl) - readerDistance)).toBeLessThanOrEqual(DRIFT_PX);
});
