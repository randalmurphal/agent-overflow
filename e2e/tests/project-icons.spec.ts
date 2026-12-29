// The sidebar, its collapsed rail and the desktop header read the viewing client's project icon.
// Uploaded thumbnails and the header preference survive reload independently.
import type { Locator } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';
import { noisePng, PNG_BYTES } from './attachment-fixture.js';
import { screenshot } from '../src/screenshot.js';

async function boxOf(mark: Locator): Promise<number[]> {
  const box = (await mark.boundingBox())!;
  // Read during a slide, a box can be off by a rounding error.
  return [box.width, box.height].map((size) => Math.round(size * 100) / 100);
}

test('set, replace and remove an icon without changing the project or thread name', async ({ harness, page }) => {
  await harness.rpc('HarnessSeed', { projects: [{ name: 'agent-overflow', repo: {}, threads: [{
    title: 'Review layout', provider: 'claude', runtimeMode: 'full-access',
    turns: [{ userText: 'hello', items: [{ kind: 'assistant_text', summary: 'Ready.' }] }],
  }] }] });
  await harness.open(page);
  const thread = page.getByTestId('thread-row').filter({ hasText: 'Review layout' });
  await thread.click();
  const project = page.getByTestId('project-item-label');
  const crumb = page.getByTestId('chat-header-project');
  const dialog = page.getByRole('dialog', { name: 'Project Icon' });
  async function edit() {
    await project.click({ button: 'right' });
    await page.getByRole('menuitem', { name: 'Project Icon…' }).click();
    await expect(dialog).toBeVisible();
  }
  const save = dialog.getByRole('button', { name: 'Save' });
  const standard = dialog.getByRole('button', { name: 'Default', exact: true });
  await edit();
  await expect(standard).toHaveAttribute('aria-pressed', 'true');
  await expect(standard).toHaveText(/^AO\s*Default$/);
  await expect(save).toBeDisabled();
  await dialog.getByRole('button', { name: 'Agent Overflow' }).click();
  await screenshot(page, { path: test.info().outputPath('project-icon.png'), scale: 'css' });
  await save.click();
  const sidebarIcon = page.getByTestId('project-item').locator('img[src="/favicon.svg"]');
  await expect(sidebarIcon).toBeVisible();
  await expect(project).toHaveText('agent-overflow');
  await expect(crumb).toHaveText('agent-overflow');
  await page.getByTestId('sidebar-settings-button').click();
  await page.getByRole('tab', { name: 'Chat', exact: true }).click();
  await page.getByRole('radio', { name: 'Icon', exact: true }).click();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('button', { name: 'Close Settings', exact: true })).toBeHidden();
  await expect(crumb).toHaveAccessibleName('agent-overflow');
  await expect(crumb).toHaveText('');
  await expect.poll(() => crumb.locator('img').evaluate((img: HTMLImageElement) => img.naturalWidth)).toBeGreaterThan(0);
  await screenshot(page, { path: test.info().outputPath('project-header.png'), scale: 'css' });

  await edit();
  await dialog.getByRole('button', { name: 'Rocket' }).click();
  await dialog.getByRole('button', { name: 'Green' }).click();
  await save.click();
  await expect(crumb.locator('img')).toHaveCount(0);
  await edit();
  await expect(dialog.getByRole('button', { name: 'Rocket' })).toHaveAttribute('aria-pressed', 'true');
  await expect(dialog.getByRole('button', { name: 'Green' })).toHaveAttribute('aria-pressed', 'true');
  const file = dialog.locator('input[type=file]');
  await file.setInputFiles({ name: 'bad.png', mimeType: 'image/png', buffer: Buffer.from('invalid') });
  await expect(dialog.getByRole('alert')).toBeVisible();
  await expect(save).toBeDisabled();
  await file.setInputFiles({ name: 'logo.png', mimeType: 'image/png', buffer: PNG_BYTES });
  await save.click();
  await expect(crumb.locator('img')).toHaveAttribute('src', /^data:image\/png;base64,/);
  await page.reload();
  await thread.click();
  await expect.poll(() => crumb.locator('img').evaluate((img: HTMLImageElement) => img.naturalWidth)).toBe(64);
  await edit();
  await standard.click();
  await expect(standard).toHaveAttribute('aria-pressed', 'true');
  await screenshot(page, { path: test.info().outputPath('default-icon.png'), scale: 'css' });
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(crumb.locator('img')).toHaveCount(1);
  await edit();
  await standard.click();
  await save.click();
  await expect(crumb).toHaveText('agent-overflow');
  await expect(page.getByTestId('project-item').locator('img')).toHaveCount(0);
  const monogram = page.getByTestId('project-item').getByTestId('project-monogram');
  await expect(monogram).toHaveText('AO');
  expect(await boxOf(monogram)).toEqual([16, 16]);

  // The tinted folder is one of the symbols, and the collapsed rail shows the
  // same choice at the size of its tile.
  await edit();
  await dialog.getByRole('button', { name: 'Folder', exact: true }).click();
  await save.click();
  await expect(monogram).toHaveCount(0);
  await page.getByTestId('sidebar-collapse-toggle').click();
  const tile = page.getByTestId('sidebar-rail-project');
  await expect(tile).toHaveAccessibleName(/^agent-overflow/);
  await expect(tile.getByTestId('project-monogram')).toHaveCount(0);
  await tile.click({ button: 'right' });
  await page.getByRole('menuitem', { name: 'Project Icon…' }).click();
  await standard.click();
  await save.click();
  await expect(tile.getByTestId('project-monogram')).toHaveText('AO');
  expect(await boxOf(tile.getByTestId('project-monogram'))).toEqual([32, 32]);
});

