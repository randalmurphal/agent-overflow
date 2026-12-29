// A posts turn under the compact layout (and WebKit, in the mobile-webkit
// project): the folded run starts collapsed and asks for no thumbnail, its
// posts are messages outside it with a divider only on the one directly
// below the run, and tapping it open shows the folded image, which opens
// the lightbox. The desktop spec, posts-run.spec.ts, covers the rest of
// the turn.
import { test, expect } from './fixtures.js';
import {
  FINAL_POST,
  FIRST_POST,
  FOLDED_PROSE,
  PLAIN_IMAGE,
  POSTS_IMAGE,
  recordThumbnailRequests,
  seedPostsThread,
} from './posts-run-helpers.js';

const TITLE = 'Compact posts turn';

test('a posts run opens on a tap and its image opens the lightbox', async ({ harness, page }) => {
  const thumbnails = recordThumbnailRequests(page);
  const { attachmentIds } = await seedPostsThread(harness, 'compact-posts-run', TITLE);
  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: TITLE }).tap();
  const timeline = page.getByTestId('message-timeline-scroll');

  const run = timeline.getByTestId('activity-run').filter({ hasText: 'notes' });
  await expect(run).toHaveAttribute('data-collapsed', 'true');
  // The barrier, as on desktop: the ordinary turn's image has loaded.
  await run.scrollIntoViewIfNeeded();
  const plain = timeline.getByLabel(`Preview ${PLAIN_IMAGE}`).locator('img');
  await expect.poll(() => plain.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth)).toBeGreaterThan(0);
  expect(thumbnails).not.toContain(attachmentIds.get(POSTS_IMAGE));
  await expect(timeline.getByText(FOLDED_PROSE)).toHaveCount(0);

  await expect(timeline.getByText(FIRST_POST)).toBeVisible();
  await expect(timeline.getByText(FINAL_POST)).toBeVisible();
  const row = (text: string) => timeline.locator('[data-row-geometry-content]').filter({ hasText: text });
  await expect(row(FIRST_POST).getByTestId('response-divider')).toHaveAttribute('data-final-response', 'false');
  await expect(row(FINAL_POST).getByTestId('response-divider')).toHaveCount(0);

  await run.getByTestId('activity-run-header').tap();
  await expect(run).toHaveAttribute('data-collapsed', 'false');
  await expect(run.getByText(FOLDED_PROSE)).toBeVisible();
  const tile = run.getByLabel(`Preview ${POSTS_IMAGE}`);
  await tile.scrollIntoViewIfNeeded();
  const picture = tile.locator('img');
  await expect.poll(() => picture.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth)).toBeGreaterThan(0);
  expect(thumbnails).toContain(attachmentIds.get(POSTS_IMAGE));

  await tile.tap();
  const dialog = page.getByRole('dialog', { name: POSTS_IMAGE });
  await expect(dialog).toBeVisible();
  const full = dialog.locator('[data-lightbox-picture]');
  await expect.poll(() => full.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth)).toBeGreaterThan(0);
});
