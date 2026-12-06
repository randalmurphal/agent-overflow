// Real-Chromium outcomes for a reader who scrolls up a little while output
// streams and then stops: once the gesture ends, follow must not resume and
// pull the viewport back toward the bottom.
//
// Wheel input is real (`wheelAt`), so the compositor scrolls and the events
// arrive in the browser's own order.
import { afterEach, expect, it, vi } from 'vitest';
import { createUseStickToBottomController, type UseStickToBottomController } from './index.svelte';
import { READER_SCROLL_IDLE_MS, RECENT_DOWN_INTENT_WINDOW_MS } from './intent';
import { registerNestedScroller } from './wheelAttribution';
import { raf, waitFor, wheelAt, withinFrames } from '../../../test/helpers/browserFrames';

const VIEWPORT_PX = 500;
const CHUNK_PX = 12;
/** Past the reader-idle tail and the down-intent window, with frames to spare. */
const PAST_GESTURE_END_MS = 2 * Math.max(READER_SCROLL_IDLE_MS, RECENT_DOWN_INTENT_WINDOW_MS);

interface Surface {
  scroller: HTMLDivElement;
  content: HTMLDivElement;
  controller: UseStickToBottomController;
  /** Content height changes; the controller is told, as the timeline tells it. */
  resize(px: number): void;
  /** A streamed chunk: the content grows and the controller observes it. */
  grow(px: number): void;
}

const cleanups: Array<() => void> = [];
afterEach(() => {
  for (const cleanup of cleanups.splice(0).reverse()) cleanup();
});

function mountSurface(initialHeight = 3000): Surface {
  const scroller = document.createElement('div');
  scroller.style.cssText = `position:fixed;top:0;left:0;width:300px;height:${VIEWPORT_PX}px;overflow:auto;overflow-anchor:none`;
  const content = document.createElement('div');
  content.style.position = 'relative';
  let height = initialHeight;
  content.style.height = `${height}px`;
  scroller.appendChild(content);
  document.body.appendChild(scroller);
  const controller = createUseStickToBottomController({ externalContentGeometry: true, liveContentActive: () => true });
  const deliver = () => controller.deliverContentGeometry({
    height, viewportHeight: VIEWPORT_PX, width: 300, windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
  });
  controller.attach(scroller, content);
  deliver();
  controller.skipWarmup();
  cleanups.push(() => {
    controller.detach();
    scroller.remove();
  });
  const resize = (px: number) => {
    height += px;
    content.style.height = `${height}px`;
    deliver();
  };
  return {
    scroller,
    content,
    controller,
    resize,
    grow(px: number) {
      resize(px);
      controller.observe('live-content');
    },
  };
}

function distanceToBottom(el: HTMLElement): number {
  return el.scrollHeight - el.clientHeight - el.scrollTop;
}

async function frames(count: number): Promise<void> {
  for (let i = 0; i < count; i++) await raf();
}

/**
 * Holds the page clock through a gesture and advances it one frame's worth per
 * frame, so consecutive wheel events stay inside one gesture session however
 * long the runner takes to deliver them. `release` returns the real clock.
 */
function holdClock(): { frames(count: number): Promise<void>; release(): void } {
  let now = performance.now();
  const spy = vi.spyOn(performance, 'now').mockImplementation(() => now);
  let released = false;
  const release = () => {
    if (released) return;
    released = true;
    spy.mockRestore();
  };
  cleanups.push(release);
  return {
    async frames(count: number) {
      for (let i = 0; i < count; i++) {
        await raf();
        now += 16;
      }
    },
    release,
  };
}

/** Output keeps streaming, a chunk a frame, until the gesture has long ended. */
async function streamPastGestureEnd(surface: Surface): Promise<void> {
  const until = performance.now() + PAST_GESTURE_END_MS;
  while (performance.now() < until) {
    surface.grow(CHUNK_PX);
    await raf();
  }
  await frames(4);
}

/**
 * Suppresses the scroller's next scroll event before any listener sees it, as
 * when the browser coalesces it with the next scroll into one event.
 */
function coalesceNextScrollEvent(scroller: HTMLElement): () => boolean {
  let suppressed = false;
  const hold = (event: Event) => {
    if (event.target !== scroller || suppressed) return;
    suppressed = true;
    event.stopImmediatePropagation();
  };
  window.addEventListener('scroll', hold, { capture: true });
  cleanups.push(() => window.removeEventListener('scroll', hold, { capture: true }));
  return () => suppressed;
}

