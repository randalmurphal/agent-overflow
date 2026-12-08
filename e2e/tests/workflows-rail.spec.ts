// A workflow run bound to a thread in the composer's Background tray, on
// desktop: the Workflows pane opens beside the thread, which stays on screen.
import { test, expect } from './fixtures.js';
import { expectRunningThenParked, openRowInWorkflows, openThreadWithBoundRun } from './workflows-rail-helpers.js';

test('a bound run is a Background tray row that opens beside the thread', async ({ harness, page }) => {
  const runId = await openThreadWithBoundRun(harness, page);
  await expectRunningThenParked(harness, page, runId);
  await openRowInWorkflows(page, runId);
  await expect(page.locator('section[data-pane-kind="thread"]').getByTestId('composer-root')).toBeVisible();
});
