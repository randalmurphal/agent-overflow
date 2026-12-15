import type { Locator, Page } from '@playwright/test';

import { expect } from './fixtures.js';

/**
 * A held touch, the way a device produces one: raw touch events through
 * CDP, so the app's own long-press detector (utils/longPressContextMenu.ts)
 * is what turns it into a menu. Playwright's `tap` is a tap, and no engine
 * under emulation raises `contextmenu` for a hold on its own. The touch is
 * released once `opens` is visible.
 */
export async function longPress(page: Page, target: Locator, opens: Locator): Promise<void> {
  // A raw touch has none of the actionability waits Playwright's `tap`
  // makes. A transport strip occupies a row above the list in compact
  // layout, so a box measured while one is up is stale once it leaves.
  await expect(page.getByTestId('transport-status-banner')).toHaveCount(0);
  await target.scrollIntoViewIfNeeded();
  // A section above the target can still grow after the scroll. Measure
  // and hit-test together on every attempt, then use that exact point.
  let point!: { x: number; y: number; clear: boolean };
  await expect.poll(async () => {
    point = await target.evaluate(el => {
      const box = el.getBoundingClientRect();
      const x = box.x + box.width / 2;
      const y = box.y + box.height / 2;
      const hit = document.elementFromPoint(x, y);
      return { x, y, clear: hit !== null && el.contains(hit) };
    });
    return point.clear;
  }, { message: 'the long-press point is covered' }).toBe(true);
  const { x, y } = point;
  const cdp = await page.context().newCDPSession(page);
  try {
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x, y }] });
    // Hold until the app has answered the press, so the release cannot race
    // the detector's timer.
    await expect(opens).toBeVisible();
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
  } finally {
    await cdp.detach();
  }
}
