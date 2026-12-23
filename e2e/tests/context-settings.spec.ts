// A provider threshold survives a reload. The meter changes just this thread
// and resetting the thread exposes the saved provider choice again.
import { test, expect } from './fixtures.js';
import { seedAgentThread } from './agent-visibility-helpers.js';

test('context choices inherit, override and reset across settings and the meter', async ({ harness, page }) => {
  const id = await seedAgentThread(harness, 'context-settings', 'Context test');
  await harness.open(page);
  await page.getByTestId('sidebar-settings-button').click();
  await page.getByRole('tablist', { name: 'Settings Sections' })
    .getByRole('tab', { name: 'Claude Code', exact: true }).click();
  const provider = page.getByTestId('settings-context-claude');
  await provider.getByLabel('Auto-compact', { exact: true }).selectOption('percent');
  const percent = provider.getByLabel('Auto-compact percentage');
  await percent.fill('37');
  await percent.press('Enter');

  type ContextView = { rows: { preference: { compact?: string; value?: number }; effective: { percent: number } }[] };
  const read = async () => (await harness.rpc<ContextView>('GetThreadContext', id)).rows[0];
  await expect.poll(async () => (await read()).effective.percent).toBe(37);
  await page.keyboard.press('Escape');
  await page.reload();
  await page.getByTestId('thread-row').click();
  const trigger = page.getByTestId('composer-context-meter').getByRole('button');
  await trigger.focus();
  const dialog = page.getByRole('dialog', { name: 'Context window' });
  const edit = dialog.getByRole('button', { name: 'Edit for this thread' });
  await edit.focus();
  await edit.press('Enter');
  await expect(dialog.getByText('Provider setting', { exact: true })).toBeVisible();
  await dialog.getByLabel('Auto-compact', { exact: true }).selectOption('percent');
  const local = dialog.getByLabel('Auto-compact percentage');
  await local.fill('48');
  await local.press('Enter');
  await expect.poll(async () => (await read()).preference).toEqual({ compact: 'percent', value: 48 });
  await dialog.getByRole('button', { name: 'Reset to defaults' }).click();
  await expect.poll(read).toMatchObject({ preference: {}, effective: { percent: 37 } });
  expect((await read()).preference.compact).toBeUndefined();
});
