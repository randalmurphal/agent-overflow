// A reader who drags the timeline down slowly while output streams, in
// sub-pixel finger steps, leaves bottom-follow once the drag adds up: later
// chunks and the end of the turn do not pull the timeline back. Runs under
// the compact (Chromium) and mobile-webkit projects.
//
// The touch events are dispatched in the page, each with the scroll it
// drives: neither engine's automation can deliver sub-pixel touch moves
// (Chromium's CDP rounds them, WebKit has no touch-move driver).
import { waitForScrollSettle } from '../src/scroll.js';
import { test, expect } from './fixtures.js';
import { openStreamingThread } from './reader-stop-helpers.js';

test('a slow touch drag in sub-pixel steps escapes follow while output streams', async ({ harness, page }) => {
  const reader = await openStreamingThread(harness, page);
  await reader.scroll.evaluate(async (el) => {
    const startTop = el.scrollTop;
    const box = el.getBoundingClientRect();
    const x = box.left + box.width / 2;
    const startY = box.top + box.height / 2;
    const touch = (type: string, y: number) => {
      const event = new Event(type, { bubbles: true });
      Object.defineProperty(event, 'touches', { value: type === 'touchend' ? [] : [{ clientX: x, clientY: y }] });
      el.dispatchEvent(event);
    };
    touch('touchstart', startY);
    for (let i = 1; i <= 16; i++) {
      touch('touchmove', startY + i * 0.5);
      // Absolute, as the drag's own scroll: the engine may snap each
      // write to its scroll grid, so a relative half pixel would never move.
      el.scrollTop = startTop - i * 0.5;
      await new Promise(requestAnimationFrame);
    }
    touch('touchend', startY + 8);
  });
  await waitForScrollSettle(reader.scroll);
  expect(await reader.distance(), 'the drag moved the timeline off the bottom').toBeGreaterThan(1);
  await reader.streamRestAndExpectHeld();
});
