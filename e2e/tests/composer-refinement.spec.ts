// Browser-level verification of the refined composer:
//   1. Thread Options chords (Mod+Shift+<, Mod+Shift+A), real-browser focus
//      after Popover placement, and Option A status indicator second-click
//      toggle-close (real pointerdown + click).
//   2. Combined Model & Effort chords (Mod+Shift+M/E), real-browser focus,
//      Fast mode Enter toggle + Zap indicator second-click toggle-close, and
//      non-default context chip.
//   3. Settings -> Appearance -> Chat live meter customization, separator
//      hiding, and widest-config geometry on a narrow desktop split pane.
//   4. Split panes keep the project and open individual pickers directly.
//   5. Transparent activity rail and toolbar gaps wheel-scroll the timeline
//      while SendQueuePreview tooltips and interactive controls stay live.
//   6. Desktop jump-to-bottom pill sits centered and snug above the composer
//      card when the rail center is clear, lifting for crowded rails or panels.
import type { Page } from '@playwright/test';
import type { HarnessApp } from '../src/harness.js';
import { composerTransmission, expectClearToolbar } from './composer-contrast.js';
import { screenshot } from '../src/screenshot.js';
import { test, expect, type SeedResult } from './fixtures.js';
import { advance, claudeScenario, claudeUsageResult, emit, RESULT_LINE, startMock, toolResultLine, toolUseLine, waitForGate } from './agent-visibility-helpers.js';

const mod = process.platform === 'darwin' ? 'Meta' : 'Control';

async function seedRefinementThread(harness: Parameters<typeof startMock>[0]): Promise<string> {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'composer-refinement',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] },
        threads: [
          {
            title: 'Refinement check',
            provider: 'claude',
            runtimeMode: 'full-access',
            turns: [{ userText: 'set the stage', items: [{ kind: 'assistant_text', summary: 'Ready.' }] }],
          },
        ],
      },
    ],
  });
  return seed.projects[0].threadIds[0];
}

test('Thread Options chords, placement focus, and Option A indicator second-click toggle close', async ({
  harness,
  page,
}) => {
  await seedRefinementThread(harness);
  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: 'Refinement check' }).click();

  await expect(page.getByTestId('composer-model-menu-trigger')).toBeVisible();
  await expect(page.getByTestId('composer-options-trigger')).toHaveCount(0);
  await expect(page.getByTestId('composer-mode-indicator')).toHaveCount(0);
  await expect(page.getByTestId('composer-access-indicator')).toHaveCount(0);

  // Mod+Shift+< opens Thread Options with real focus after Popover placement; select Plan.
  await page.getByLabel('Message Input').focus();
  await page.keyboard.press(`${mod}+Shift+<`);
  const optionsPopover = page.getByTestId('composer-options-popover');
  await expect(optionsPopover).toBeVisible();
  await expect(page.getByTestId('composer-options-mode-row')).toBeFocused();
  await page.keyboard.press('l');
  await expect(page.getByTestId('composer-options-mode-chat')).toBeFocused();
  await page.keyboard.press('j');
  await page.keyboard.press('Enter');
  await expect(optionsPopover).toHaveCount(0);
  await expect(page.getByTestId('composer-mode-indicator')).toBeVisible();

  // Mod+Shift+A opens directly on Access; select Read-only.
  await page.keyboard.press(`${mod}+Shift+A`);
  await expect(page.getByTestId('composer-options-access-read-only')).toBeVisible();
  await page.getByTestId('composer-options-access-read-only').click();
  const accessIndicator = page.getByTestId('composer-access-indicator');
  await expect(accessIndicator).toHaveAttribute('data-mode', 'read-only');

  // Real pointer click on the Option A indicator opens Access; a second real
  // pointer click toggles it closed (proves cluster anchor exemption).
  await accessIndicator.click();
  await expect(page.getByTestId('composer-options-access-read-only')).toBeVisible();
  await accessIndicator.click();
  await expect(optionsPopover).toHaveCount(0);
});

