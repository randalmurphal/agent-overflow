// A paired computer's provider accounts stay on its Settings page, with no
// "Failed to load provider accounts." toast, while that computer stops
// gracefully, crashes, comes back, changes its listener and sits behind a
// socket that carries nothing (a laptop that slept). Each listing goes
// through the desktop's carried route (/ws/backend/<id>); the page's own
// backend stays up. Every failure these produce is the connection's own
// (DisconnectedError), which the transport banner reports.
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { type Page } from '@playwright/test';
import { expect, test } from './base-test.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { connectedAfterConfirm, headlessPairing } from './headless-pairing-helpers.js';
import { startTogether } from './launch-helpers.js';
import { instrument } from './offhost-helpers.js';

// ListProviderAccounts' generated method id (frontend/bindings/agent-overflow/app.ts).
const LIST_ACCOUNTS = 981125684;
const ACCOUNTS_TOAST = 'Failed to load provider accounts.';

async function settingsTab(page: Page, name: string): Promise<void> {
  if (!(await page.getByTestId('settings-overlay').isVisible())) {
    await page.getByRole('button', { name: 'Settings', exact: true }).click();
  }
  await page.getByRole('tab', { name, exact: true }).click();
}

test('a paired computer restarting or going quiet does not report its account listing as failed', async ({ page }) => {
  test.setTimeout(240_000);
  page.setDefaultTimeout(20_000);
  const root = await mkdtemp(join(tmpdir(), 'ao-accounts-restart-'));
  const remoteData = join(root, 'remote');
  let home: HarnessApp | undefined;
  let remote: HarnessApp | undefined;
  const surfaced = await instrument(page);
  const pageErrors: string[] = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));

  // Every listing sent over the carried route, and how it was answered.
  const sent = new Set<string>();
  const answered: Array<{ error?: unknown }> = [];
  // The socket that stops carrying frames; null while every socket works.
  let quiet: object | null = null;
  let current: object | null = null;
  let connections = 0;
  await page.routeWebSocket(/\/ws\/backend\//, (socket) => {
    const server = socket.connectToServer();
    current = socket;
    connections += 1;
    socket.onMessage((message) => {
      if (quiet === socket) return;
      try {
        const frame = JSON.parse(String(message));
        if (frame.type === 'rpc' && frame.methodId === LIST_ACCOUNTS) sent.add(frame.id);
      } catch { /* a non-JSON frame is forwarded as it is */ }
      server.send(message);
    });
    server.onMessage((message) => {
      if (quiet === socket) return;
      try {
        const frame = JSON.parse(String(message));
        if (typeof frame.id === 'string' && sent.delete(frame.id)) answered.push({ error: frame.error });
      } catch { /* a non-JSON frame is forwarded as it is */ }
      socket.send(message);
    });
  });

  try {
    [home, remote] = await startTogether(launchHarness(), launchHarness({ dataDir: remoteData }));
    await home.open(page);
    await settingsTab(page, 'Connect to a computer');
    const pairing = await headlessPairing(remote);
    try {
      await page.getByRole('textbox', { name: /^(Computer address or pairing link|Pairing link)$/ }).fill(pairing.invite.url);
      await page.getByRole('button', { name: 'Connect', exact: true }).click();
      const verification = page.getByLabel('Verification number');
      await expect(verification).toBeVisible();
      await pairing.confirm((await verification.textContent())!.trim());
      await connectedAfterConfirm({ home, remote }, (wait) => expect(page.getByTestId('attached-system')).toContainText('Connected', wait));
    } finally { pairing.close(); }
    const remoteId = (await home.rpc<Array<{ id: string }>>('ListBackends'))[0].id;

    await settingsTab(page, 'Claude Code');
    await page.getByRole('combobox', { name: 'Computer', exact: true }).selectOption(remoteId);
    const accounts = page.getByTestId('provider-accounts-claude');
    await expect(accounts).toBeVisible();
    await expect.poll(() => answered.length).toBeGreaterThan(0);

    for (const how of ['stop', 'crash'] as const) {
      await test.step(`the computer ${how === 'stop' ? 'stops' : 'crashes'} and comes back`, async () => {
        const before = answered.length;
        expect(await remote![how]()).toBe(true);
        // Opened while it is away: the page's own load meets the outage.
        await settingsTab(page, 'Codex');
        await settingsTab(page, 'Claude Code');
        remote = await launchHarness({ dataDir: remoteData });
        await expect(accounts).toBeVisible();
        await expect.poll(() => answered.length, { timeout: 60_000 }).toBeGreaterThan(before);
        await remote.rpc('SetNetworkSettings', { bindAll: true });
        await remote.rpc('SetNetworkSettings', { bindAll: false });
      });
    }

    await test.step('the carried socket goes quiet until the page gives it up', async () => {
      const before = answered.length;
      const dialed = connections;
      quiet = current;
      await settingsTab(page, 'Codex');
      await settingsTab(page, 'Claude Code');
      // The page closes a socket that carries nothing and dials again; the
      // new socket's listing is answered.
      await expect.poll(() => connections, { timeout: 90_000 }).toBeGreaterThan(dialed);
      await expect.poll(() => answered.length, { timeout: 60_000 }).toBeGreaterThan(before);
    });

    await expect(accounts).toBeVisible();
    expect(answered.filter((answer) => answer.error !== undefined)).toEqual([]);
    expect(surfaced.errorToasts).not.toContain(ACCOUNTS_TOAST);
    expect(pageErrors).toEqual([]);
  } finally {
    try { await page.close(); await remote?.close(); await home?.close(); }
    finally { await rm(root, { recursive: true, force: true }); }
  }
});
