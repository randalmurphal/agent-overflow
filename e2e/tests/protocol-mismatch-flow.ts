// End-to-end verification of the wire protocol mismatch gate across desktop,
// compact, and mobile-webkit layouts:
//   1. Served page mismatched with its own backend auto-reloads once, stops on
//      the sessionStorage loop guard, and shows the non-dismissible reload banner.
//   2. Paired peer speaking an older protocol (peer-outdated) allows //ao:bridge
//      update RPCs across the socket, blocks non-bridge RPCs locally before
//      writing to the wire, and shows "Update required" on Computers.
//   3. Paired peer speaking a newer protocol (self-outdated) blocks every RPC
//      (including bridge methods) locally and shows "App update required".
import { type Page } from '@playwright/test';
import { expect, test } from './base-test.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { pairOwnDevice } from './headless-pairing-helpers.js';
import { startTogether } from './launch-helpers.js';

// Generated FNV-1a IDs of the //ao:bridge methods (frontend/src/lib/transport/methodRoutes.ts).
const BRIDGE_METHOD_IDS = new Set([
  1636383463, // BeginDeviceStepUp
  3214812657, // BeginPasskeyStepUp
  3773103567, // CancelServiceUpdate
  639991547, // CheckServiceUpdate
  2458746978, // CloseTerminalsForUpdate
  3310838678, // DeviceStepUpStatus
  1264610035, // FinishDeviceStepUp
  1569276637, // FinishPasskeyStepUp
  2230314013, // GetServiceUpdateStatus
  4211718354, // ListServiceReleases
  3093237072, // RequestServiceUpdate
]);
const GET_SERVICE_UPDATE_STATUS_ID = 2230314013;

async function openComputersSettings(page: Page): Promise<void> {
  await page.getByRole('button', { name: 'Settings', exact: true }).click();
  await page.getByRole('tab', { name: 'Computers', exact: true }).click();
}

interface PeerWireLog {
  helloProtocols: number[];
  allRpcs: Array<{ methodId?: number; method?: string }>;
  allSentTypes: string[];
  nonEmptyWatches: unknown[];
}

function observePeerWebSocket(page: Page, peerId: string): PeerWireLog {
  const log: PeerWireLog = { helloProtocols: [], allRpcs: [], allSentTypes: [], nonEmptyWatches: [] };
  page.on('websocket', (ws) => {
    if (!ws.url().includes(`/ws/backend/${peerId}`)) return;
    ws.on('framereceived', (frame) => {
      if (typeof frame.payload !== 'string') return;
      try {
        const parsed = JSON.parse(frame.payload) as { type?: string; protocolVersion?: number };
        if (parsed.type === 'hello' && typeof parsed.protocolVersion === 'number') {
          log.helloProtocols.push(parsed.protocolVersion);
        }
      } catch {
        // Ignore non-JSON frames.
      }
    });
    ws.on('framesent', (frame) => {
      if (typeof frame.payload !== 'string') return;
      try {
        const parsed = JSON.parse(frame.payload) as {
          type?: string;
          methodId?: number;
          method?: string;
          threads?: unknown[];
        };
        if (typeof parsed.type === 'string') {
          log.allSentTypes.push(parsed.type);
        }
        if (parsed.type === 'rpc') {
          log.allRpcs.push({ methodId: parsed.methodId, method: parsed.method });
        }
        if (parsed.type === 'watch' && Array.isArray(parsed.threads) && parsed.threads.length > 0) {
          log.nonEmptyWatches.push(parsed.threads);
        }
      } catch {
        // Ignore non-JSON frames.
      }
    });
  });
  return log;
}