test('Combined Model & Effort chords, real focus, Fast Zap toggle-close, and non-default context chip', async ({
  harness,
  page,
}) => {
  await seedRefinementThread(harness);
  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: 'Refinement check' }).click();
  await expect(page.getByTestId('composer-fast-indicator')).toHaveCount(0);
  await expect(page.getByTestId('composer-context-chip')).toHaveCount(0);

  // Mod+Shift+E opens focused inside Effort; j -> Fast mode -> Enter enables Fast.
  await page.getByLabel('Message Input').focus();
  await page.keyboard.press(`${mod}+Shift+E`);
  const popover = page.getByTestId('composer-model-effort-popover');
  await expect(popover).toBeVisible();
  await expect(page.getByTestId('composer-effort-section')).toHaveAttribute('data-effort-highlighted', 'true');
  await page.keyboard.press('j');
  await expect(page.getByTestId('composer-fast-toggle')).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(popover).toHaveCount(0);

  // Real pointer clicks on Zap open and toggle closed without flicker.
  const fastIndicator = page.getByTestId('composer-fast-indicator');
  await expect(fastIndicator.locator('[data-meter-icon="zap"]')).toBeVisible();
  await fastIndicator.click();
  await expect(popover).toBeVisible();
  await fastIndicator.click();
  await expect(popover).toHaveCount(0);

  // Reopen with Mod+Shift+E, navigate to Context via j,j, pick non-default 200k.
  await page.keyboard.press(`${mod}+Shift+E`);
  await expect(popover).toBeVisible();
  await page.keyboard.press('j');
  await page.keyboard.press('j');
  await expect(page.getByTestId('composer-context-option-1000000')).toBeFocused();
  await page.keyboard.press('h');
  await expect(page.getByTestId('composer-context-option-200000')).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page.getByTestId('composer-context-chip')).toHaveText('200k');

  // Mod+Shift+M opens on Model (Effort not highlighted); restore default 1M clears chip.
  await page.keyboard.press(`${mod}+Shift+M`);
  await expect(popover).toBeVisible();
  await expect(page.getByTestId('composer-effort-section')).not.toHaveAttribute('data-effort-highlighted', 'true');
  await page.getByTestId('composer-context-option-1000000').click();
  await expect(page.getByTestId('composer-context-chip')).toHaveCount(0);
});

test('desktop toolbar leaves the timeline clear between controls', async ({ harness, page }) => {
  await seedRefinementThread(harness);
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  await expect(page.getByTestId('composer-attach')).toBeVisible();
  const gapWidth = await expectClearToolbar(page);
  expect(gapWidth).toBeGreaterThan(64);

  const icons = page.getByTestId('composer-icon-cluster');
  await expect(icons).toBeHidden();
  expect(await icons.evaluate(el => getComputedStyle(el, '::before').boxShadow)).toBe('none');

  // Disabled buttons still sit over the timeline.
  await page.getByTestId('composer-toolbar').evaluate(el => {
    for (const button of el.querySelectorAll<HTMLButtonElement>(':scope > button')) button.disabled = true;
  });
  await expectClearToolbar(page);
});

