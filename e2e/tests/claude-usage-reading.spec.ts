// A Claude usage reading end to end through the isolated usage endpoint: the
// harness sets an answer for the signed-in account (HarnessSetClaudeUsage),
// the backend reads it through the real probe, and the composer's 7d meter
// shows its percentage on the active thread and when a new draft switches
// from Codex to Claude, without waiting for the usage poll.
//
// Owns its backend: it seeds a native Claude login, which a probe can adopt
// as a saved account, process-wide state no other spec should inherit.

import { expect, test } from './base-test.js';

import { launchHarness, type HarnessApp } from '../src/harness.js';
import { seedAgentThread } from './agent-visibility-helpers.js';
import { seedNativeClaudeLogin } from './provider-account-helpers.js';

const EMAIL = 'usage-reading@agent-overflow.test';

let harness: HarnessApp;

test.beforeAll(async () => {
  harness = await launchHarness();
  await seedNativeClaudeLogin(harness, EMAIL, Date.now() + 5 * 24 * 3600_000);
});

test.afterAll(async () => {
  await harness?.close();
});

test('a usage reading set for the signed-in Claude account drives the composer meter', async ({ page }) => {
  const resetsAt = new Date(Date.now() + 3 * 24 * 3600_000).toISOString();
  const threadId = await seedAgentThread(harness, 'claude-usage-reading', 'Usage reading');
  const { projectId } = await harness.rpc<{ projectId: string }>('GetThread', threadId);
  await harness.rpc('UpdateNewThreadDefaults', { projectId, provider: 'codex', model: 'gpt-5.6-sol' });
  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const weekly = page.getByTestId('composer-rate-limit-7d').getByRole('button');
  await expect(weekly).toHaveAttribute('aria-label', /awaiting first update/);

  const usage = harness.waitForEvent('provider:usage', (event: any) =>
    event.action === 'rate_limits' && event.rateLimits?.provider === 'claude');
  await harness.rpc('HarnessSetClaudeUsage', { email: EMAIL, limits: [
    { kind: 'weekly_all', group: 'weekly', percent: 37, resets_at: resetsAt },
  ] });
  await usage;

  await expect(weekly).toHaveAttribute('aria-label', '7-day limit: 37% used');
  // The answer names no session limit, so no 5h meter is mounted.
  await expect(page.getByTestId('composer-rate-limit-5h')).toHaveCount(0);

  await page.getByTestId('project-item-new-thread').click();
  await expect(page.getByTestId('empty-thread-greeting')).toBeVisible();
  await expect(weekly).toHaveAttribute('aria-label', /awaiting first update/);
  await page.getByTestId('composer-model-menu-trigger').click();
  const menu = page.getByRole('menu', { name: 'Model and Effort' });
  await menu.getByRole('menuitem', { name: 'Claude', exact: true }).hover();
  await page.locator('[data-popover]').getByRole('menuitem').filter({ hasText: 'Opus 5' }).first().click();
  await expect(weekly).toBeVisible();
  await expect(weekly).toHaveAttribute('aria-label', '7-day limit: 37% used');
  await expect(page.getByTestId('empty-thread-greeting')).toBeVisible();
});
