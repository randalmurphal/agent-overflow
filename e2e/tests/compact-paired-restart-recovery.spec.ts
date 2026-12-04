// Real-browser recovery for a paired mobile browser across a backend restart
// (runs in both Chromium compact / Pixel 7 and mobile-webkit / iPhone 13).
//
// Proves end-to-end against real Go backend restarts, real WebCrypto ECDSA
// P-256 keys in browser IndexedDB, and real ES256 JWS request verification:
//   1. Key-bound browser pairing receives the 30-day sliding refresh window.
//   2. A live tab whose access token expired and whose IndexedDB stops
//      answering (iOS WebKit background suspension) survives a backend
//      restart via its in-memory positive key cache and /auth/token/recover,
//      with no page cookie fallback.
//   3. A fresh tab hitting transient IndexedDB failures on cold load keeps
//      its paired session in localStorage, never flashes unauthorized or
//      pairing-required, and recovers once IndexedDB answers again.
//   4. A vite:preloadError (stale chunk after an update) triggers one clean
//      reload without looping and preserves the paired session.
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import * as path from 'node:path';
import type { Page } from '@playwright/test';
import { expect, test } from './base-test.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import {
  confirmOnHost,
  instrument,
  PAIRED_APP_MOUNT_MS,
  PAIRED_REDIAL_MS,
  redeemOnScreen,
  type PairingInvite,
} from './offhost-helpers.js';

const SESSION_KEY = 'agent-overflow:deviceSession';
const STALE_RELOAD_KEY = 'agent-overflow:staleBundleReload';
const TWENTY_FIVE_DAYS_MS = 25 * 24 * 60 * 60 * 1000;

interface StoredSession {
  sessionId: string;
  credential: string;
  refreshSecret?: string;
  expiresAtMs?: number;
  refreshExpiresAtMs?: number;
  proofKind?: string;
}

async function readSession(page: Page): Promise<StoredSession | null> {
  return page.evaluate((key) => {
    const raw = localStorage.getItem(key);
    return raw ? (JSON.parse(raw) as StoredSession) : null;
  }, SESSION_KEY);
}

