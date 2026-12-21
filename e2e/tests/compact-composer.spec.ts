// Compact composer and workspace picker geometry as a soft keyboard shrinks
// the viewport, touch pass-through from transparent overlay regions to the
// timeline scroller, and compact bottom-right jump-to-bottom placement. The
// draft remains editable and the caret stays in view.
import { composerTransmission, expectClearToolbar } from './composer-contrast.js';
import { swipe } from './background-tray-digest-helpers.js';
import { screenshot } from '../src/screenshot.js';
import { test, expect, type SeedResult } from './fixtures.js';
import { seedAgentThread, startMock, claudeScenario, claudeTurnsScenario, waitForMessageFlush, emit, RESULT_LINE, toolUseLine, toolResultLine, waitForGate, advance } from './agent-visibility-helpers.js';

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
  const top = (await header.boundingBox())!;
  const overlay = (await composer.boundingBox())!;
  const reserve = page.getByTestId('composer-activity-reserve');
  const strip = (await reserve.boundingBox())!;
  expect(top.height).toBeLessThanOrEqual(48);
  // Keep the controls within their budget and at least 200px of chat
  // above the full overlay, even with the keyboard and four draft lines.
  expect(overlay.height - strip.height).toBeLessThanOrEqual(182);
  expect(overlay.y - (top.y + top.height)).toBeGreaterThanOrEqual(200);
  const x = strip.x + strip.width / 2;
  const y = strip.y + strip.height / 2;
  expect(await page.getByTestId('message-timeline-scroll').evaluate(
    (el, point) => el.contains(document.elementFromPoint(point.x, point.y)), { x, y },
  )).toBe(true);
  const [transmission] = await composerTransmission(page, reserve, [x]);
  expect(transmission).toBeGreaterThan(0.98);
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