it('a gesture that leaves a nested box at its top and chains to the outer scroller under a pending shift escapes, and the view holds after it stops', async () => {
  const surface = mountSurface();
  const { scroller, content, controller } = surface;
  const nested = document.createElement('div');
  nested.style.cssText = 'position:absolute;left:0;width:200px;height:200px;overflow:auto';
  const nestedContent = document.createElement('div');
  nestedContent.style.height = '600px';
  nested.appendChild(nestedContent);
  content.appendChild(nested);
  cleanups.push(registerNestedScroller(nested));
  await waitFor(() => distanceToBottom(scroller) <= 1, 'pinned at the bottom');
  nested.style.top = `${scroller.scrollTop + 150}px`;
  nested.scrollTop = 30;
  await frames(2);
  expect(document.elementFromPoint(100, 250), 'the wheel point is over the nested box').toBe(nestedContent);
  expect(controller.escapedFromLock).toBe(false);

  // The gesture starts inside the nested box, which can still move up, so it
  // owns the session. The compositor applies a wheel before the page sees it,
  // so the box keeps room after the first event. Events stay inside the
  // session gap, as a trackpad's do.
  const clock = holdClock();
  await wheelAt(100, 250, -10);
  await clock.frames(1);
  await wheelAt(100, 250, -20);
  await clock.frames(1);
  expect(nested.scrollTop, 'nested box reaches its top').toBe(0);
  expect(controller.escapedFromLock, 'the nested box owns the gesture').toBe(false);

  // A row above the reader grows and the engine shifts the scroller to hold
  // it. That shift's scroll event lands in the same frame as the chained
  // travel, so one event reports both while the shift is still unacknowledged.
  const coalesced = coalesceNextScrollEvent(scroller);
  surface.resize(20);
  controller.applyRelativeShift(20, 'preserveScrollAnchor', { skipClampAdjustment: true });
  await wheelAt(100, 250, -60);
  await withinFrames(() => controller.escapedFromLock, 'the chained gesture escapes follow', 30);
  expect(coalesced(), 'the shift shared its scroll event with the chained travel').toBe(true);
  clock.release();

  const readerTop = scroller.scrollTop;
  await streamPastGestureEnd(surface);
  expect(controller.escapedFromLock).toBe(true);
  expect(scroller.scrollTop).toBe(readerTop);
});

it('a slight upward scroll with a one-pixel rebound while follow runs stays escaped once the gesture stops', async () => {
  const surface = mountSurface();
  const { scroller, controller } = surface;
  await waitFor(() => distanceToBottom(scroller) <= 0.5 && !controller.autoScrollInFlight(), 'resting at the bottom');

  // Output streams and follow carries it to the bottom; follow is still live
  // there between chunks when the reader touches the trackpad.
  const clock = holdClock();
  surface.grow(CHUNK_PX * 4);
  for (let i = 0; i < 120 && distanceToBottom(scroller) > 0.5; i++) await clock.frames(1);
  expect(distanceToBottom(scroller), 'follow reaches the new bottom').toBeLessThanOrEqual(0.5);
  expect(controller.autoScrollInFlight(), 'follow is still running between chunks').toBe(true);

  // A light trackpad touch: a few pixels up, then the finger lifts with a
  // one-pixel rebound before the next chunk arrives.
  await wheelAt(100, 250, -3);
  await clock.frames(1);
  expect(controller.escapedFromLock).toBe(true);
  await wheelAt(100, 250, 1);
  await clock.frames(2);
  clock.release();
  expect(distanceToBottom(scroller)).toBeGreaterThan(0.5);
  expect(controller.escapedFromLock, 'a rebound that does not reach the bottom is not a return').toBe(true);

  const readerTop = scroller.scrollTop;
  await streamPastGestureEnd(surface);
  expect(controller.escapedFromLock).toBe(true);
  expect(scroller.scrollTop).toBe(readerTop);
});

it('a same-frame pre-commit rebound (-3 then +1 before scrollTop moves) stays escaped through later streaming', async () => {
  const surface = mountSurface();
  const { scroller, controller } = surface;
  await waitFor(() => distanceToBottom(scroller) <= 0.5 && !controller.autoScrollInFlight(), 'resting at the bottom');

  const clock = holdClock();
  surface.grow(CHUNK_PX * 4);
  for (let i = 0; i < 120 && distanceToBottom(scroller) > 0.5; i++) await clock.frames(1);
  expect(distanceToBottom(scroller)).toBeLessThanOrEqual(0.5);
  expect(controller.autoScrollInFlight()).toBe(true);

  // Dispatch -3 and +1 synchronously before the browser commits scrollTop
  // (reproducing a compositor-queued upward scroll with a same-frame rebound).
  scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -3, bubbles: true, cancelable: true }));
  scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: 1, bubbles: true, cancelable: true }));
  scroller.scrollTop = Math.max(0, scroller.scrollTop - 2);
  scroller.dispatchEvent(new Event('scroll'));
  clock.release();

  expect(controller.escapedFromLock, 'same-frame rebound must not clear escape before upward scroll commits').toBe(true);
  const readerTop = scroller.scrollTop;
  await streamPastGestureEnd(surface);
  expect(controller.escapedFromLock).toBe(true);
  expect(scroller.scrollTop).toBe(readerTop);
});
