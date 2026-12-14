// Compact composer and workspace picker geometry as a soft keyboard shrinks
// the viewport. The draft remains editable and the caret stays in view.
import { screenshot } from '../src/screenshot.js';
import { test, expect } from './fixtures.js';
import { seedAgentThread, startMock, claudeScenario, emit, RESULT_LINE, toolUseLine, toolResultLine, waitForGate, advance } from './agent-visibility-helpers.js';

test('a short viewport preserves room for chat and the full draft', async ({ harness, page }) => {
  await seedAgentThread(harness, 'phone-composer', 'Check the retry queue', 'codex');
  await page.setViewportSize({ width: 390, height: 780 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const facts = page.getByTestId('chat-header-facts');
  const input = page.getByLabel('Message Input');
  const header = page.getByTestId('chat-header');
  const composer = page.getByTestId('composer-overlay');
  const draft = Array.from({ length: 10 }, (_, index) => `Line ${index}`).join('\n');
  const linesShown = () => input.evaluate((node) => {
    const style = getComputedStyle(node);
    return Math.round((node.clientHeight - parseFloat(style.paddingTop) - parseFloat(style.paddingBottom)) / parseFloat(style.lineHeight));
  });

  await expect(facts).toBeVisible();
  await input.tap();
  const singleLine = 'Check the retry path again.';
  await input.fill(singleLine);
  await expect.poll(linesShown).toBe(1);
  await input.fill(draft);
  await expect.poll(linesShown).toBeGreaterThan(4);
  await page.setViewportSize({ width: 390, height: 440 });
  await expect.poll(linesShown).toBe(4);
  await expect(facts).toBeVisible();
  await expect.poll(() => input.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight)).toBeLessThanOrEqual(1);
  await expect.poll(() => input.evaluate((el) => el.clientHeight / parseFloat(getComputedStyle(el).lineHeight))).toBeCloseTo(4, 1);
  await expect(input).toBeFocused();
  await expect(input).toHaveValue(draft);
  await page.keyboard.press('ControlOrMeta+Shift+b');
  await expect(page.getByRole('menu', { name: 'Branches' })).toBeVisible();
  await expect(facts).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(facts).toBeVisible();
  expect((await header.boundingBox())!.height).toBeLessThanOrEqual(48);
  expect((await composer.boundingBox())!.height).toBeLessThanOrEqual(182);
  await screenshot(page, { path: test.info().outputPath('phone-draft.png'), scale: 'css' });
  await facts.tap();
  await expect(page.getByTestId('chat-header-worktree')).toBeVisible();
  await screenshot(page, { path: test.info().outputPath('phone-workspace.png'), scale: 'css' });
  await facts.tap();
  await expect(page.getByTestId('workspace-menu')).toBeHidden();
  await page.setViewportSize({ width: 390, height: 780 });
  await expect(facts).toBeVisible();
  await expect.poll(linesShown).toBeGreaterThan(4);
  await expect(input).toHaveValue(draft);
});

test('tapping Send delivers one message without dismissing the keyboard', async ({ harness, page }) => {
  const id = await seedAgentThread(harness, 'compact-send', 'Send a draft');
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('compact-send', [emit([RESULT_LINE])]) });
  await page.setViewportSize({ width: 390, height: 440 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  await startMock(harness, id);
  const input = page.getByLabel('Message Input');
  await input.tap();
  await input.fill('Check the retry path.');
  await page.getByTestId('composer-send').tap();
  await expect(input).toHaveValue('');
  await expect(input).toBeFocused();
  await expect(page.getByText('Check the retry path.', { exact: true })).toHaveCount(1);
});

test('approval and attachment rows share the draft outline with pinned activity', async ({ harness, page }) => {
  const id = await seedAgentThread(harness, 'retry', 'Check retries');
  const input = { file_path: 'retry.ts', content: 'export const retries = 3;' };
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('composer-rows', [
    emit([
      toolUseLine('msg-todo', 'todo', 'TodoWrite', { todos: [
        { content: 'Check retry limits', activeForm: 'Checking retry limits', status: 'in_progress' },
        { content: 'Test recovery', activeForm: 'Testing recovery', status: 'pending' },
      ] }),
      toolResultLine('todo', 'Todos updated'),
    ]),
    { waitSignal: { name: 'approve' } },
    emit([toolUseLine('msg-write', 'write', 'Write', input)]),
    { approval: { toolName: 'Write', toolUseId: 'write', input, onAllow: [emit([toolResultLine('write', 'Done'), RESULT_LINE])] } },
  ]) });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const mock = await startMock(harness, id);
  await harness.send(id, 'Check retry limits');
  await waitForGate(harness, 'approve');
  const chooser = page.waitForEvent('filechooser');
  await page.getByTestId('composer-attach').click();
  await (await chooser).setFiles({ name: 'retry.png', mimeType: 'image/png',
    buffer: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64') });
  const todos = page.getByTestId('activity-rail-todos-toggle');
  for (const kind of ['attachment-row', 'pending-approval']) {
    if (kind === 'pending-approval') await advance(harness, mock, 'approve');
    const row = page.getByTestId('composer-' + kind);
    await expect(row).toBeVisible();
    for (const pinned of [false, true]) {
      if (pinned) {
        await todos.click();
        await page.getByTestId('pin-todos').click();
      }
      for (const width of [390, 900, 1440]) {
        await page.setViewportSize({ width, height: 850 });
        await expect(page.getByTestId('composer-workspace-strip')).toHaveCount(width === 1440 ? 1 : 0);
        await expect.poll(() => row.evaluate(el => {
          const grid = el.closest('.composer-grid');
          if (!grid) return false;
          const field = grid.querySelector('textarea')!;
          const outline = getComputedStyle(grid, '::before');
          const rowBox = el.getBoundingClientRect();
          const box = grid.getBoundingClientRect();
          return Math.abs(rowBox.width - (box.width - 2)) < 1 && field.clientWidth >= box.width - 68 &&
            rowBox.top >= box.top && rowBox.bottom <= field.getBoundingClientRect().top &&
            rowBox.left > box.left && rowBox.right < box.right && parseFloat(outline.height) >= rowBox.height + field.clientHeight;
        })).toBe(true);
        await screenshot(page, { path: test.info().outputPath(`${kind}-${width}-${pinned}.png`), scale: 'css' });
      }
      if (pinned) await todos.click();
    }
  }
  await page.getByTestId('approval-allow').click();
  await expect(page.getByTestId('composer-pending-approval')).toBeHidden();
  await expect(page.getByTestId('composer-attachment-row')).toBeVisible();
});
