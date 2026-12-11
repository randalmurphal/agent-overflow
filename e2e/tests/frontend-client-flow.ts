import { test, expect } from './base-test.js';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { headlessPairing } from './headless-pairing-helpers.js';
import { launchFrontendClient, watchControllerSocket } from './frontend-client-helpers.js';
import { screenshot } from '../src/screenshot.js';

const LIST_SSH_CONFIG_HOSTS_METHOD_ID = 3545362942;

export function frontendClientFlow(): void {
  test('a new standalone frontend opens its local settings before any computer is paired', async ({ page }) => {
    test.setTimeout(45_000);
    page.setDefaultTimeout(10_000);
    const root = await mkdtemp(join(tmpdir(), 'ao-empty-frontend-'));
    let frontend: Awaited<ReturnType<typeof launchFrontendClient>> | undefined;
    const errors: string[] = [];
    page.on('pageerror', (error) => errors.push(error.message));
    try {
      frontend = await launchFrontendClient(join(root, 'profiles'), join(root, 'frontend'), '');
      const controller = watchControllerSocket(page, frontend.origin);
      await frontend.open(page);
      await page.getByRole('button', { name: 'Settings', exact: true }).click();
      await page.getByRole('tab', { name: 'Theme', exact: true }).click();
      await page.getByTestId('settings-theme-mode').selectOption('dark');
      await expect(page.getByTestId('settings-theme-mode')).toHaveValue('dark');
      const allSettings = page.getByRole('button', { name: 'All settings', exact: true });
      if (await allSettings.isVisible()) await allSettings.click();
      await page.getByRole('tab', { name: 'Typography', exact: true }).click();
      await page.getByTestId('settings-font-size').selectOption('16');
      await expect(page.getByTestId('settings-font-size')).toHaveValue('16');
      // Wait for SetClientPreferences to persist, then simulate a moved origin
      // (empty localStorage) and verify the controller restores fontSize = 16.
      await expect.poll(async () => {
        const fs = await import('node:fs/promises');
        try {
          const raw = await fs.readFile(join(root, 'frontend', 'client-preferences.json'), 'utf8');
          return JSON.parse(raw).fontSize;
        } catch {
          return undefined;
        }
      }).toBe(16);
      await page.evaluate(() => localStorage.clear());
      await page.reload();
      await page.getByRole('button', { name: 'Settings', exact: true }).click();
      const allSettingsAfterReload = page.getByRole('button', { name: 'All settings', exact: true });
      if (await allSettingsAfterReload.isVisible()) await allSettingsAfterReload.click();
      await page.getByRole('tab', { name: 'Typography', exact: true }).click();
      await expect(page.getByTestId('settings-font-size')).toHaveValue('16');
      if (await allSettingsAfterReload.isVisible()) await allSettingsAfterReload.click();
      await page.getByRole('tab', { name: 'Computers', exact: true }).click();
      await expect(page.getByTestId('attached-system')).toHaveCount(0);
      await expect(page.getByRole('textbox', { name: /^(Computer address or pairing link|Pairing link)$/ })).toBeVisible();
      await expect(page.getByTestId('transport-status-banner')).toHaveCount(0);
      await page.getByRole('button', { name: 'Add computer', exact: true }).click();
      const sshHostsReply = controller.waitForReply('ListSSHConfigHosts', LIST_SSH_CONFIG_HOSTS_METHOD_ID);
      await page.getByRole('button', { name: /Server over SSH/i }).click();
      const sshDialog = page.getByRole('dialog', { name: 'Connect over SSH' });
      await expect(sshDialog).toBeVisible();
      expect(await sshHostsReply).toEqual({ result: [], error: undefined });
      await expect(sshDialog.getByTestId('ssh-config-hosts-error')).toHaveCount(0);
      await sshDialog.getByRole('button', { name: 'Cancel', exact: true }).click();
      await expect(sshDialog).toHaveCount(0);
      expect(controller.methodNotFound).toEqual([]);
      expect(errors).toEqual([]);
    } finally {
      try { await page.close(); await frontend?.close(); }
      finally { await rm(root, { recursive: true, force: true }); }
    }
  });
  for (const sharedRepo of [false, true]) {
    test(`the standalone frontend survives an offline launch computer and can forget it (${sharedRepo ? 'shared' : 'separate'} repository)`, async ({ page }, info) => {
      test.setTimeout(90_000);
      page.setDefaultTimeout(10_000);
      const root = await mkdtemp(join(tmpdir(), 'ao-frontend-client-'));
      let desktop: HarnessApp | undefined;
      let first: HarnessApp | undefined;
      let second: HarnessApp | undefined;
      let frontend: Awaited<ReturnType<typeof launchFrontendClient>> | undefined;
      const errors: string[] = [];
      page.on('pageerror', (error) => errors.push(error.message));
      try {
        // The installation launching the frontend is a third desktop: it pairs
        // with both execution hosts through the production AddBackend path,
        // since a computer refuses to pair with itself.
        desktop = await launchHarness({ dataDir: join(root, 'desktop') });
        first = await launchHarness();
        second = await launchHarness();
        await first.rpc('HarnessSeed', { projects: [{ name: 'First computer project', repo: { commits: [{ files: { 'README.md': 'First project' } }] }, threads: [{ title: 'First computer conversation', turns: [{ userText: 'First host', items: [{ kind: 'assistant_text', summary: 'First host is ready.' }] }] }] }] });
        await second.rpc('HarnessSeed', { projects: [{ name: 'Second computer project', repo: { commits: [{ files: { 'README.md': sharedRepo ? 'First project' : 'Second project' } }] }, threads: [{ title: 'Second computer conversation', turns: [{ userText: 'Second host', items: [{ kind: 'assistant_text', summary: 'Second host is ready.' }] }] }] }] });
        let firstID = '';
        for (const [host, name] of [[first, 'First computer'], [second, 'Second computer']] as const) {
          const pairing = await headlessPairing(host);
          try {
            const result = await desktop.rpc<{ id: string; verificationNumber: string }>('AddBackend', pairing.invite.url);
            await pairing.confirm(result.verificationNumber);
            await desktop.rpc('RenameBackend', result.id, name);
            if (host === first) firstID = result.id;
          } finally { pairing.close(); }
        }
        // As `--connect <computer>` does after the desktop window has closed:
        // the frontend reuses the installation's device profiles by itself.
        const profiles = join(desktop.bootstrap.dataDir, 'device');
        await desktop.close(); desktop = undefined;
        const config = join(root, 'frontend');
        frontend = await launchFrontendClient(profiles, config, firstID);
        const controller = watchControllerSocket(page, frontend.origin);
        await frontend.open(page);
        // A representative can change while the same repository's two
        // memberships hydrate. Let the outgoing sidebar row finish its exit.
        await expect(page.getByTestId('thread-row-title').filter({ hasText: 'First computer conversation' })).toHaveCount(1);
        await expect(page.getByTestId('thread-row-title').filter({ hasText: 'First computer conversation' })).toBeVisible();
        await expect(page.getByTestId('thread-row-title').filter({ hasText: 'Second computer conversation' })).toHaveCount(1);
        await expect(page.getByTestId('thread-row-title').filter({ hasText: 'Second computer conversation' })).toBeVisible();
        await page.getByRole('button', { name: 'Settings', exact: true }).click();
        await page.getByRole('tab', { name: 'Theme', exact: true }).click();
        await page.getByTestId('settings-theme-mode').selectOption('dark');
        await expect(page.getByTestId('settings-theme-mode')).toHaveValue('dark');
        const hostTheme = await first.rpc<{ appearance: { mode: string } }>('GetThemeFiles');
        expect(hostTheme.appearance.mode).toBe('system');
        const port = Number(new URL(frontend.origin).port);
        await page.goto('about:blank');
        await frontend.close(); frontend = undefined;
        await first.close(); first = undefined;
        // Cold-start the frontend while the computer named by --connect is off.
        frontend = await launchFrontendClient(profiles, config, firstID, port);
        await frontend.open(page);
        await expect(page.getByTestId('thread-row-title').filter({ hasText: 'Second computer conversation' })).toBeVisible();
        await page.getByRole('button', { name: 'Settings', exact: true }).click();
        await page.getByRole('tab', { name: 'Theme', exact: true }).click();
        await expect(page.getByTestId('settings-theme-mode')).toHaveValue('dark');
        const allSettings = page.getByRole('button', { name: 'All settings', exact: true });
        if (await allSettings.isVisible()) await allSettings.click();
        await page.getByRole('tab', { name: 'Computers', exact: true }).click();
        const removed = page.getByTestId('attached-system').filter({ hasText: 'First computer' });
        await expect(removed).toBeVisible();
        // Remove is under the expanded row's More options.
        await removed.getByTestId('computer-row-toggle').click();
        await removed.getByText('More options', { exact: true }).click();
        await removed.getByRole('button', { name: 'Remove', exact: true }).click();
        await removed.getByRole('button', { name: 'Confirm remove', exact: true }).click();
        await expect(removed).toHaveCount(0);
        await expect(page.getByTestId('attached-system')).toHaveCount(1);
        await expect(page.getByTestId('attached-system')).toContainText('Second computer');
        await screenshot(page, { path: info.outputPath('computers.png') });
        await page.getByRole('button', { name: 'Close Settings', exact: true }).click();
        const remainingThread = page.getByTestId('thread-row-title').filter({ hasText: 'Second computer conversation' });
        await expect(remainingThread).toHaveCount(1);
        await remainingThread.click();
        await expect(page.getByText('Second host is ready.', { exact: true })).toBeVisible();
        await page.goto('about:blank');
        await frontend.close(); frontend = undefined;
        // An update reopens --frontend, with no invitation or named computer.
        // The original host has been removed; the remaining catalog still boots.
        frontend = await launchFrontendClient(profiles, config, '', port);
        await frontend.open(page);
        await expect(page.getByTestId('thread-row-title').filter({ hasText: 'Second computer conversation' })).toHaveCount(1);
        await page.getByTestId('thread-row-title').filter({ hasText: 'Second computer conversation' }).click();
        await expect(page.getByText('Second host is ready.', { exact: true })).toBeVisible();
        expect(controller.methodNotFound).toEqual([]);
        expect(errors).toEqual([]);
      } finally {
        try { await page.close(); await frontend?.close(); await second?.close(); await first?.close(); await desktop?.close(); }
        finally { await rm(root, { recursive: true, force: true }); }
      }
    });
  }
}