test('desktop activity highlights the draft border without changing composer height', async ({ harness, page }) => {
  const threadId = await seedRefinementThread(harness);
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeScenario('activity-height', [{ waitSignal: { name: 'working' } }, emit([RESULT_LINE])]),
  });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const reserve = page.getByTestId('composer-activity-reserve');
  const working = page.getByTestId('activity-rail-working');
  const overlay = page.getByTestId('composer-overlay');
  await expect(reserve).toBeVisible();
  const reserved = (await reserve.boundingBox())!;
  const card = (await page.getByTestId('composer-root').boundingBox())!;
  expect(reserved.y + reserved.height).toBeCloseTo(card.y, 1);
  const idleHeight = (await overlay.boundingBox())!.height;

  const mock = await startMock(harness, threadId);
  await harness.send(threadId, 'Check the build');
  await waitForGate(harness, 'working');
  await expect(working).toBeVisible();
  await expect(reserve).toHaveCount(0);
  expect((await overlay.boundingBox())!.height).toBeCloseTo(idleHeight, 1);
  const draft = (await page.locator('.composer-grid').boundingBox())!;
  const line = (await page.getByTestId('activity-rail-hairline').boundingBox())!;
  expect(line.y).toBeCloseTo(draft.y, 1);
  await screenshot(overlay, { path: test.info().outputPath('working-composer.png'), scale: 'css' });

  // A newly sent bubble starts at the right edge of the activity strip.
  // Shade the working indicator but keep that first line readable.
  const rail = page.locator('[data-activity-rail-row]');
  const row = (await rail.boundingBox())!;
  const chip = (await working.boundingBox())!;
  const [underChip, pastChip, nearEdge] = await composerTransmission(page, rail, [
    chip.x + 2, chip.x + chip.width + 16, row.x + row.width - 12,
  ]);
  expect(underChip).toBeLessThan(0.02);
  expect(pastChip).toBeGreaterThan(0.98);
  expect(nearEdge).toBeGreaterThan(0.98);

  await advance(harness, mock, 'working');
  await expect(reserve).toBeVisible();
  await expect(working).toHaveCount(0);
  const [idle] = await composerTransmission(page, reserve, [chip.x + 2]);
  expect(idle).toBeGreaterThan(0.98);
  expect((await overlay.boundingBox())!.height).toBeCloseTo(idleHeight, 1);
});

test('Settings -> Chat live meter customization, separator hiding, and narrow-desktop strip geometry', async ({
  harness,
  page,
}) => {
  const threadId = await seedRefinementThread(harness);
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeScenario('composer-refinement', [
      emit([claudeUsageResult(120_000, 12_500)]),
    ]),
  });

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: 'Refinement check' }).click();
  await startMock(harness, threadId);
  await harness.send(threadId, 'hello');
  await harness.waitForEvent('provider:turn_completed');

  // Emit both 5h and 7d (plus a scoped weekly limit) so the widest configuration is active.
  const resetsAt = Math.floor(Date.now() / 1000) + 3600;
  await harness.rpc('HarnessEmit', 'provider:usage', {
    action: 'rate_limits',
    threadId: '',
    rateLimits: {
      provider: 'claude',
      limits: [
        { limitId: 'session', limitName: '', usedPercent: 42, windowMins: 300, resetsAt },
        { limitId: 'weekly_all', limitName: '', usedPercent: 68, windowMins: 10080, resetsAt },
        { limitId: 'weekly_sonnet', limitName: 'Sonnet', usedPercent: 25, windowMins: 10080, resetsAt },
      ],
      updatedAt: Date.now(),
    },
  });

  const strip = page.getByTestId('composer-toolbar');
  await expect(strip.getByTestId('composer-rate-limit-5h')).toBeVisible();
  await expect(strip.getByTestId('composer-rate-limit-7d')).toBeVisible();
  await expect(strip.getByTestId('composer-context-meter')).toBeVisible();
  await expect(page.getByTestId('composer-workspace-strip').locator('[data-composer-meter]')).toHaveCount(0);

  await screenshot(page, { path: test.info().outputPath('desktop.png'), scale: 'css' });

  // Switch to the widest telemetry configuration: bars + icons + percent + context icon.
  await page.getByTestId('sidebar-settings-button').click();
  await page.getByRole('tab', { name: 'Chat', exact: true }).click();
  await page.getByTestId('settings-composer-meter-style').selectOption('bars');
  await page.getByTestId('settings-composer-meter-label').selectOption('icon-percent');
  await page.getByRole('switch', { name: 'Toggle Context Meter Icon' }).click();
  await page.keyboard.press('Escape');

  await expect(strip.getByTestId('composer-telemetry')).toHaveAttribute('data-meter-style', 'bars');
  await expect(strip.getByTestId('composer-rate-limit-7d').locator('[data-meter-bar="stacked"]')).toBeVisible();
  await expect(strip.getByTestId('composer-context-meter').locator('[data-meter-icon="brain"]')).toBeVisible();

  // Verify zero horizontal overflow on the bottom strip at a narrow 640px desktop split width.
  await page.setViewportSize({ width: 640, height: 800 });
  await page.getByTestId('sidebar-collapse-toggle').click();
  await expect
    .poll(() => strip.evaluate((el) => el.scrollWidth - el.clientWidth))
    .toBeLessThanOrEqual(1);
  await page.getByTestId('sidebar-collapse-toggle').click();
  await page.setViewportSize({ width: 1280, height: 800 });

  // Hide 7d meter, Output tokens, and Thread cost: separator hides cleanly once UsageChip is gone.
  await expect(strip.getByTestId('composer-telemetry-sep')).toBeVisible();
  await page.getByTestId('sidebar-settings-button').click();
  await page.getByRole('tab', { name: 'Chat', exact: true }).click();
  await page.getByRole('switch', { name: 'Toggle 7-Day Limit Meter' }).click();
  await page.getByRole('switch', { name: 'Toggle Output Tokens' }).click();
  await page.getByRole('switch', { name: 'Toggle Thread Cost' }).click();
  await page.keyboard.press('Escape');
  await expect(strip.getByTestId('composer-rate-limit-7d')).toHaveCount(0);
  await expect(strip.getByTestId('usage-chip-trigger')).toBeHidden();
  await expect(strip.getByTestId('composer-telemetry-sep')).toHaveCount(0);
});

