// A workflow run bound to a thread in the composer's Background tray, on a
// phone: the tray row is a touch-sized target, and opening it glides to the
// Workflows pane while the thread pane stays mounted behind it.
import { test, expect } from './fixtures.js';
import { expectRunningThenParked, openRowInWorkflows, openThreadWithBoundRun } from './workflows-rail-helpers.js';

test('a bound run is a Background tray row that opens in Workflows on a phone', async ({ harness, page }) => {
  const runId = await openThreadWithBoundRun(harness, page);
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'thread');
  await expectRunningThenParked(harness, page, runId);
  const row = page.getByTestId('workflow-run-tray-row');
  expect((await row.boundingBox())!.height).toBeGreaterThanOrEqual(36);
  await openRowInWorkflows(page, runId);
  await expect(page.locator('section[data-pane-kind="workflows"]').getByTestId('workflows-pane')).toBeInViewport();
});
