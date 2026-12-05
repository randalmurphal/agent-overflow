// A remembered computer this desktop no longer has does not stay the
// app-wide choice. Covers: a boot whose saved choice names a computer the
// manifest does not list moves the choice to this computer and saves it.
import { test, expect } from './fixtures.js';

const SELECTED_COMPUTER_KEY = 'agent-overflow:frontend:selected-computer';

test('a remembered computer that is gone moves the choice to this computer', async ({ page, harness }) => {
  await harness.open(page);
  await page.evaluate((key) => localStorage.setItem(key, JSON.stringify('removed-computer')), SELECTED_COMPUTER_KEY);
  await page.reload();
  // HOME is the empty registry id, stored as JSON.
  await expect.poll(() => page.evaluate((key) => localStorage.getItem(key), SELECTED_COMPUTER_KEY)).toBe('""');
});
