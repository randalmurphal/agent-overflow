// Compact composer and workspace picker geometry as a soft keyboard shrinks
// the viewport. The draft remains editable and the caret stays in view.
import { swipe } from './background-tray-digest-helpers.js';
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

test('compact controls dim the timeline more than the gap between them', async ({ harness, page }) => {
  await seedAgentThread(harness, 'transparent', 'Read behind the toolbar');
  await page.setViewportSize({ width: 390, height: 440 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const input = page.getByLabel('Message Input');
  await expect(input).toBeVisible();
  const toolbar = page.getByTestId('composer-toolbar');
  // The difference between white and black behind the same pixels is
  // how much of the timeline shows through, regardless of the theme.
  async function capture(color: string) {
    await page.getByTestId('message-timeline-scroll').evaluate((el, bg) => el.style.backgroundColor = bg, color);
    return { draft: await input.screenshot(), bar: (await toolbar.screenshot({ scale: 'css' })).toString('base64') };
  }
  async function transmission() {
    const model = (await page.getByTestId('composer-model-menu-trigger').boundingBox())!;
    const clip = (await page.getByTestId('composer-attach').boundingBox())!;
    const meters = (await page.getByTestId('composer-telemetry').boundingBox())!;
    const row = (await toolbar.boundingBox())!;
    const dark = await capture('black');
    const light = await capture('white');
    expect(dark.draft.equals(light.draft)).toBe(true);
    const points = [
      model.x + model.width / 2,
      (clip.x + clip.width + meters.x) / 2,
      meters.x + meters.width / 2,
    ];
    const [underModel, gap, underMeters] = await page.evaluate(async ({ images, points, row }) => {
      const canvas = new OffscreenCanvas(row.width, row.height);
      const ctx = canvas.getContext('2d')!;
      ctx.globalCompositeOperation = 'difference';
      for (const image of images) {
        const bytes = Uint8Array.from(atob(image), char => char.charCodeAt(0));
        const bitmap = await createImageBitmap(new Blob([bytes], { type: 'image/png' }));
        ctx.drawImage(bitmap, 0, 0);
        bitmap.close();
      }
      // A clear pixel in each column avoids sampling the glyphs.
      return points.map(x => {
        const column = ctx.getImageData(Math.round(x - row.x), 0, 1, canvas.height);
        return Math.max(...column.data.filter((_, i) => i % 4 === 0)) / 255;
      });
    }, { images: [dark.bar, light.bar], points, row });
    return { underModel, gap, underMeters, gapWidth: meters.x - clip.x - clip.width };
  }
  const { underModel, gap, underMeters, gapWidth } = await transmission();
  for (const control of [underModel, underMeters]) {
    expect(control).toBeGreaterThan(0.1);
    expect(control).toBeLessThan(0.3);
  }
  expect(gapWidth).toBeGreaterThan(64);
  expect(gap).toBeGreaterThan(0.65);
  expect(gap).toBeLessThan(0.9);

  // When the groups almost touch, the fade must not leave a bright stripe.
  await page.setViewportSize({ width: 390 - Math.round(gapWidth) + 16, height: 440 });
  const narrow = await transmission();
  expect(narrow.gap).toBeLessThan(0.3);
});

test('a tap near the draft edge sends once and releases the keyboard', async ({ harness, page }) => {
  const id = await seedAgentThread(harness, 'compact-send', 'Send a draft');
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('compact-send', [emit([RESULT_LINE])]) });
  await page.setViewportSize({ width: 390, height: 440 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  await startMock(harness, id);
  const input = page.getByLabel('Message Input');
  await input.tap();
  const send = page.getByTestId('composer-send');
  await expect(send).toBeDisabled();
  const disabled = (await send.boundingBox())!;
  await page.touchscreen.tap(disabled.x + disabled.width / 2, disabled.y + disabled.height / 2);
  await expect(input).toBeFocused();
  await input.fill('Check the retry path.');
  const actions = await page.getByTestId('composer-actions').boundingBox();
  if (!actions) throw new Error('Missing send target');
  // Land in the inset just beyond the painted circle. A miss also blurs
  // the field, so verify the submitted message as well as focus.
  const x = actions.x + actions.width - 3;
  const y = actions.y + actions.height / 2;
  expect(await page.getByTestId('composer-send').evaluate((button, point) =>
    button.contains(document.elementFromPoint(point.x, point.y)), { x, y })).toBe(true);
  await page.touchscreen.tap(x, y);
  await expect(input).toHaveValue('');
  await expect(input).not.toBeFocused();
  await expect(page.getByText('Check the retry path.', { exact: true })).toHaveCount(1);
});

test('only a deliberate downward pull on the timeline releases the draft', async ({ harness, page, browserName }) => {
  await seedAgentThread(harness, 'pull', 'Read history');
  await page.setViewportSize({ width: 390, height: 440 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const input = page.getByLabel('Message Input');
  await input.tap();
  await input.fill('Keep this draft');
  const drag = async (from: number, to: number) => {
    if (browserName === 'chromium') return swipe(page, 150, from, to);
    // WebKit has tap automation only. Dispatch the same timeline touch
    // sequence as compact-reader-stop-scroll, with the real field focused.
    await page.getByTestId('message-timeline-scroll').evaluate((el, { from, to }) => {
      const touch = (type: string, clientY?: number) => {
        const event = new Event(type, { bubbles: true });
        Object.defineProperty(event, 'touches', { value: clientY ? [{ clientX: 150, clientY }] : [] });
        el.dispatchEvent(event);
      };
      touch('touchstart', from);
      touch('touchmove', (from + to) / 2);
      touch('touchmove', to);
      touch('touchend');
    }, { from, to });
  };
  await drag(245, 110);
  await expect(input).toBeFocused();
  await drag(110, 154);
  await expect(input).toBeFocused();
  await drag(110, 245);
  await expect(input).not.toBeFocused();
  await expect(input).toHaveValue('Keep this draft');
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
        await expect(page.getByTestId('composer-workspace-strip')).toHaveCount(width === 390 ? 0 : 1);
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
