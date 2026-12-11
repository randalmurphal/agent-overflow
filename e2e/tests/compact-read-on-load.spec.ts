// Loading a thread into a pane reads nothing under the compact layout
// (docs/decisions.md, "Sidebar, threads, drafts"): a reload restores the
// layout on the list screen, so its focused pane, hidden behind the list,
// keeps its flag, a reload of a hidden page keeps it too, and showing the
// thread reads it.
import { test, expect } from './fixtures.js';
import { rowIn } from './sidebar-sections-helpers.js';
import { flagLineOf, reloadHidden, seedFlaggedThreads, setHidden } from './read-on-load-helpers.js';

test('compact: a reload restores the pane without reading it, and showing it reads it', async ({ harness, page }) => {
  test.setTimeout(120_000);
  const { flagged, pending, caughtUp } = await seedFlaggedThreads(harness, 'compact-read-on-load');
  const flagLine = flagLineOf(page, flagged);
  const screen = page.locator('html');

  // The thread opens while nobody is looking.
  await harness.open(page);
  await setHidden(page, true);
  await rowIn(page, flagged).tap();
  await expect(screen).toHaveAttribute('data-compact-screen', 'thread');
  await caughtUp(page);
  expect(await pending()).toBe(true);

  // ---- Reloaded in front: the list shows, the pane is behind it.
  await page.reload();
  await expect(screen).toHaveAttribute('data-compact-screen', 'list');
  await caughtUp(page);
  await expect(flagLine).toHaveAttribute('data-kind', 'review');
  expect(await pending()).toBe(true);

  // ---- Reloaded hidden: still pending.
  await reloadHidden(page);
  await caughtUp(page);
  await expect(flagLine).toHaveAttribute('data-kind', 'review');
  expect(await pending()).toBe(true);

  // ---- The person looks and opens the thread: read.
  await setHidden(page, false);
  await rowIn(page, flagged).tap();
  await expect(screen).toHaveAttribute('data-compact-screen', 'thread');
  await expect.poll(pending, { message: 'the read covers the flag once the strip shows the thread' }).toBe(false);
});
