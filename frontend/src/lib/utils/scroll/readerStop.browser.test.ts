// Real-Chromium outcomes for a reader who scrolls up a little while output
// streams and then stops: once the gesture ends, follow must not resume and
// pull the viewport back toward the bottom.
//
// Wheel input is real (CDP `Input.dispatchMouseEvent`), so the compositor
// scrolls and the events arrive in the browser's own order. `userEvent.wheel`
// is not used: Playwright first scrolls its target into view, which moves the
// scroller by itself.
import { afterEach, expect, it } from 'vitest';
import { cdp } from 'vitest/browser';
import { createUseStickToBottomController, type UseStickToBottomController } from './index.svelte';
import { registerNestedScroller } from './wheelAttribution';
import { raf, waitFor } from '../../../test/helpers/browserFrames';

const VIEWPORT_PX = 500;
// Past READER_SCROLL_IDLE_MS and the 150ms scrollend debounce.
const PAST_GESTURE_END_MS = 400;

interface Surface {
  scroller: HTMLDivElement;
  content: HTMLDivElement;
  controller: UseStickToBottomController;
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
  return {
    scroller,
    content,
    controller,
    grow(px: number) {
      height += px;
      content.style.height = `${height}px`;
      deliver();
      controller.observe('live-content');
    },
  };
}

function distanceToBottom(el: HTMLElement): number {
  return el.scrollHeight - el.clientHeight - el.scrollTop;
}

/** Page coordinates for a point in this frame (the test runs in an iframe). */
function pagePoint(x: number, y: number): { x: number; y: number } {
  const frame = window.frameElement?.getBoundingClientRect();
  const scale = frame ? frame.width / window.innerWidth : 1;
  return { x: (frame?.left ?? 0) + x * scale, y: (frame?.top ?? 0) + y * scale };
}

async function wheelAt(x: number, y: number, deltaY: number): Promise<void> {
  const frame = window.frameElement?.getBoundingClientRect();
  const scale = frame ? frame.width / window.innerWidth : 1;
  const point = pagePoint(x, y);
  await cdp().send('Input.dispatchMouseEvent', { type: 'mouseWheel', ...point, deltaX: 0, deltaY: deltaY * scale });
}

async function frames(count: number): Promise<void> {
  for (let i = 0; i < count; i++) await raf();
}

async function waitPastGestureEnd(surface: Surface): Promise<void> {
  const until = performance.now() + PAST_GESTURE_END_MS;
  while (performance.now() < until) {
    surface.grow(12);
    await raf();
  }
  await frames(4);
}

it('a gesture that leaves a nested box at its top and chains to the outer scroller escapes, and the view holds after it stops', async () => {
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
  await wheelAt(100, 250, -10);
  await frames(1);
  await wheelAt(100, 250, -20);
  await frames(1);
  expect(nested.scrollTop, 'nested box reaches its top').toBe(0);
  expect(controller.escapedFromLock, 'the nested box owns the gesture').toBe(false);

  await wheelAt(100, 250, -60);
  await waitFor(() => controller.escapedFromLock, 'the chained gesture escapes follow');

  const readerTop = scroller.scrollTop;
  await waitPastGestureEnd(surface);
  expect(controller.escapedFromLock).toBe(true);
  expect(scroller.scrollTop).toBe(readerTop);
});

it('a slight upward scroll from the resting bottom with a one-pixel rebound stays escaped once the gesture stops', async () => {
  const surface = mountSurface();
  const { scroller, controller } = surface;
  await waitFor(() => distanceToBottom(scroller) <= 0.5 && !controller.autoScrollInFlight(), 'resting at the bottom');

  // A light trackpad touch: a few pixels up, then the finger lifts with a
  // one-pixel rebound before the next chunk arrives.
  await wheelAt(100, 250, -3);
  await frames(1);
  expect(controller.escapedFromLock).toBe(true);
  await wheelAt(100, 250, 1);
  await frames(2);
  expect(distanceToBottom(scroller)).toBeGreaterThan(0.5);
  expect(controller.escapedFromLock, 'a rebound that does not reach the bottom is not a return').toBe(true);

  const readerTop = scroller.scrollTop;
  await waitPastGestureEnd(surface);
  expect(controller.escapedFromLock).toBe(true);
  expect(scroller.scrollTop).toBe(readerTop);
});
