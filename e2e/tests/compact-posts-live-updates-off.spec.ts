// Compact layout: with live updates off, posts show in the order they were written
// (posts-live-updates-off-helpers.ts).
import { test } from './fixtures.js';
import { readPostsWithLiveUpdatesOff } from './posts-live-updates-off-helpers.js';
import { assistantRow } from './sidebar-sections-helpers.js';

test('with live updates off, a closed post shows whole before the next one', async ({ harness, page }) => {
  await readPostsWithLiveUpdatesOff(harness, page, (agent) => assistantRow(page, agent).tap());
});
