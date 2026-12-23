// Workspace and usage menus, attachments and command details down to 320px.
import { test, expect } from './fixtures.js';
import {
  claudeScenario, claudeUsageResult, emit, seedAgentThread, startMock, toolResultLine, toolUseLine,
} from './agent-visibility-helpers.js';

test('phone usage popover meters, attachments, workspace and command details remain usable', async ({ harness, page }) => {
  const command = 'printf "%s\\n" "a deliberately long command argument that exceeds a phone header"\ngit status --short';
  const description = 'Print a long argument and check the working tree';
  const threadId = await seedAgentThread(harness, 'a-project-with-a-long-name-for-the-phone-footer', 'Phone polish');
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('phone-polish', [emit([
    toolUseLine('msg-command', 'tool-command', 'Bash', { command, description }),
    toolResultLine('tool-command', 'the complete command output'),
    claudeUsageResult(123456, 45678),
  ])]) });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  await startMock(harness, threadId);
  await harness.send(threadId, 'show command details');
  await harness.waitForEvent('provider:turn_completed');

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

  await expect(page.getByTestId('composer-workspace-strip')).toHaveCount(0);
  await expect(page.getByTestId('activity-rail')).toHaveCount(0);
  const toolbar = page.getByTestId('composer-toolbar');
  await expect(toolbar.getByTestId('composer-context-meter')).toBeVisible();
  const usageTrigger = toolbar.getByTestId('usage-chip-trigger');
  await expect(usageTrigger).toContainText('45.7k');

  for (const width of [412, 360, 320]) {
    await page.setViewportSize({ width, height: 850 });
    const railRow = toolbar;
    await expect.poll(() => railRow.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
    const facts = page.getByTestId('chat-header-facts');
    await expect.poll(() => facts.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
    await facts.tap();
    for (const id of ['chat-header-project', 'chat-header-branch', 'chat-header-worktree', 'composer-context-meter', 'usage-chip-trigger', 'composer-attach']) {
      const box = await page.getByTestId(id).boundingBox();
      expect(box, id).not.toBeNull();
      expect(box!.x, id).toBeGreaterThanOrEqual(0);
      expect(box!.x + box!.width, id).toBeLessThanOrEqual(width);
    }
    await facts.tap();
    await expect(page.getByTestId('workspace-menu')).toBeHidden();
  }

  // Tapping the compact context ring opens its own breakdown popover and closes on second tap.
  const contextRing = toolbar.getByTestId('composer-context-meter').getByRole('button');
  await contextRing.tap();
  const contextTooltip = page.getByRole('dialog', { name: 'Context window' });
  await expect(contextTooltip).toBeVisible();
  await contextRing.tap();
  await expect(contextTooltip).toHaveCount(0);

  // Tapping the compact usage chip opens the unified popover with 5h/7d limits,
  // context window, tokens, and cost, clamped inside even a 320px viewport.
  await page.setViewportSize({ width: 320, height: 850 });
  await usageTrigger.tap();
  const popover = page.getByTestId('usage-chip-popover');
  await expect(popover).toBeVisible();
  await expect(popover.getByTestId('usage-chip-limit-5h')).toContainText('42%');
  await expect(popover.getByTestId('usage-chip-limit-7d')).toContainText('68%');
  await expect(popover.getByTestId('usage-chip-limit-7d')).toContainText('Sonnet');
  await expect(popover.getByTestId('usage-chip-limit-7d')).toContainText('25%');
  await expect(popover.getByTestId('usage-chip-cost')).toContainText('$');
  const popBox = (await popover.boundingBox())!;
  expect(popBox.x).toBeGreaterThanOrEqual(0);
  expect(popBox.x + popBox.width).toBeLessThanOrEqual(320);
  // Tapping again closes cleanly.
  await usageTrigger.tap();
  await expect(popover).toHaveCount(0);

  await page.setViewportSize({ width: 412, height: 850 });
  await page.getByTestId('chat-header-facts').tap();
  await page.getByTestId('chat-header-branch').tap();
  await expect(page.getByRole('menu', { name: 'Branches', exact: true })).toBeVisible();
  await page.getByTestId('chat-header-title').tap();
  await expect(page.getByRole('menu', { name: 'Branches', exact: true })).toHaveCount(0);
  await page.getByTestId('chat-header-facts').tap();
  await page.getByTestId('chat-header-worktree').tap();
  await expect(page.getByRole('menu', { name: 'Workspace', exact: true })).toBeVisible();
  await expect(page.getByRole('menuitem', { name: /New Worktree/i })).toBeVisible();
  await page.getByTestId('chat-header-title').tap();

  const chooser = page.waitForEvent('filechooser');
  await page.getByTestId('composer-attach').tap();
  await (await chooser).setFiles({ name: 'picked-note.txt', mimeType: 'text/plain', buffer: Buffer.from('picked on the phone') });
  await expect(page.getByLabel('Remove picked-note.txt')).toBeVisible();

  const toggle = page.getByTestId('command-output-toggle').first();
  await expect(page.getByTestId('command-output-command').first()).toHaveText(description);
  await expect(page.getByTestId('command-output-command').first()).toHaveAttribute('title', command);
  await toggle.tap();
  const full = page.getByTestId('command-output-full-command').first();
  await expect(full).toHaveText(command);
  await expect(page.getByText('the complete command output', { exact: true })).toBeVisible();
});