test('paired mobile browser survives backend restart, transient IDB failures, and stale-bundle preload errors', async ({
  context,
  page,
}) => {
  const dataDir = await mkdtemp(path.join(tmpdir(), 'ao-paired-restart-'));
  let host: HarnessApp | undefined;
  let secondPage: Page | undefined;
  try {
    host = await launchHarness({ dataDir });
    const initialPort = host.bootstrap.port;
    await host.rpc('HarnessSeed', {
      projects: [
        {
          name: 'paired-restart',
          repo: {},
          threads: [
            {
              title: 'Survives restart',
              turns: [
                {
                  userText: 'check after restart',
                  items: [{ kind: 'assistant_text', summary: 'Still connected.' }],
                },
              ],
            },
          ],
        },
      ],
    });

    const initialSurfaced = await instrument(page);
    const failedBootstraps: number[] = [];
    page.on('response', (res) => {
      if (new URL(res.url()).pathname === '/bootstrap.json' && res.status() >= 400) {
        failedBootstraps.push(res.status());
      }
    });
    const invite = await host.rpc<PairingInvite>('MintDevicePairing', 'browser', 'full');
    const inviteBeforeHash = new URL(invite.url.split('#')[0]);
    expect(inviteBeforeHash.searchParams.get('t')).toBeNull();
    const origin = inviteBeforeHash.origin;
    const code = await redeemOnScreen(page, invite, 'Mobile browser');
    await confirmOnHost(host, code);

    await expect(page.getByText('Survives restart')).toBeVisible({ timeout: PAIRED_APP_MOUNT_MS });
    await expect(page.getByTestId('transport-status-banner')).toHaveCount(0);
    expect(failedBootstraps, 'ticketless pairing must not fetch /bootstrap.json before pairing').toEqual([]);
    // WebKitGTK logs an unrelated console error for the viewport meta's
    // interactive-widget key; every other console error fails the test.
    expect(
      initialSurfaced.consoleErrors.filter((msg) => !msg.includes('interactive-widget')),
      'ticketless pairing must log no console error',
    ).toEqual([]);

    const paired = await readSession(page);
    expect(paired).not.toBeNull();
    expect(paired!.proofKind).toBe('key');
    expect(paired!.refreshSecret).toBeTruthy();
    expect((paired!.refreshExpiresAtMs ?? 0) - Date.now()).toBeGreaterThan(TWENTY_FIVE_DAYS_MS);
    const initialSessionId = paired!.sessionId;
    const initialRefreshSecret = paired!.refreshSecret!;

    // Drop the one-time page cookie so recovery relies solely on the paired
    // device session + ECDSA P-256 JWS proof.
    await context.clearCookies();

    // Force an immediate /auth/token/recover renewal on reconnect and break
    // indexedDB.open on the live tab to simulate iOS WebKit IDB suspension.
    await page.evaluate((key) => {
      const held = JSON.parse(localStorage.getItem(key)!) as StoredSession;
      held.expiresAtMs = 1;
      localStorage.setItem(key, JSON.stringify(held));
      const idb = window.indexedDB;
      Object.defineProperty(idb, 'open', {
        configurable: true,
        value: () => {
          throw new DOMException('Simulated suspended WebKit IDB', 'InvalidStateError');
        },
      });
    }, SESSION_KEY);

    expect(await host.stop()).toBe(true);
    host = await launchHarness({ dataDir });
    expect(host.bootstrap.port).toBe(initialPort);

    // Wake the live tab via a BFCache pageshow resume so it redials without
    // waiting out a full backoff rung.
    await page.evaluate(() => {
      const ev =
        typeof PageTransitionEvent === 'function'
          ? new PageTransitionEvent('pageshow', { persisted: true })
          : Object.assign(new Event('pageshow'), { persisted: true });
      window.dispatchEvent(ev);
    });

    await expect
      .poll(
        async () => {
          const current = await readSession(page);
          return (
            current !== null &&
            current.sessionId === initialSessionId &&
            current.refreshSecret !== initialRefreshSecret &&
            (current.expiresAtMs ?? 0) > Date.now()
          );
        },
        { timeout: PAIRED_REDIAL_MS, message: 'live tab must renew via in-memory key cache after restart' },
      )
      .toBe(true);

    await expect(page.getByTestId('transport-status-banner')).toHaveCount(0, { timeout: PAIRED_REDIAL_MS });
    await expect(page.getByText('Survives restart')).toBeVisible();

    // Cold load in a second tab with a transient IDB outage (3 thrown opens so
    // the initial attempt plus its immediate retry both fail with
    // DeviceKeyUnavailableError before IDB recovers).
    secondPage = await context.newPage();
    const surfaced = await instrument(secondPage);
    await secondPage.addInitScript(() => {
      if (sessionStorage.getItem('__aoTestIdbOutageDone') === '1') return;
      let remaining = 3;
      let thrown = 0;
      const win = window as unknown as { __aoTestIdbThrown?: number };
      win.__aoTestIdbThrown = 0;
      const originalOpen = IDBFactory.prototype.open;
      IDBFactory.prototype.open = function patchedOpen(...args) {
        if (remaining > 0) {
          remaining -= 1;
          thrown += 1;
          win.__aoTestIdbThrown = thrown;
          if (remaining === 0) {
            sessionStorage.setItem('__aoTestIdbOutageDone', '1');
          }
          throw new DOMException('Simulated transient IDB outage', 'InvalidStateError');
        }
        return originalOpen.apply(this, args);
      };
    });

    await secondPage.goto(origin);
    await expect(secondPage.getByText('Survives restart')).toBeVisible({ timeout: PAIRED_REDIAL_MS });
    await expect(secondPage.getByTestId('transport-status-banner')).toHaveCount(0, { timeout: PAIRED_REDIAL_MS });

    const thrownCount = await secondPage.evaluate(
      () => (window as unknown as { __aoTestIdbThrown?: number }).__aoTestIdbThrown ?? 0,
    );
    expect(thrownCount).toBe(3);

    const afterColdLoad = await readSession(secondPage);
    expect(afterColdLoad?.sessionId).toBe(initialSessionId);
    expect(surfaced.transportStatuses).not.toContain('unauthorized');
    expect(surfaced.transportStatuses).not.toContain('pairing-required');

    // Stale lazy-chunk recovery: fail the real lazy SettingsOverlay chunk with
    // 404 while /index.html fetch probes advertise a newer entry script hash.
    // Vite dispatches its own vite:preloadError, staleBundleReload reloads the
    // page once cleanly, and a second failed lazy load for the same served
    // entry script must not loop-reload.
    let loadCount = 0;
    let indexProbeCount = 0;
    let settings404Count = 0;
    secondPage.on('load', () => {
      loadCount += 1;
    });
    await secondPage.route(/\/assets\/SettingsOverlay-[^/]+\.js$/, async (route) => {
      settings404Count += 1;
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'not found' });
    });
    await secondPage.route(/\/index\.html$/, async (route) => {
      if (route.request().resourceType() !== 'fetch') {
        await route.continue();
        return;
      }
      const upstream = await route.fetch();
      const html = (await upstream.text()).replace(
        /src="\/assets\/index-[^"]+\.js"/,
        'src="/assets/index-updated-e2e.js"',
      );
      indexProbeCount += 1;
      await route.fulfill({
        status: 200,
        contentType: 'text/html; charset=utf-8',
        body: html,
      });
    });

    await Promise.all([
      secondPage.waitForEvent('load'),
      secondPage.getByTestId('sidebar-settings-button').click(),
    ]);

    expect(settings404Count).toBeGreaterThanOrEqual(1);
    expect(indexProbeCount).toBe(1);
    expect(loadCount).toBe(1);
    await expect(secondPage.getByText('Survives restart')).toBeVisible({ timeout: PAIRED_REDIAL_MS });
    await expect(secondPage.getByTestId('transport-status-banner')).toHaveCount(0, { timeout: PAIRED_REDIAL_MS });
    expect((await readSession(secondPage))?.sessionId).toBe(initialSessionId);
    expect(await secondPage.evaluate((key) => sessionStorage.getItem(key), STALE_RELOAD_KEY)).toContain(
      'entry:/assets/index-updated-e2e.js',
    );

    // Second retired-chunk hit against the same advertised entry script probes
    // /index.html, sees the recorded sessionStorage guard, and does not reload.
    await secondPage.getByTestId('sidebar-settings-button').click();
    await expect.poll(() => indexProbeCount, { message: 'second preload error must finish probing /index.html' }).toBe(2);
    // Barrier: another page round-trip after the probe answered confirms no
    // navigation started.
    await expect(secondPage.getByText('Survives restart')).toBeVisible();
    expect(loadCount).toBe(1);

    // Navigating an already-loaded tab on the same origin to a ticketless
    // `#pair=` link fires only `hashchange`; main.ts must reload into
    // PairingScreen cleanly.
    const nextInvite = await host.rpc<PairingInvite>('MintDevicePairing', 'browser', 'full');
    expect(new URL(nextInvite.url.split('#')[0]).searchParams.get('t')).toBeNull();
    await secondPage.goto(nextInvite.url);
    await expect(secondPage.getByRole('heading', { name: 'Pair this device' })).toBeVisible();
  } finally {
    await secondPage?.close();
    await host?.close();
    await rm(dataDir, { recursive: true, force: true });
  }
});