async function openSplit(harness: HarnessApp, page: Page) {
  const titles = ['Reduce Compact Composer Height', 'New Thread'];
  await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'agent-overflow',
      repo: {},
      threads: titles.map((title) => ({
        title, provider: 'claude',
        turns: [{ userText: title, items: [{ kind: 'assistant_text', summary: 'Ready.' }] }],
      })),
    }],
  });
  await page.setViewportSize({ width: 2560, height: 1440 });
  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: titles[0] }).click();
  await page.getByTestId('thread-row').filter({ hasText: titles[1] }).click({ modifiers: ['ControlOrMeta'] });
  await expect(page.getByTestId('chat-header')).toHaveCount(2);
  return titles[0];
}

test('desktop splits give the draft the card width and keep model and effort visible', async ({ harness, page }) => {
  await openSplit(harness, page);
  const cards = page.getByTestId('composer-root');
  await expect(cards).toHaveCount(2);
  for (const width of [2560, 1440, 1120]) {
    await page.setViewportSize({ width, height: 900 });
    for (const card of await cards.all()) {
      const input = card.getByLabel('Message Input');
      await input.fill('');
      const empty = (await input.boundingBox())!;
      await input.fill('Check the retry path.');
      await expect(card.getByTestId('composer-model-menu-trigger').locator('span.truncate')).toBeVisible();
      await expect(card.getByTestId('composer-effort-label')).toBeVisible();
      const send = (await card.getByTestId('composer-send').boundingBox())!;
      const box = (await input.boundingBox())!;
      expect(box.width).toBeGreaterThanOrEqual((await card.boundingBox())!.width - 68);
      expect(empty.height, 'a placeholder must not add rows').toBeCloseTo(box.height, 0);
      expect(box.x + box.width).toBeLessThanOrEqual(send.x);
      expect(box.y + box.height).toBeCloseTo(send.y + send.height, 0);
    }
    await screenshot(page, { path: test.info().outputPath(`split-${width}.png`), scale: 'css' });
  }
});

