// An offline paired computer's strip in a real browser at a phone's width:
// with Connection details and Retry beside it, the sentence keeps the row's
// width instead of being squeezed into a narrow column beside the buttons.

import { afterEach, expect, it, onTestFinished, vi } from 'vitest';
import { page } from 'vitest/browser';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import '../../../app.css';
import { installMacWindowChrome } from '../../native/macWindowChrome.svelte';
import { airspaceIntersects, airspaceSurfaces } from '../../utils/paneAirspace.svelte';
import ComputerTransportStatus from './ComputerTransportStatus.svelte';
import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import {
  clearBundleNotice,
  noteBundleDownloading,
  noteBundleReady,
} from '../../stores/bundleNotice.svelte';
import { takeRequestedComputerUpdates } from '../../stores/settingsOverlay.svelte';
import { initServiceUpdates, stopServiceUpdates } from '../../stores/serviceUpdate.svelte';
import { closeSettingsOverlay, getSettingsSection } from '../../stores/settingsOverlay.svelte';
import { __setBackendStatusForTest, UNREACHABLE_SETTLE_MS } from '../../stores/transportStatus.svelte';
import { __resetPasskeyOfferForTest, setPasskeysAvailableFromBootstrap } from '../../transport/passkey';
import { REMOTE_BACKEND_UUID, resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';

const WIDTH = 360;

afterEach(() => {
  vi.useRealTimers();
  stopServiceUpdates();
  clearBundleNotice();
  closeSettingsOverlay();
  __resetPasskeyOfferForTest();
  resetStagedBackends();
  vi.unstubAllGlobals();
});

it('keeps an offline computer\'s sentence the width of the strip on a phone', async () => {
  // The strip waits out the settle time on a timer, and only that is faked.
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  await page.viewport(WIDTH, 800);
  stageBackend({ name: 'The GPU workstation in the office' });
  __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000, lastConnectedAt: Date.now() - 3 * 86_400_000 });
  const host = document.createElement('div');
  host.className = 'layout-compact';
  host.style.width = `${WIDTH}px`;
  document.body.append(host);
  const view = render(ComputerTransportStatus, { target: host, props: { backend: 'laptop' } });
  await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
  const banner = view.getByTestId('transport-status-banner');
  const sentence = banner.querySelector('p')!;
  const details = view.getByTestId('transport-status-connection-details');
  const retry = view.getByTestId('transport-status-retry');
  const row = banner.getBoundingClientRect();
  const text = sentence.getBoundingClientRect();
  // The sentence has the row (less its padding); the buttons wrap below it.
  expect(text.width).toBeGreaterThan(row.width * 0.8);
  expect(details.getBoundingClientRect().top).toBeGreaterThanOrEqual(text.bottom);
  expect(retry.getBoundingClientRect().right).toBeLessThanOrEqual(row.right);
  expect(row.right).toBeLessThanOrEqual(WIDTH);
});

it('wires peer-outdated Update action through openComputerUpdates so Settings highlights that card', async () => {
  initServiceUpdates();
  setPasskeysAvailableFromBootstrap(true, 'laptop');
  stageBackend({
    id: 'laptop',
    backendId: REMOTE_BACKEND_UUID,
    name: 'Laptop',
    hello: {
      protocolVersion: PROTOCOL_VERSION - 1,
      capabilities: [],
      backendId: REMOTE_BACKEND_UUID,
      backendName: 'Laptop',
      launchId: 'launch-old',
      serverTimeMs: 0,
      clockSkewMs: 0,
      bundleId: '',
      bundleVersion: 'v0.0.22',
      minShellBuild: 0,
      shellBuild: 0,
    },
  });
  emitWailsEvent(
    'service:update-status',
    { supervised: true, remoteUpdatable: true, available: true, currentVersion: '0.0.22', phase: 'idle' },
    REMOTE_BACKEND_UUID,
  );

  const view = render(ComputerTransportStatus, { props: { backend: 'laptop' } });
  const btn = await view.findByTestId('protocol-mismatch-action');
  expect(btn.getAttribute('data-action')).toBe('update-peer');
  expect(btn.textContent?.trim()).toBe('Update Laptop');

  await fireEvent.click(btn);
  expect(getSettingsSection()).toBe('updates');
  expect(takeRequestedComputerUpdates()).toBe('laptop');
});

it('updates the rendered self-outdated banner reactively as bundleNotice downloads and stages a bundle', async () => {
  vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
  stageBackend({
    id: 'laptop',
    backendId: REMOTE_BACKEND_UUID,
    name: 'Laptop',
    hello: {
      protocolVersion: PROTOCOL_VERSION + 1,
      capabilities: [],
      backendId: REMOTE_BACKEND_UUID,
      backendName: 'Laptop',
      launchId: 'launch-new',
      serverTimeMs: 0,
      clockSkewMs: 0,
      bundleId: 'b-new',
      bundleVersion: 'v0.2.0',
      minShellBuild: 0,
      shellBuild: 0,
    },
  });

  const view = render(ComputerTransportStatus, { props: { backend: 'laptop' } });
  const banner = await view.findByTestId('protocol-mismatch-banner');
  expect(banner.textContent).toContain('Install a newer version of the Agent Overflow app');

  noteBundleDownloading('v0.2.0');
  await waitFor(() => expect(banner.textContent).toContain('Downloading update v0.2.0…'));

  noteBundleReady('v0.2.0');
  await waitFor(() => expect(banner.textContent).toContain('Close and reopen the app to load v0.2.0'));
});

it('keeps the desktop strip below Mac chrome and occludes only its painted area', async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  await page.viewport(1280, 800);
  stageBackend({ name: 'Laptop' });
  __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000 });
  const view = render(ComputerTransportStatus, { props: { backend: 'laptop' } });
  await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
  const banner = view.getByTestId('transport-status-banner');
  expect(banner.getBoundingClientRect().top).toBe(0);
  vi.stubGlobal('__aoMacWindowChrome', { fullscreen: false });
  onTestFinished(installMacWindowChrome());
  expect(banner.getBoundingClientRect().top).toBe(52);
  expect(airspaceIntersects({ left: 100, right: 200, top: 0, bottom: 52 })).toBe(false);
  const covered = { left: 100, right: 200, top: 52, bottom: 60 };
  expect(airspaceIntersects(covered)).toBe(true);
  expect(airspaceSurfaces()).toHaveLength(0);
  view.unmount();
  expect(airspaceIntersects(covered)).toBe(false);
});
