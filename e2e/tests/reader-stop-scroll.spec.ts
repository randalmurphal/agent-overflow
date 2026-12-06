// A reader who scrolls a few pixels up from the bottom while output streams,
// with the one-pixel rebound a trackpad gives as the finger lifts, stays
// where they stopped: later chunks and the end of the turn do not pull the
// timeline back to the bottom. Real wheel input over the real controller
// and virtualizer.
import { waitForScrollSettle } from '../src/scroll.js';
import { test, expect } from './fixtures.js';
import { openStreamingThread } from './reader-stop-helpers.js';

test('a slight upward wheel with a rebound stays escaped while output streams', async ({ harness, page }) => {
  const reader = await openStreamingThread(harness, page);
  await reader.scroll.hover();
  await page.mouse.wheel(0, -3);
  await expect.poll(reader.distance).toBeGreaterThan(1);
  await page.mouse.wheel(0, 1);
  await waitForScrollSettle(reader.scroll);
  expect(await reader.distance(), 'the rebound does not reach the bottom').toBeGreaterThan(1);
  await reader.streamRestAndExpectHeld();
});