test('a 48px icon saved before still shows, and a detailed 64px one is saved', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', { projects: [{ name: 'agent-overflow', repo: {} }] });
  await harness.open(page);
  const project = page.getByTestId('project-item');
  const dialog = page.getByRole('dialog', { name: 'Project Icon' });
  const pick = async (png: Buffer) => {
    await page.getByTestId('project-item-label').click({ button: 'right' });
    await page.getByRole('menuitem', { name: 'Project Icon…' }).click();
    await dialog.locator('input[type=file]').setInputFiles({ name: 'logo.png', mimeType: 'image/png', buffer: png });
    await dialog.getByRole('button', { name: 'Save' }).click();
    await expect(dialog).toHaveCount(0);
  };
  const mark = project.locator('img');
  const width = () => mark.evaluate((img: HTMLImageElement) => img.naturalWidth);

  // Noise does not compress: past the 16 KiB the store held at 48px.
  await pick(noisePng(64, 64));
  await expect(mark).toHaveCount(1);
  const saved = (await mark.getAttribute('src'))!;
  expect(saved.length).toBeGreaterThan(16 * 1024);
  await page.reload();
  await expect(mark).toHaveAttribute('src', saved);
  await expect.poll(width).toBe(64);

  // What an earlier version stored, in this browser's own record.
  const old = `data:image/png;base64,${noisePng(48, 48).toString('base64')}`;
  await page.evaluate(([from, to]) => {
    const key = 'agent-overflow:frontend:projectIcons';
    localStorage.setItem(key, localStorage.getItem(key)!.replace(from, to));
  }, [saved, old]);
  await page.reload();
  await expect(mark).toHaveAttribute('src', old);
  await expect.poll(width).toBe(48);
  await page.getByTestId('sidebar-collapse-toggle').click();
  const tile = page.locator(`[data-testid="sidebar-rail-project"][data-project-id="${seed.projects[0].projectId}"]`);
  await expect(tile.locator('img')).toHaveAttribute('src', old);
  expect(await boxOf(tile.locator('img'))).toEqual([32, 32]);
});
