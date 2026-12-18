// A comment posted now whose pane closes mid-send on desktop: the
// companion review closes with its close button while the forge holds the
// post's answer. Refused, one held toast says it was not sent; lost, that
// it may have been posted. Either copies the text, and the review opened
// again has a fresh editor. Flow and compact twin:
// review-comment-pane-close-flow.ts, compact-review-comment-pane-close.spec.ts.
import { openPullRequestReview } from './forge-helpers.js';
import { openEditor, seedPull } from './review-comment-actions-flow.js';
import { expect, test } from './fixtures.js';
import { failAfterPaneCloses } from './review-comment-pane-close-flow.js';

for (const outcome of ['refused', 'lost'] as const) {
  test(`a comment ${outcome} after its review closed is one held toast with its text to copy`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    await page.emulateMedia({ colorScheme: 'dark' });
    await failAfterPaneCloses(harness, page, false, outcome);
  });
}

test('opening a linked file keeps the covered review’s draft and Find query', async ({ harness, page }) => {
  await seedPull(harness, 'gitlab', 'file-over-review', 'Review while reading');
  await harness.open(page);
  const review = await openPullRequestReview(page, 'Review while reading');
  await expect(review.getByTestId('review-diff-stats')).toBeVisible();
  const comment = (await openEditor(review, 'const five')).locator('textarea');
  await comment.fill('Check the fifth value against the readme.');
  await page.keyboard.press('ControlOrMeta+f');
  const find = review.getByTestId('pane-find-input');
  await find.fill('const five');
  await page.getByRole('link', { name: 'Readme', exact: true }).click();
  const heading = page.getByTestId('workspace-file').getByRole('heading', { name: 'Comments' });
  await heading.click();
  await expect(comment).toBeHidden();
  await heading.selectText();
  await page.keyboard.press('ControlOrMeta+f');
  await expect(find).toHaveValue('const five');
  await page.getByRole('button', { name: 'Close file' }).click();
  await expect(find).toBeVisible();
  await expect(comment).toBeVisible();
  await expect(comment).toHaveValue('Check the fifth value against the readme.');
});
