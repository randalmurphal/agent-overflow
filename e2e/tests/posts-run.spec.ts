// A posts turn on the desktop timeline. Only what the assistant posts is a
// message: the turn's other prose and its generated image fold into the
// turn's activity run, which starts collapsed and mounts nothing, so its
// image asks for no thumbnail until the reader opens the run. Inside the
// run the prose and the image render as they do outside one, and the image
// opens the lightbox. Errors and question cards stay outside the run, only
// the post directly below the run has a response divider, and the nav rail
// previews the turn's last post. A pending prompt that names a member opens the run until it
// is answered. Compact and WebKit: compact-posts-run.spec.ts.
import { test, expect } from './fixtures.js';
import { RESULT_LINE, claudeScenario, emit, startMock } from './agent-visibility-helpers.js';
import {
  FINAL_POST,
  FIRST_POST,
  FOLDED_PROSE,
  ORDINARY_ANSWER,
  PLAIN_IMAGE,
  POSTS_IMAGE,
  POSTS_TOOL_ID,
  SECOND_POST,
  recordThumbnailRequests,
  seedPostsThread,
} from './posts-run-helpers.js';

const TITLE = 'Posts turn';

test('a posts turn posts messages and folds the rest into a run that loads nothing until opened', async ({ harness, page }) => {
  const thumbnails = recordThumbnailRequests(page);
  const { attachmentIds } = await seedPostsThread(harness, 'posts-run', TITLE);
  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: TITLE }).click();
  const timeline = page.getByTestId('message-timeline-scroll');

  // The barrier: the ordinary turn's image mounted in the same render as
  // the posts run and its thumbnail has loaded, so a mounted posts image
  // would have asked for its own by now.
  const plain = timeline.getByLabel(`Preview ${PLAIN_IMAGE}`).locator('img');
  await expect.poll(() => plain.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth)).toBeGreaterThan(0);

  expect(thumbnails).toContain(attachmentIds.get(PLAIN_IMAGE));
  expect(thumbnails).not.toContain(attachmentIds.get(POSTS_IMAGE));

  const run = timeline.getByTestId('activity-run').filter({ hasText: 'notes' });
  await expect(run.getByTestId('activity-run-header-counts')).toHaveText('1 Bash, 2 notes, 1 thinking');
  await expect(run).toHaveAttribute('data-collapsed', 'true');
  await expect(run.getByTestId('activity-run-clip')).toHaveCount(0);
  await expect(timeline.getByText(FOLDED_PROSE)).toHaveCount(0);

  // The posts, the question card and the error are messages, outside it.
  for (const text of [FIRST_POST, SECOND_POST, FINAL_POST, 'The printer is offline.']) {
    await expect(timeline.getByText(text)).toBeVisible();
  }
  await expect(timeline.getByTestId('async-question-card')).toBeVisible();
  const runs = timeline.getByTestId('activity-run');
  for (const text of [FIRST_POST, SECOND_POST, FINAL_POST, 'The printer is offline.', 'Which colour?']) {
    await expect(runs.getByText(text)).toHaveCount(0);
  }

  // The first post has the plain divider below the run. The pill is for the
  // turn's last post, which follows another post and so has no divider to
  // hold it. The ordinary turn's answer is directly below its run.
  const row = (text: string) => timeline.locator('[data-row-geometry-content]').filter({ hasText: text });
  await expect(row(FINAL_POST).getByTestId('response-divider')).toHaveCount(0);
  await expect(row(FIRST_POST).getByTestId('response-divider')).toHaveAttribute('data-final-response', 'false');
  await expect(row(SECOND_POST).getByTestId('response-divider')).toHaveCount(0);
  await expect(row(ORDINARY_ANSWER).getByTestId('response-divider')).toHaveAttribute('data-final-response', 'true');
  await expect(timeline.locator('[data-final-response="true"]')).toHaveCount(1);

  // The nav rail previews the turn by its last post.
  const ticks = page.getByTestId('message-nav-rail').locator('.nav-rail-tick');
  await expect(ticks).toHaveCount(2);
  const tick = await ticks.nth(1).boundingBox();
  expect(tick).not.toBeNull();
  await page.mouse.move(tick!.x + tick!.width / 2, tick!.y + tick!.height / 2);
  await expect(page.getByTestId('nav-rail-preview')).toContainText(FINAL_POST);
  await expect(page.getByTestId('nav-rail-preview')).not.toContainText(FOLDED_PROSE);
  await page.mouse.move(0, 0);

  // Opened, the run renders its prose and its image in place, and only
  // now asks for the image.
  await run.getByTestId('activity-run-header').click();
  await expect(run).toHaveAttribute('data-collapsed', 'false');
  await expect(run.getByTestId('assistant-message-body').filter({ hasText: FOLDED_PROSE })).toBeVisible();
  const picture = run.getByLabel(`Preview ${POSTS_IMAGE}`).locator('img');
  await expect.poll(() => picture.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth)).toBeGreaterThan(0);
  expect(thumbnails).toContain(attachmentIds.get(POSTS_IMAGE));

  await run.getByLabel(`Preview ${POSTS_IMAGE}`).click();
  const dialog = page.getByRole('dialog', { name: POSTS_IMAGE });
  await expect(dialog).toBeVisible();
  const full = dialog.locator('[data-lightbox-picture]');
  await expect.poll(() => full.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth)).toBeGreaterThan(0);
  await page.keyboard.press('Escape');
  await expect(dialog).toHaveCount(0);

  // The reader's own answer stands.
  await run.getByTestId('activity-run-header').click();
  await expect(run).toHaveAttribute('data-collapsed', 'true');
});

test('a prompt naming a member opens a posts run away from the tail until it is answered', async ({ harness, page }) => {
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeScenario('posts-prompt', [{
      approval: {
        toolName: 'Bash',
        input: { command: 'render card' },
        toolUseId: POSTS_TOOL_ID,
        onAllow: [emit([RESULT_LINE])],
        onDeny: [emit([RESULT_LINE])],
      },
    }]),
  });
  const { threadId } = await seedPostsThread(harness, 'posts-prompt', TITLE);
  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: TITLE }).click();
  const timeline = page.getByTestId('message-timeline-scroll');
  const run = timeline.getByTestId('activity-run').filter({ hasText: 'notes' });
  await expect(run).toHaveAttribute('data-collapsed', 'true');

  await startMock(harness, threadId);
  await harness.send(threadId, 'render it again');
  await harness.waitForEvent('harness:mock', (ev: any) => ev.report.kind === 'approval_pending');
  await expect(page.getByTestId('composer-pending-approval')).toBeVisible();
  // The new turn's message is below the run, so the run is not the tail.
  await expect(timeline.getByText('render it again')).toBeVisible();
  await expect(run).toHaveAttribute('data-collapsed', 'false');
  await expect(run.getByText(FOLDED_PROSE)).toBeVisible();

  await page.getByTestId('approval-allow').click();
  await harness.waitForEvent('harness:mock', (ev: any) => ev.report.kind === 'approval_decided');
  await expect(page.getByTestId('composer-pending-approval')).toHaveCount(0);
  await expect(run).toHaveAttribute('data-collapsed', 'true');
  await harness.waitForEvent('provider:turn_completed');
  await expect(run).toHaveAttribute('data-collapsed', 'true');
});