export function protocolMismatchFlow(): void {
  test('served page auto-reloads once on home protocol mismatch and shows non-dismissible reload banner', async ({ page }) => {
    test.setTimeout(90_000);
    let backend: HarnessApp | undefined;
    try {
      backend = await launchHarness({ env: { AO_HARNESS_PROTOCOL_VERSION: '2' } });
      let loadCount = 0;
      page.on('load', () => { loadCount++; });

      await backend.open(page);

      // The first load detects mismatch (peer 2 > page 1), records the
      // sessionStorage loop-guard token, and triggers one automatic reload.
      // After that single reload, the loop guard holds and the non-dismissible
      // reload banner stays visible.
      const banner = page.getByTestId('protocol-mismatch-banner');
      await expect(banner).toBeVisible();
      await expect(banner).toContainText('Reload');
      const action = page.getByTestId('protocol-mismatch-action');
      await expect(action).toHaveAttribute('data-action', 'reload');
      await expect(action).toHaveText('Reload now');
      await expect(page.getByTestId('transport-status-dismiss')).toHaveCount(0);

      await expect.poll(() => loadCount).toBe(2);
      const token = await page.evaluate(() => window.sessionStorage.getItem('ao:protocol-mismatch-reload'));
      expect(token).toContain(':2');
      // Confirm the loop guard did not trigger a third load.
      expect(loadCount).toBe(2);
    } finally {
      await backend?.close();
    }
  });

  test('paired peer-outdated allows //ao:bridge RPCs, blocks non-bridge RPCs locally, and labels Update required', async ({ page }) => {
    test.setTimeout(120_000);
    let home: HarnessApp | undefined;
    let peer: HarnessApp | undefined;
    try {
      // Home + its SPA agree on protocol 2; paired peer runs protocol 1 (peer-outdated).
      [home, peer] = await startTogether(
        launchHarness({
          env: {
            AO_HARNESS_PROTOCOL_VERSION: '2',
            AO_HARNESS_PAGE_PROTOCOL_VERSION: '2',
          },
        }),
        launchHarness(),
      );
      const peerId = await pairOwnDevice(home, peer, 'Legacy Peer');
      const wire = observePeerWebSocket(page, peerId);

      await home.open(page);

      // Wait for the peer's hello (protocol 1) and the bridge status probe.
      await expect.poll(() => wire.helloProtocols.includes(1)).toBe(true);
      await expect.poll(() =>
        wire.allRpcs.some((r) => r.methodId === GET_SERVICE_UPDATE_STATUS_ID || r.method === 'GetServiceUpdateStatus'),
      ).toBe(true);

      // Every RPC sent to the outdated peer from frame 0 onward must be in //ao:bridge,
      // and no presence or non-empty watch frames may ever leave the socket.
      const disallowed = wire.allRpcs.filter((r) =>
        !(typeof r.methodId === 'number' && BRIDGE_METHOD_IDS.has(r.methodId))
        && r.method !== 'GetServiceUpdateStatus',
      );
      expect(disallowed).toEqual([]);
      expect(wire.nonEmptyWatches).toEqual([]);
      expect(wire.allSentTypes).not.toContain('presence');

      // Settings → Computers shows "Update required" for the outdated peer.
      await openComputersSettings(page);
      const row = page.getByTestId('attached-system').filter({ hasText: 'Legacy Peer' });
      await expect(row).toBeVisible();
      await expect(row.getByTestId('computer-row-status')).toContainText('Update required');
    } finally {
      await Promise.allSettled([home?.close(), peer?.close()]);
    }
  });

  test('paired self-outdated blocks all RPCs including bridge methods and labels App update required', async ({ page }) => {
    test.setTimeout(120_000);
    let home: HarnessApp | undefined;
    let peer: HarnessApp | undefined;
    try {
      // Home + its SPA run protocol 1; paired peer runs protocol 2 (self-outdated).
      [home, peer] = await startTogether(
        launchHarness(),
        launchHarness({ env: { AO_HARNESS_PROTOCOL_VERSION: '2' } }),
      );
      const peerId = await pairOwnDevice(home, peer, 'Future Peer');
      const wire = observePeerWebSocket(page, peerId);

      await home.open(page);

      // Wait for the peer's hello (protocol 2).
      await expect.poll(() => wire.helloProtocols.includes(2)).toBe(true);

      // Settings → Computers shows "App update required" for the newer peer.
      await openComputersSettings(page);
      const row = page.getByTestId('attached-system').filter({ hasText: 'Future Peer' });
      await expect(row).toBeVisible();
      await expect(row.getByTestId('computer-row-status')).toContainText('App update required');

      // Zero RPCs (not even bridge methods), zero replay, zero presence, and
      // zero non-empty watch frames may ever cross the wire from frame 0 onward.
      expect(wire.allRpcs).toEqual([]);
      expect(wire.nonEmptyWatches).toEqual([]);
      expect(wire.allSentTypes).not.toContain('replay');
      expect(wire.allSentTypes).not.toContain('presence');
    } finally {
      await Promise.allSettled([home?.close(), peer?.close()]);
    }
  });
}