test('compact controls leave the timeline clear between them', async ({ harness, page }) => {
  await seedAgentThread(harness, 'transparent', 'Read behind the toolbar');
  await page.setViewportSize({ width: 390, height: 440 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const input = page.getByLabel('Message Input');
  await expect(input).toBeVisible();
  const gapWidth = await expectClearToolbar(page);
  expect(gapWidth).toBeGreaterThan(64);

  // Narrowing the gap must leave the controls legible and the middle clear
  // once there is room for both edges to fade out.
  await page.setViewportSize({ width: 390 - Math.round(gapWidth) + 32, height: 440 });
  expect(await expectClearToolbar(page)).toBeLessThan(48);
});

test('the recovery warning leaves the restored draft tappable', async ({ harness, page }) => {
  const thread = await seedAgentThread(harness, 'recover', 'Recovered draft');
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeTurnsScenario('recover', [[{ waitSignal: { name: 'hold' } }, { exit: { code: 1 } }]], { holdQueuedInput: true }),
  });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const mock = await startMock(harness, thread);
  await harness.send(thread, 'Start the task.');
  await waitForGate(harness, 'hold');
  const text = 'Check the changelog.';
  await harness.rpc('RegisterQueueItem', thread, text, {});
  await waitForMessageFlush(harness, thread, text);
  await advance(harness, mock, 'hold');

  const input = page.getByLabel('Message Input');
  const warning = page.getByText('may already have been sent');
  await expect(input).toHaveValue(text);
  await expect(warning).toBeVisible();
  // A locator tap alone can wait out a toast that blocks the field.
  await input.tap();
  await expect(input).toBeFocused();
  await expect(warning).toBeVisible();
  await input.fill('Check the revised changelog.');
  await expect(warning).toHaveCount(0);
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
  const todos = page.getByTestId('activity-rail-todos-toggle');
  await expect(todos).toBeVisible();
  const working = (await page.getByTestId('activity-rail-working').boundingBox())!;
  const toggle = (await todos.boundingBox())!;
  const [underChip, gap, underTodos] = await composerTransmission(page, page.locator('[data-activity-rail-row]'), [
    working.x + 3, (working.x + working.width + toggle.x) / 2, toggle.x + 3,
  ]);
  expect(underChip).toBeLessThan(0.02);
  expect(gap).toBeGreaterThan(0.98);
  expect(underTodos).toBeLessThan(0.02);

  const chooser = page.waitForEvent('filechooser');
  await page.getByTestId('composer-attach').click();
  await (await chooser).setFiles({ name: 'retry.png', mimeType: 'image/png',
    buffer: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64') });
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

test('non-interactive composer overlay regions pass touches through to scroll the timeline', async ({
  harness,
  page,
  browserName,
}) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'composer-passthrough',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] },
        threads: [
          {
            title: 'Scroll behind composer',
            provider: 'claude',
            turns: Array.from({ length: 24 }, (_, i) => ({
              userText: `Question ${i + 1}`,
              items: [{ kind: 'assistant_text', summary: `Detailed answer paragraph ${i + 1} with enough content to fill the phone viewport.` }],
            })),
          },
        ],
      },
    ],
  });
  const id = seed.projects[0].threadIds[0];
  await harness.rpc('HarnessSetScenario', {
    scenario: {
      ...(claudeScenario('composer-passthrough', [
        emit([
          toolUseLine('msg-todo', 'todo', 'TodoWrite', {
            todos: [{ content: 'Inspect hit targets', activeForm: 'Inspecting hit targets', status: 'in_progress' }],
          }),
          toolResultLine('todo', 'Todos updated'),
        ]),
        { waitSignal: { name: 'hold' } },
        { drainQueuedInput: true },
        emit([RESULT_LINE]),
      ]) as object),
      claude: { holdQueuedInput: true },
    },
  });
  await page.setViewportSize({ width: 390, height: 780 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const mock = await startMock(harness, id);
  await harness.send(id, 'Start working');
  await waitForGate(harness, 'hold');

  // Queue a second message while working so SendQueuePreview renders above the rail.
  const input = page.getByLabel('Message Input');
  await input.fill('Queued follow-up note');
  await page.getByTestId('composer-send').tap();
  const queuePreview = page.getByTestId('send-queue-preview');
  const working = page.getByTestId('activity-rail-working');
  const todos = page.getByTestId('activity-rail-todos-toggle');
  const attach = page.getByTestId('composer-attach');
  const telemetry = page.getByTestId('composer-telemetry');
  const model = page.getByTestId('composer-model-menu-trigger');
  const stop = page.getByTestId('composer-interrupt');
  const scroller = page.getByTestId('message-timeline-scroll');
  await expect(queuePreview).toBeVisible();
  await expect(working).toBeVisible();
  await expect(todos).toBeVisible();
  await expect.poll(() => scroller.evaluate(el => el.scrollTop)).toBeGreaterThan(200);

  const hitAt = (x: number, y: number, expectedTestId?: string) => page.evaluate(({ x, y, expectedTestId }) => {
    const el = document.elementFromPoint(x, y);
    const scrollerEl = document.querySelector('[data-testid="message-timeline-scroll"]');
    const overlayEl = document.querySelector('[data-composer-overlay]');
    const composerRoot = document.querySelector('[data-testid="composer-root"]');
    return {
      inScroller: Boolean(el && scrollerEl?.contains(el)),
      inOverlay: Boolean(el && overlayEl?.contains(el)),
      inComposerRoot: Boolean(el && composerRoot?.contains(el)),
      inExpected: expectedTestId ? Boolean(el?.closest(`[data-testid="${expectedTestId}"]`)) : false,
      testId: el?.closest<HTMLElement>('[data-testid]')?.getAttribute('data-testid') ?? null,
    };
  }, { x, y, expectedTestId });

  const workingBox = (await working.boundingBox())!;
  const todosBox = (await todos.boundingBox())!;
  const queueBox = (await queuePreview.boundingBox())!;
  const attachBox = (await attach.boundingBox())!;
  const telemetryBox = (await telemetry.boundingBox())!;
  const modelBox = (await model.boundingBox())!;
  const stopBox = (await stop.boundingBox())!;
  const gridBox = (await page.locator('.composer-grid').boundingBox())!;
  const inputBox = (await input.boundingBox())!;

  const railGapX = (workingBox.x + workingBox.width + todosBox.x) / 2;
  const railGapY = workingBox.y + workingBox.height / 2;
  const toolbarGapX = (attachBox.x + attachBox.width + telemetryBox.x) / 2;
  const toolbarGapY = attachBox.y + attachBox.height / 2;

  // Transparent gaps and passive text above/below the composer pass through to the timeline.
  for (const [label, x, y] of [
    ['activity rail gap', railGapX, railGapY],
    ['passive working chip', workingBox.x + workingBox.width / 2, railGapY],
    ['send queue preview', queueBox.x + queueBox.width / 2, queueBox.y + queueBox.height / 2],
    ['toolbar gap', toolbarGapX, toolbarGapY],
  ] as const) {
    const hit = await hitAt(x, y);
    expect(hit.inScroller, `${label} should hit the timeline scroller (got ${JSON.stringify(hit)})`).toBe(true);
    expect(hit.inOverlay, `${label} should not hit the composer overlay`).toBe(false);
  }

  // Interactive controls and the opaque card surface (including ::before left padding) stay hit-testable.
  for (const [label, x, y, expectedTestId] of [
    ['todos toggle', todosBox.x + todosBox.width / 2, todosBox.y + todosBox.height / 2, 'activity-rail-todos-toggle'],
    ['model trigger', modelBox.x + modelBox.width / 2, modelBox.y + modelBox.height / 2, 'composer-model-menu-trigger'],
    ['attach button', attachBox.x + attachBox.width / 2, attachBox.y + attachBox.height / 2, 'composer-attach'],
    ['stop button', stopBox.x + stopBox.width / 2, stopBox.y + stopBox.height / 2, 'composer-interrupt'],
    ['composer card left padding', gridBox.x + 3, inputBox.y + inputBox.height / 2, 'composer-root'],
  ] as const) {
    const hit = await hitAt(x, y, expectedTestId);
    expect(hit.inComposerRoot, `${label} should hit composer-root (got ${JSON.stringify(hit)})`).toBe(true);
    expect(hit.inScroller, `${label} should not fall through to timeline`).toBe(false);
    expect(hit.inExpected, `${label} should resolve inside ${expectedTestId} (got ${JSON.stringify(hit)})`).toBe(true);
  }

  // Structural guard: no enabled visible interactive control under the composer overlay is left pointer-events: none.
  const deadControls = await page.evaluate(() => {
    const overlay = document.querySelector('[data-composer-overlay]');
    if (!overlay) return ['missing composer-overlay'];
    const dead: string[] = [];
    for (const el of overlay.querySelectorAll<HTMLElement>('button, textarea, input, [role="button"], a')) {
      if (el.hidden || el.matches(':disabled') || el.getBoundingClientRect().width === 0) continue;
      if (getComputedStyle(el).pointerEvents === 'none') {
        dead.push(el.getAttribute('data-testid') || el.getAttribute('aria-label') || el.tagName);
      }
    }
    return dead;
  });
  expect(deadControls, 'enabled interactive controls inside composer overlay must stay clickable').toEqual([]);

  // Opaque direct-child bars under composer-root (e.g. shell hint) stay opaque to pointer hits.
  await input.fill('!echo hi');
  const shellHint = page.getByTestId('composer-shell-hint');
  await expect(shellHint).toBeVisible();
  const shellHintBox = (await shellHint.boundingBox())!;
  const shellHintHit = await hitAt(shellHintBox.x + shellHintBox.width / 2, shellHintBox.y + shellHintBox.height / 2, 'composer-shell-hint');
  expect(shellHintHit.inComposerRoot, `shell hint should hit composer-root (got ${JSON.stringify(shellHintHit)})`).toBe(true);
  expect(shellHintHit.inScroller, 'shell hint should not fall through to timeline').toBe(false);
  expect(shellHintHit.inExpected, 'shell hint should resolve inside composer-shell-hint').toBe(true);
  await input.fill('');
  await expect(shellHint).toBeHidden();

  // Expanded ActivityRailDetails stays opaque and interactive, then collapses cleanly.
  await todos.tap();
  await page.getByTestId('pin-todos').tap();
  const details = page.getByTestId('activity-rail-details');
  await expect(details).toBeVisible();
  const detailsBox = (await details.boundingBox())!;
  const detailsHit = await hitAt(detailsBox.x + detailsBox.width / 2, detailsBox.y + detailsBox.height / 2);
  expect(detailsHit.inComposerRoot).toBe(true);
  expect(detailsHit.inScroller).toBe(false);
  await todos.tap();
  await expect(details).toBeHidden();

  // Real touch drag starting inside the transparent strip above the composer scrolls the timeline.
  if (browserName === 'chromium') {
    const freshWorking = (await working.boundingBox())!;
    const freshTodos = (await todos.boundingBox())!;
    const swipeX = (freshWorking.x + freshWorking.width + freshTodos.x) / 2;
    const swipeY = freshWorking.y + freshWorking.height / 2;
    const before = await scroller.evaluate(el => el.scrollTop);
    await swipe(page, swipeX, swipeY, swipeY + 180);
    await expect.poll(() => scroller.evaluate(el => el.scrollTop)).toBeLessThan(before - 40);
  }

  await advance(harness, mock, 'hold');
});