test('split headers keep the project visible and open branch and worktree pickers directly', async ({ harness, page }) => {
  const title = await openSplit(harness, page);
  const headers = page.getByTestId('chat-header');
  for (const width of [2560, 1560, 1440, 1120]) {
    await page.setViewportSize({ width, height: 900 });
    for (const header of await headers.all()) {
      const project = header.getByTestId('chat-header-project');
      await expect(project).toHaveText('agent-overflow');
      await expect(project.locator('span')).toBeVisible();
      await expect.poll(() => header.evaluate(el => el.scrollWidth <= el.clientWidth + 1 && el.clientHeight < 48)).toBe(true);
    }
    if (width === 1560) {
      const short = headers.filter({ hasText: 'New Thread' });
      await expect(short.getByTestId('env-picker-trigger')).toBeVisible();
      await expect(short.getByTestId('branch-picker-trigger')).toBeVisible();
      await expect.poll(() => headers.filter({ hasText: title }).getByTestId('env-picker-trigger').innerText()).toBe('');
    }
    const host = (await page.getByTestId('pane-host').boundingBox())!;
    await screenshot(page, { path: test.info().outputPath(`headers-${width}.png`), scale: 'css', clip: { ...host, height: 48 } });
  }

  for (const [picker, name] of [['env', 'Workspace'], ['branch', 'Branches']]) {
    const trigger = headers.filter({ hasText: title }).getByTestId(`${picker}-picker-trigger`);
    await trigger.click();
    const menu = page.getByRole('menu', { name });
    await expect(menu).toBeVisible();
    const button = (await trigger.boundingBox())!;
    const box = (await menu.boundingBox())!;
    expect(box.y).toBeGreaterThanOrEqual(button.y + button.height - 1);
    expect(box.y).toBeLessThan(button.y + button.height + 16);
    expect(box.x).toBeLessThan(button.x + button.width);
    expect(box.x + box.width).toBeGreaterThan(button.x);
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();
  }
});

