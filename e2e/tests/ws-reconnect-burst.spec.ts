// A paired browser connected to a host with multiple projects/threads must
// survive a real host restart and rapid post-reconnect activity while keeping
// wire-in-flight RPCs below the Go server's 64-RPC per-connection cap
// (DefaultMaxConcurrentRPCs), with zero client_overloaded errors.
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { type WebSocketRoute } from '@playwright/test';
import { expect, test } from './base-test.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { RESULT_LINE, claudeScenario, emit, seedAgentThread, startMock, textLines } from './agent-visibility-helpers.js';
import { confirmOnHost, instrument, PAIRED_APP_MOUNT_MS, redeemOnScreen, type PairingInvite } from './offhost-helpers.js';

const CLIENT_WIRE_RPC_CAP = 48;

test('host restart recovery keeps wire-in-flight RPCs under the client pacing cap with zero client_overloaded errors', async ({ page }) => {
  test.setTimeout(120_000);
  const root = await mkdtemp(join(tmpdir(), 'ao-ws-reconnect-burst-'));
  const dataDir = join(root, 'host');
  let harness: HarnessApp | undefined;

  let inFlightIds = new Set<string>();
  let peakInFlight = 0;
  let totalRpcFrames = 0;
  let totalRpcResponses = 0;
  let overloadedErrors = 0;
  const sockets: WebSocketRoute[] = [];

  await page.routeWebSocket('**/ws*', (socket) => {
    inFlightIds = new Set<string>();
    const server = socket.connectToServer();
    sockets.push(socket);
    socket.onMessage((message) => {
      try {
        const frame = JSON.parse(String(message));
        if (frame.type === 'rpc' && typeof frame.id === 'string') {
          totalRpcFrames += 1;
          inFlightIds.add(frame.id);
          if (inFlightIds.size > peakInFlight) peakInFlight = inFlightIds.size;
        }
      } catch {
        // Non-JSON frames are forwarded untouched.
      }
      server.send(message);
    });
    server.onMessage((message) => {
      try {
        const frame = JSON.parse(String(message));
        if (frame.type === 'rpc' && typeof frame.id === 'string') {
          totalRpcResponses += 1;
          inFlightIds.delete(frame.id);
          if (frame.error?.code === 'client_overloaded') {
            overloadedErrors += 1;
          }
        }
      } catch {
        // Non-JSON frames are forwarded untouched.
      }
      socket.send(message);
    });
  });

  const surfaced = await instrument(page);
  const pageErrors: string[] = [];
  page.on('pageerror', (err) => pageErrors.push(err.message));

  try {
    harness = await launchHarness({ dataDir });
    const initialPort = harness.bootstrap.port;
    const projects = [1, 2, 3].map((p) => ({
      name: `burst-project-${p}`,
      repo: {},
      threads: [1, 2, 3, 4].map((t) => ({
        title: `Burst ${p}-${t}`,
        turns: [{ userText: `prompt ${p}-${t}`, items: [{ kind: 'assistant_text', summary: `Answer ${p}-${t}` }] }],
      })),
    }));
    await harness.rpc('HarnessSeed', { projects });
    const activeThread = await seedAgentThread(harness, 'burst-live', 'Live recovery thread');

    const invite = await harness.rpc<PairingInvite>('MintDevicePairing', 'browser', 'full');
    const code = await redeemOnScreen(page, invite, 'Burst recovery browser');
    await confirmOnHost(harness, code);

    await expect(page.getByTestId('thread-row')).toHaveCount(13, { timeout: PAIRED_APP_MOUNT_MS });
    await page.getByTestId('thread-row').filter({ hasText: 'Live recovery thread' }).click();
    const composer = page.getByLabel('Message Input');
    await expect(composer).toBeEnabled();
    await composer.fill('Draft preserved across host restart');
    await expect.poll(async () => {
      const draft = await harness!.rpc<{ content?: string } | null>('GetDraft', activeThread);
      return draft?.content ?? '';
    }).toBe('Draft preserved across host restart');

    // Restart the real host in place while the browser stays open.
    const socketsBeforeRestart = sockets.length;
    expect(await harness.stop()).toBe(true);
    harness = undefined;

    harness = await launchHarness({ dataDir });
    expect(harness.bootstrap.port).toBe(initialPort);
    // Wake the tab immediately so it redials without waiting a full backoff rung.
    await page.evaluate(() => {
      window.dispatchEvent(new Event('online'));
    });
    await expect.poll(() => sockets.length).toBeGreaterThan(socketsBeforeRestart);
    await expect(composer).toBeEnabled({ timeout: 30_000 });
    await expect(composer).toHaveValue('Draft preserved across host restart');
    await expect(page.getByTestId('transport-status-banner')).toHaveCount(0);

    // Exercise rapid thread switching right after restart recovery.
    for (const label of ['Burst 1-1', 'Burst 2-2', 'Burst 3-4', 'Live recovery thread']) {
      await page.getByTestId('thread-row').filter({ hasText: label }).click();
    }
    await expect(page.getByTestId('chat-header-title')).toHaveText('Live recovery thread');

    // Verify the recovered host still executes a real turn cleanly.
    await harness.rpc('HarnessSetScenario', {
      scenario: claudeScenario('post-restart-turn', [
        emit([...textLines('post-restart-ok', 'Recovered cleanly after host restart.'), RESULT_LINE]),
      ]),
    });
    await startMock(harness, activeThread);
    await composer.fill('Verify post-restart turn');
    await page.getByRole('button', { name: 'Send message', exact: true }).click();
    await expect(page.getByText('Recovered cleanly after host restart.', { exact: true })).toBeVisible();

    expect(totalRpcFrames).toBeGreaterThan(0);
    expect(totalRpcResponses).toBeGreaterThan(0);
    expect(peakInFlight).toBeLessThanOrEqual(CLIENT_WIRE_RPC_CAP);
    expect(overloadedErrors).toBe(0);
    expect(pageErrors).toEqual([]);
    expect(surfaced.errorToasts).toEqual([]);
  } finally {
    await page.close();
    if (harness) await harness.close();
    await rm(root, { recursive: true, force: true });
  }
});
