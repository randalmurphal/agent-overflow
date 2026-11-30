// Settings > Experimental: experimental features default to off, hide their
// settings pages and surfaces until turned on, and turning issue trackers off
// stops backend access and replaces open Issues and Ticket panes with a notice
// linking back to Experimental settings without losing stored connections.
import { test, expect } from './fixtures.js';
import { assistantsSection } from './sidebar-sections-helpers.js';
import { connectFakeJiraBoard, openIssuesPane } from './tracker-helpers.js';

test('experimental features default to off and issue trackers toggle cleanly in Settings > Experimental', async ({ harness, page }) => {
  test.setTimeout(120_000);
  await page.setViewportSize({ width: 1600, height: 900 });

  // Fresh boot defaults both experimental flags to off.
  const initial = await harness.rpc<{ assistantsEnabled: boolean; issueTrackersEnabled: boolean }>('GetSettings');
  expect(initial.assistantsEnabled).toBe(false);
  expect(initial.issueTrackersEnabled).toBe(false);
  await expect(harness.rpc('TrackerConnections')).rejects.toThrow(/Issue trackers are turned off/);

  await harness.open(page);
  await expect(assistantsSection(page)).toHaveCount(0);
  await expect(page.getByTestId('sidebar-tool-issues')).toHaveCount(0);

  // Settings > Experimental lists both toggles off, with no Issues group or standalone Assistants tab.
  await page.getByTestId('sidebar-settings-button').click();
  const rail = page.getByRole('tablist', { name: 'Settings Sections' });
  await expect(rail.getByRole('tab', { name: 'Assistants', exact: true })).toHaveCount(0);
  await expect(rail.getByRole('tab', { name: 'Connections', exact: true })).toHaveCount(0);
  await rail.getByRole('tab', { name: 'Experimental', exact: true }).click();
  const experimental = page.getByTestId('settings-experimental');
  const assistantsSwitch = experimental.getByRole('switch', { name: 'Toggle assistants' });
  const trackersSwitch = experimental.getByRole('switch', { name: 'Toggle issue trackers' });
  await expect(assistantsSwitch).toHaveAttribute('aria-checked', 'false');
  await expect(trackersSwitch).toHaveAttribute('aria-checked', 'false');

  // Turning Issue trackers on reveals the Issues group in the rail immediately.
  await trackersSwitch.click();
  await expect(trackersSwitch).toHaveAttribute('aria-checked', 'true');
  await expect(rail.getByRole('tab', { name: 'Connections', exact: true })).toBeVisible();
  await expect(rail.getByRole('tab', { name: 'Boards', exact: true })).toBeVisible();
  await page.getByRole('button', { name: 'Close Settings', exact: true }).click();
  await expect(page.getByTestId('settings-overlay')).toHaveCount(0);

  // Seed a fake Jira board, open both the Issues pane and a Ticket pane.
  await connectFakeJiraBoard(harness, 'experimental-trackers');
  const issues = await openIssuesPane(page, false);
  const firstCard = issues.locator('[data-testid="issues-card"][data-issue="10101"]');
  await expect(firstCard).toBeVisible({ timeout: 30_000 });
  await firstCard.getByTestId('issues-card-open').click({ modifiers: ['ControlOrMeta'] });
  const ticketPane = page.getByTestId('ticket-pane');
  await expect(ticketPane.getByTestId('ticket-title')).toHaveText('First story', { timeout: 30_000 });

  // Turning Issue trackers off hides the sidebar tool and swaps both open panes to disabled notices.
  await harness.rpc('UpdateSettings', { issueTrackersEnabled: false });
  await expect(page.getByTestId('sidebar-tool-issues')).toHaveCount(0);
  await expect(page.getByTestId('tool-pane-disabled')).toContainText('Issue trackers are turned off in Settings > Experimental.');
  await expect(ticketPane.getByTestId('ticket-pane-disabled')).toContainText('Issue trackers are turned off in Settings > Experimental.');
  await expect(harness.rpc('TrackerConnections')).rejects.toThrow(/Issue trackers are turned off/);

  // Clicking "Open Experimental settings" jumps straight to Settings > Experimental.
  await page.getByTestId('tool-pane-disabled').getByRole('button', { name: 'Open Experimental settings', exact: true }).click();
  await expect(page.getByTestId('settings-experimental')).toBeVisible();
  await expect(rail.getByRole('tab', { name: 'Connections', exact: true })).toHaveCount(0);
  await expect(trackersSwitch).toHaveAttribute('aria-checked', 'false');

  // Re-enabling restores stored connections and both open panes without data loss.
  await trackersSwitch.click();
  await expect(trackersSwitch).toHaveAttribute('aria-checked', 'true');
  await expect(rail.getByRole('tab', { name: 'Connections', exact: true })).toBeVisible();
  await page.getByRole('button', { name: 'Close Settings', exact: true }).click();
  await expect(page.getByTestId('sidebar-tool-issues')).toBeVisible();
  await expect(firstCard).toBeVisible({ timeout: 30_000 });
  await expect(ticketPane.getByTestId('ticket-title')).toHaveText('First story', { timeout: 30_000 });
});