test('desktop composer rail and toolbar gaps wheel-scroll the timeline while keeping queue tooltips and controls live', async ({
  harness,
  page,
}) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'desktop-passthrough',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] },
        threads: [
          {
            title: 'Desktop scroll behind composer',
            provider: 'claude',
            turns: Array.from({ length: 24 }, (_, i) => ({
              userText: `Desktop question ${i + 1}`,
              items: [{ kind: 'assistant_text', summary: `Desktop answer paragraph ${i + 1} with enough content to scroll cleanly.` }],
            })),
          },
        ],
      },
    ],
  });
  const threadId = seed.projects[0].threadIds[0];
  await harness.rpc('HarnessSetScenario', {
    scenario: {
      ...(claudeScenario('desktop-passthrough', [
        emit([
          toolUseLine('msg-todo', 'todo', 'TodoWrite', {
            todos: [{ content: 'Check desktop scroll', activeForm: 'Checking desktop scroll', status: 'in_progress' }],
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
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const mock = await startMock(harness, threadId);
  await harness.send(threadId, 'Start desktop turn');
  await waitForGate(harness, 'hold');

  const input = page.getByLabel('Message Input');
  await input.fill('Queued desktop follow-up');
  await input.press('Enter');

  const queuePreview = page.getByTestId('send-queue-preview');
  const working = page.getByTestId('activity-rail-working');
  const todos = page.getByTestId('activity-rail-todos-toggle');
  const attach = page.getByTestId('composer-attach');
  const telemetry = page.getByTestId('composer-telemetry');
  const scroller = page.getByTestId('message-timeline-scroll');
  await expect(queuePreview).toBeVisible();
  await expect(working).toBeVisible();
  await expect(todos).toBeVisible();
  await expect.poll(() => scroller.evaluate(el => el.scrollTop)).toBeGreaterThan(200);

  const hitAt = (x: number, y: number) => page.evaluate(({ x, y }) => {
    const el = document.elementFromPoint(x, y);
    const scrollerEl = document.querySelector('[data-testid="message-timeline-scroll"]');
    const overlayEl = document.querySelector('[data-composer-overlay]');
    return {
      inScroller: Boolean(el && scrollerEl?.contains(el)),
      inOverlay: Boolean(el && overlayEl?.contains(el)),
      testId: el?.closest<HTMLElement>('[data-testid]')?.getAttribute('data-testid') ?? null,
    };
  }, { x, y });

  const workingBox = (await working.boundingBox())!;
  const todosBox = (await todos.boundingBox())!;
  const queueBox = (await queuePreview.boundingBox())!;
  const attachBox = (await attach.boundingBox())!;
  const telemetryBox = (await telemetry.boundingBox())!;
  const railGapX = (workingBox.x + workingBox.width + todosBox.x) / 2;
  const railGapY = workingBox.y + workingBox.height / 2;
  const toolbarGapX = (attachBox.x + attachBox.width + telemetryBox.x) / 2;
  const toolbarGapY = attachBox.y + attachBox.height / 2;

  // Transparent rail gap, passive working chip, and toolbar gap hit the scroller.
  for (const [label, x, y] of [
    ['desktop activity rail gap', railGapX, railGapY],
    ['desktop passive working chip', workingBox.x + workingBox.width / 2, railGapY],
    ['desktop toolbar gap', toolbarGapX, toolbarGapY],
  ] as const) {
    const hit = await hitAt(x, y);
    expect(hit.inScroller, `${label} should hit timeline scroller (got ${JSON.stringify(hit)})`).toBe(true);
    expect(hit.inOverlay, `${label} should not hit composer overlay`).toBe(false);
  }

  // SendQueuePreview stays hit-testable on desktop so its delivery-state title tooltip works.
  const queueHit = await hitAt(queueBox.x + queueBox.width / 2, queueBox.y + queueBox.height / 2);
  expect(queueHit.inOverlay, `desktop queue preview should stay hit-testable (got ${JSON.stringify(queueHit)})`).toBe(true);
  expect(queueHit.inScroller).toBe(false);

  // Real wheel scrolling over the transparent activity rail gap and toolbar gap scrolls the timeline.
  const beforeRailWheel = await scroller.evaluate(el => el.scrollTop);
  await page.mouse.move(railGapX, railGapY);
  await page.mouse.wheel(0, -240);
  await expect.poll(() => scroller.evaluate(el => el.scrollTop)).toBeLessThan(beforeRailWheel - 40);

  const beforeToolbarWheel = await scroller.evaluate(el => el.scrollTop);
  await page.mouse.move(toolbarGapX, toolbarGapY);
  await page.mouse.wheel(0, -240);
  await expect.poll(() => scroller.evaluate(el => el.scrollTop)).toBeLessThan(beforeToolbarWheel - 40);

  // Structural guard on desktop: every enabled visible interactive control under the overlay stays clickable.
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
  expect(deadControls).toEqual([]);

  await advance(harness, mock, 'hold');
});

test('desktop jump-to-bottom pill hugs the composer card when clear and lifts when crowded or expanded', async ({
  harness,
  page,
}) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'desktop-jump-placement',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] },
        threads: [
          {
            title: 'Desktop jump placement',
            provider: 'claude',
            turns: Array.from({ length: 24 }, (_, i) => ({
              userText: `Desktop turn ${i + 1}`,
              items: [{ kind: 'assistant_text', summary: `Desktop paragraph ${i + 1} with plenty of prose to require scrolling.` }],
            })),
          },
        ],
      },
    ],
  });
  const threadId = seed.projects[0].threadIds[0];
  await harness.rpc('HarnessSetScenario', {
    scenario: claudeScenario('desktop-jump-placement', [
      emit([
        toolUseLine('msg-todo', 'todo', 'TodoWrite', {
          todos: [{ content: 'Verify desktop jump clearance across widths', activeForm: 'Verifying desktop jump clearance across widths', status: 'in_progress' }],
        }),
        toolResultLine('todo', 'Todos updated'),
      ]),
      { waitSignal: { name: 'finish' } },
      emit([RESULT_LINE]),
    ]),
  });
  await page.setViewportSize({ width: 1280, height: 820 });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const scroller = page.getByTestId('message-timeline-scroll');
  const grid = page.locator('.composer-grid');
  const jump = page.getByTestId('scroll-to-bottom');
  await expect.poll(() => scroller.evaluate(el => el.scrollTop)).toBeGreaterThan(200);

  // Detach from bottom with a real wheel gesture while idle: centered pill sits ~8px above composer card (ignoring 31px empty reserve).
  const scrollerBox = (await scroller.boundingBox())!;
  await page.mouse.move(scrollerBox.x + scrollerBox.width / 2, scrollerBox.y + scrollerBox.height / 2);
  await page.mouse.wheel(0, -320);
  await expect(jump).toBeVisible();
  await expect(jump).toHaveText(/Jump to bottom/);
  const idleJump = (await jump.boundingBox())!;
  const idleGrid = (await grid.boundingBox())!;
  expect(idleJump.x + idleJump.width / 2).toBeCloseTo(idleGrid.x + idleGrid.width / 2, -1);
  expect(idleGrid.y - (idleJump.y + idleJump.height)).toBeGreaterThanOrEqual(6);
  expect(idleGrid.y - (idleJump.y + idleJump.height)).toBeLessThanOrEqual(12);

  // Keyboard focus must paint a visible focus ring on the button (the halo
  // lives on the wrapper so it cannot shadow Tailwind's focus-visible ring).
  const unfocusedShadow = await jump.evaluate(el => getComputedStyle(el).boxShadow);
  await page.keyboard.press('Tab');
  await jump.focus();
  const focusedState = await jump.evaluate(el => ({
    focusVisible: el.matches(':focus-visible'),
    boxShadow: getComputedStyle(el).boxShadow,
  }));
  expect(focusedState.focusVisible).toBe(true);
  expect(focusedState.boxShadow).not.toBe('none');
  expect(focusedState.boxShadow).not.toBe(unfocusedShadow);

  // Start turn with Working + Todos on a wide desktop viewport: wait two
  // frames after the rail settles and confirm the pill stayed snug in the clear center.
  const mock = await startMock(harness, threadId);
  await harness.send(threadId, 'Start turn');
  await waitForGate(harness, 'finish');
  const working = page.getByTestId('activity-rail-working');
  const todos = page.getByTestId('activity-rail-todos-toggle');
  await expect(working).toBeVisible();
  await expect(todos).toBeVisible();
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  const wideJump = (await jump.boundingBox())!;
  const wideGrid = (await grid.boundingBox())!;
  const wideWorking = (await working.boundingBox())!;
  const wideTodos = (await todos.boundingBox())!;
  expect(wideGrid.y - (wideJump.y + wideJump.height)).toBeGreaterThanOrEqual(6);
  expect(wideGrid.y - (wideJump.y + wideJump.height)).toBeLessThanOrEqual(12);
  expect(wideWorking.x + wideWorking.width).toBeLessThan(wideJump.x);
  expect(wideTodos.x).toBeGreaterThan(wideJump.x + wideJump.width);

  // Narrow desktop pane so rail chips deterministically crowd the center: pill lifts above the rail row.
  await page.setViewportSize({ width: 640, height: 820 });
  const railRow = page.locator('[data-activity-rail-row]');
  await expect.poll(async () => {
    const jb = (await jump.boundingBox())!;
    const rb = (await railRow.boundingBox())!;
    return rb.y - (jb.y + jb.height);
  }).toBeGreaterThanOrEqual(6);
  await page.setViewportSize({ width: 1280, height: 820 });

  // Pin Todos (ActivityRailDetails opens): pill lifts cleanly above the expanded panel.
  await todos.click();
  await page.getByTestId('pin-todos').click();
  const details = page.getByTestId('activity-rail-details');
  await expect(details).toBeVisible();
  await expect.poll(async () => {
    const jb = (await jump.boundingBox())!;
    const db = (await details.boundingBox())!;
    return db.y - (jb.y + jb.height);
  }).toBeGreaterThanOrEqual(6);

  // Clicking the pill scrolls back to the bottom and hides it.
  await jump.click();
  await expect(jump).toBeHidden();
  await advance(harness, mock, 'finish');
});