test('compact jump-to-bottom is a bottom-right circle that hugs the card and lifts for right-side rail chips', async ({
  harness,
  page,
  browserName,
}) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'compact-jump-placement',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] },
        threads: [
          {
            title: 'Compact jump placement',
            provider: 'claude',
            turns: Array.from({ length: 24 }, (_, i) => ({
              userText: `Turn ${i + 1}`,
              items: [{ kind: 'assistant_text', summary: `Paragraph ${i + 1} with enough content to fill the phone viewport.` }],
            })),
          },
        ],
      },
    ],
  });
  const id = seed.projects[0].threadIds[0];
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeScenario('compact-jump-placement', [
      { waitSignal: { name: 'add-todos' } },
      emit([
        toolUseLine('msg-todo', 'todo', 'TodoWrite', {
          todos: [{ content: 'Check right-side lift', activeForm: 'Checking right-side lift', status: 'in_progress' }],
        }),
        toolResultLine('todo', 'Todos updated'),
      ]),
      { waitSignal: { name: 'finish' } },
      emit([RESULT_LINE]),
    ]),
  });
  await page.setViewportSize({ width: 390, height: 780 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const scroller = page.getByTestId('message-timeline-scroll');
  const grid = page.locator('.composer-grid');
  const jump = page.getByTestId('scroll-to-bottom');
  await expect.poll(() => scroller.evaluate(el => el.scrollTop)).toBeGreaterThan(200);

  // Scroll up to detach from bottom (real swipe on Chromium; synthetic wheel
  // fallback on WebKit where Playwright lacks touch-drag automation).
  if (browserName === 'chromium') {
    await swipe(page, 195, 220, 520);
  } else {
    await scroller.evaluate(el => {
      el.dispatchEvent(new WheelEvent('wheel', { deltaY: -320, bubbles: true }));
      el.scrollTop = Math.max(0, el.scrollTop - 320);
    });
  }
  await expect(jump).toBeVisible();
  await expect(jump).toHaveAccessibleName('Jump to bottom');

  // Idle: compact 36x36 circle tucked near the right edge, ~8px above the composer card.
  const idleJump = (await jump.boundingBox())!;
  const idleGrid = (await grid.boundingBox())!;
  expect(idleJump.width).toBeCloseTo(36, 0);
  expect(idleJump.height).toBeCloseTo(36, 0);
  expect(390 - (idleJump.x + idleJump.width)).toBeLessThanOrEqual(16);
  expect(idleGrid.y - (idleJump.y + idleJump.height)).toBeGreaterThanOrEqual(6);
  expect(idleGrid.y - (idleJump.y + idleJump.height)).toBeLessThanOrEqual(12);

  // Active turn with left-side Working chip only: wait two frames so any
  // MutationObserver + rAF re-measure settles, then confirm the circle stayed snug.
  const mock = await startMock(harness, id);
  await harness.send(id, 'Run work');
  await waitForGate(harness, 'add-todos');
  await expect(page.getByTestId('activity-rail-working')).toBeVisible();
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  const workingJump = (await jump.boundingBox())!;
  const workingGrid = (await grid.boundingBox())!;
  expect(workingGrid.y - (workingJump.y + workingJump.height)).toBeGreaterThanOrEqual(6);
  expect(workingGrid.y - (workingJump.y + workingJump.height)).toBeLessThanOrEqual(12);

  // Right-side Todos + menu chips appear: circle lifts cleanly above the rail row with zero overlap.
  await advance(harness, mock, 'add-todos');
  const railRow = page.locator('[data-activity-rail-row]');
  await expect(page.getByTestId('activity-rail-todos-toggle')).toBeVisible();
  await expect.poll(async () => {
    const jb = (await jump.boundingBox())!;
    const rb = (await railRow.boundingBox())!;
    return rb.y - (jb.y + jb.height);
  }).toBeGreaterThanOrEqual(6);

  // Wait for any momentum fling from the swipe to finish before tapping
  // (Chromium swallows a tap during an active fling to cancel momentum).
  await scroller.evaluate(el => new Promise<void>(resolve => {
    let last = el.scrollTop;
    const check = () => {
      const now = el.scrollTop;
      if (Math.abs(now - last) < 0.5) resolve();
      else {
        last = now;
        requestAnimationFrame(check);
      }
    };
    requestAnimationFrame(check);
  }));

  // Tapping the circle returns to the bottom and hides it.
  await jump.tap();
  await expect(jump).toBeHidden();
  await advance(harness, mock, 'finish');
});
