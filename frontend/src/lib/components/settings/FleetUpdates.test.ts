// Settings → Updates as one fleet: this device first, the paired computers
// this page can update as cards, every other attached computer as a muted
// row, one summary line with Check all above them, and the card a
// computer's update pill opened the page on (stores/fleetUpdates.ts).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { tick } from 'svelte';
import { fireEvent, render, waitFor, within } from '@testing-library/svelte';
import UpdatesSettings from './UpdatesSettings.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { REMOTE_BACKEND_UUID, stageBackend } from '../../../test/helpers/backends';
import { grantBackendScopes, resetToLocalPage } from '../../../test/helpers/scopes';
import { SCOPES } from '../../transport/scopes';
import { takePinnedBackend } from '../../transport/backends';
import { HOME_BACKEND } from '../../transport/backendKey';
import { initServiceUpdates, loadMachineUpdate, type ServiceUpdateStatus } from '../../stores/serviceUpdate.svelte';
import { UNREACHABLE_SETTLE_MS } from '../../stores/transportStatus.svelte';
import { backendOfflineLabel } from '../../stores/attachedBackends.svelte';
import { hasPendingUpdate, getUpdateState } from '../../stores/updates.svelte';
import { machineUpdateOffer } from '../../stores/serviceUpdate.svelte';
import { setApkOffer, setApkUpdateDriver, setMainApkCheck, type ApkUpdateActions } from '../../stores/apkUpdate.svelte';
import { openComputerUpdates } from '../../stores/settingsOverlay.svelte';
import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { TransportError } from '../../transport/wsClient';
import {
  closeSettingsOverlay,
  getSettingsSection,
  openSettingsOverlay,
  requestedComputerConnectionDetails,
  setSettingsComputer,
} from '../../stores/settingsOverlay.svelte';

const STUDIO_UUID = '11111111-2222-4333-8444-555555555555';

function status(overrides: Partial<ServiceUpdateStatus> = {}): ServiceUpdateStatus {
  return {
    supervised: false,
    remoteUpdatable: true,
    available: true,
    currentVersion: '1.2.0',
    phase: 'idle',
    ...overrides,
  } as ServiceUpdateStatus;
}

/** A second paired computer beside the staged `laptop`. */
function stageStudio(state: 'connected' | 'reconnecting' = 'connected'): void {
  const stage = () => { stageBackend({ id: 'studio', backendId: STUDIO_UUID, name: 'Studio', status: state }); };
  if (state === 'reconnecting') stageSettled(stage);
  else stage();
}

/** Stage computers, then let any outage among them run the settle time. */
function stageSettled(stage: () => void): void {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  try {
    stage();
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
  } finally {
    vi.useRealTimers();
  }
}

function noApkActions(): ApkUpdateActions {
  return { install: vi.fn(), cancel: vi.fn(), allowInstalls: vi.fn(), confirm: vi.fn() } as unknown as ApkUpdateActions;
}

const renderUpdates = () => render(UpdatesSettings);
type View = ReturnType<typeof renderUpdates>;

function summary(view: View): string {
  return view.queryByTestId('fleet-summary')?.querySelector('p')?.textContent?.trim() ?? '';
}

beforeEach(() => {
  resetToLocalPage();
  initServiceUpdates();
});

afterEach(() => {
  closeSettingsOverlay();
  resetToLocalPage();
});

describe('layout', () => {
  it('leads with this desktop, then the computers it can update, then the ones it cannot', async () => {
    const local = getUpdateState();
    local.supported = true;
    local.currentVersion = '1.2.0';
    local.phase = 'up-to-date';
    stageBackend({ name: 'Laptop' });
    stageStudio('reconnecting');
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
    await view.findByTestId('machine-update');
    const order = [...view.container.querySelectorAll('[data-testid="local-update"], [data-testid="machine-update"], [data-testid="muted-computer"]')]
      .map((node) => `${node.getAttribute('data-testid')}:${node.getAttribute('data-backend')}`);
    expect(order).toEqual(['local-update:', 'machine-update:laptop', 'muted-computer:studio']);
    expect(view.getByTestId('local-update').textContent).toContain('This device');
    expect(view.getByTestId('machine-update').textContent).toContain('Desktop');
    // No section heading splits the list in two.
    expect(view.queryByText('Computers')).toBeNull();
  });

  it('on the phone, leads with the phone app and lists its home computer as a card', async () => {
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    try {
      getUpdateState().supported = false;
      setApkUpdateDriver(noApkActions(), { versionCode: 18, versionName: '1.4.0' });
      const view = renderUpdates();
      emitWailsEvent('service:update-status', status({ supervised: true }));
      await view.findByTestId('machine-update');
      const cards = [...view.container.querySelectorAll('section')].map((node) => node.getAttribute('data-testid'));
      expect(cards).toEqual(['phone-update-card', 'machine-update']);
      expect(view.getByTestId('machine-update').textContent).toContain('Server');
      expect(view.queryByText(/aren’t available/)).toBeNull();
    } finally {
      vi.unstubAllGlobals();
    }
  });
});

describe('muted computers', () => {
  it('keeps the card, its offer and the badge through a drop shorter than the settle time', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      getUpdateState().supported = true;
      const laptop = stageBackend({ name: 'Laptop' });
      const view = renderUpdates();
      emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
      await tick();
      const card = view.getByTestId('machine-update');
      laptop.setStatus('reconnecting');
      vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
      await tick();
      // The same card, not a new one: nothing it holds open closes.
      expect(view.getByTestId('machine-update')).toBe(card);
      expect(view.queryByTestId('muted-computer')).toBeNull();
      expect(machineUpdateOffer('laptop')).toBe('1.3.0');
      expect(hasPendingUpdate()).toBe(true);
      laptop.setStatus('connected');
      vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS * 2);
      await tick();
      expect(view.getByTestId('machine-update')).toBe(card);

      // Unreachable for the whole settle time: a muted offline row.
      laptop.setStatus('reconnecting');
      vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
      await tick();
      expect(view.queryByTestId('machine-update')).toBeNull();
      const row = view.getByTestId('muted-computer');
      expect(row.getAttribute('data-reason')).toBe('offline');
      expect(machineUpdateOffer('laptop')).toBe('');
      expect(hasPendingUpdate()).toBe(false);

      // Back again: the card returns at once.
      laptop.setStatus('connected');
      await tick();
      expect(view.queryByTestId('muted-computer')).toBeNull();
      expect(view.getByTestId('machine-update')).toBeTruthy();
      expect(machineUpdateOffer('laptop')).toBe('1.3.0');
    } finally {
      vi.useRealTimers();
    }
  });

  it('words an offline computer as its Computers row does, with no error, and links its connection details', async () => {
    getUpdateState().supported = true;
    stageSettled(() => { stageBackend({ name: 'Laptop', status: 'reconnecting' }); });
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    const row = await view.findByTestId('muted-computer');
    await waitFor(() => expect(row.textContent).toContain('Running 1.2.0'));
    expect(row.getAttribute('data-reason')).toBe('offline');
    expect(row.textContent).toContain('Laptop');
    expect(within(row).getByTestId('muted-computer-reason').textContent).toBe(backendOfflineLabel('laptop'));
    expect(view.queryByTestId('machine-update')).toBeNull();
    expect(view.queryByRole('alert')).toBeNull();

    await fireEvent.click(within(row).getByRole('button', { name: 'Connection details →' }));
    expect(getSettingsSection()).toBe('systems');
    expect(requestedComputerConnectionDetails()).toBe('laptop');
  });

  it.each(['unauthorized', 'pairing-required'] as const)('says a %s computer is not connected, never offline', async (refusal) => {
    getUpdateState().supported = true;
    stageBackend({ name: 'Laptop', status: refusal });
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    const row = await view.findByTestId('muted-computer');
    await waitFor(() => expect(row.getAttribute('data-reason')).toBe('refused'));
    expect(within(row).getByTestId('muted-computer-reason').textContent).toBe('Not connected');
    expect(row.textContent).not.toContain('Offline');
    expect(within(row).queryByRole('button')).toBeNull();
    expect(machineUpdateOffer('laptop')).toBe('');
  });

  it('says a computer still making its first connection is connecting, claiming nothing', () => {
    const local = getUpdateState();
    local.supported = true;
    local.phase = 'up-to-date';
    stageBackend({ name: 'Laptop', status: 'disconnected' });
    const view = renderUpdates();
    const row = view.getByTestId('muted-computer');
    expect(row.getAttribute('data-reason')).toBe('connecting');
    expect(row.textContent).toContain('Connecting…');
    expect(row.textContent).not.toMatch(/Offline|unavailable|Admin/);
    expect(summary(view)).toBe('');
  });

  it('says a status read that has not answered is checking, then what it answered', async () => {
    getUpdateState().supported = true;
    stageBackend({ name: 'Laptop' });
    await grantBackendScopes('laptop', SCOPES);
    const view = renderUpdates();
    const row = view.getByTestId('muted-computer');
    expect(row.getAttribute('data-reason')).toBe('checking');
    expect(row.textContent).toContain('Checking…');
    expect(row.textContent).not.toContain('unavailable');
    setBindingMock('GetServiceUpdateStatus', async () => status({ remoteUpdatable: false }));
    await loadMachineUpdate('laptop');
    await waitFor(() => expect(row.getAttribute('data-reason')).toBe('unavailable'));
    expect(row.textContent).toContain('Remote updates unavailable');
  });

  it('turns back into a card when the computer reconnects', async () => {
    getUpdateState().supported = true;
    let laptop!: ReturnType<typeof stageBackend>;
    stageSettled(() => { laptop = stageBackend({ name: 'Laptop', status: 'reconnecting' }); });
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    await view.findByTestId('muted-computer');
    laptop.setStatus('connected');
    await view.findByTestId('machine-update');
    expect(view.queryByTestId('muted-computer')).toBeNull();
    expect(machineUpdateOffer('laptop')).toBe('1.3.0');
  });

  it('keeps a card for a computer whose update restart dropped its socket', async () => {
    getUpdateState().supported = true;
    const laptop = stageBackend({ name: 'Laptop' });
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ phase: 'requested', targetVersion: '1.3.0' }), REMOTE_BACKEND_UUID);
    const card = await view.findByTestId('machine-update');
    laptop.setStatus('reconnecting');
    await waitFor(() => expect(card.textContent).toContain('Restarting into version 1.3.0…'));
    expect(view.queryByTestId('muted-computer')).toBeNull();
  });

  it('says a computer without this session’s admin grant needs it', async () => {
    getUpdateState().supported = true;
    stageBackend({ name: 'Laptop' });
    await grantBackendScopes('laptop', SCOPES.filter((scope) => scope !== 'access:admin'));
    const view = renderUpdates();
    const row = await view.findByTestId('muted-computer');
    expect(row.getAttribute('data-reason')).toBe('admin');
    expect(row.textContent).toContain('Admin access required to manage updates');
    expect(within(row).queryByRole('button')).toBeNull();
  });

  it('says a connected computer whose build cannot be updated from here is unavailable', async () => {
    getUpdateState().supported = true;
    stageBackend({ name: 'Laptop' });
    await grantBackendScopes('laptop', SCOPES);
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ remoteUpdatable: false, currentVersion: '0.9.0' }), REMOTE_BACKEND_UUID);
    const row = await view.findByTestId('muted-computer');
    await waitFor(() => expect(row.textContent).toContain('Running 0.9.0'));
    expect(within(row).getByTestId('muted-computer-reason').textContent).toBe('Remote updates unavailable');
    expect(row.getAttribute('data-reason')).toBe('unavailable');
    expect(view.queryByRole('alert')).toBeNull();
  });

  it('leaves the desktop’s own computer to its card, even on a build without in-app updates', () => {
    getUpdateState().supported = false;
    getUpdateState().currentVersion = '0.0.9';
    const view = renderUpdates();
    expect(view.queryByTestId('muted-computer')).toBeNull();
    expect(view.container.textContent).toContain('In-app updates aren’t available for this build.');
  });

  it('shows App update required (never wedged on Checking…) for a self-outdated computer and lets fleetSummary settle', async () => {
    const local = getUpdateState();
    local.supported = true;
    local.currentVersion = '0.1.0';
    local.phase = 'up-to-date';
    setBindingMock('GetServiceUpdateStatus', async () => {
      throw new TransportError('protocol_mismatch', 'newer peer');
    });
    stageBackend({
      name: 'Laptop',
      hello: {
        protocolVersion: PROTOCOL_VERSION + 1,
        capabilities: [],
        backendId: REMOTE_BACKEND_UUID,
        backendName: 'Laptop',
        launchId: 'launch-future',
        serverTimeMs: 0,
        clockSkewMs: 0,
        bundleId: '',
        bundleVersion: '0.2.0',
        minShellBuild: 0,
        shellBuild: 0,
      },
    });
    await grantBackendScopes('laptop', SCOPES);
    await loadMachineUpdate('laptop');

    const view = renderUpdates();
    const row = view.getByTestId('muted-computer');
    expect(row.getAttribute('data-reason')).toBe('self-outdated');
    expect(within(row).getByTestId('muted-computer-reason').textContent).toBe('App update required');
    expect(row.textContent).toContain('Running 0.2.0');
    expect(row.textContent).not.toContain('Checking…');
    expect(summary(view)).toBe('Up to date');
  });

  it('replaces a restarting update card with a self-outdated row once the peer comes back on a newer protocol', async () => {
    getUpdateState().supported = true;
    const laptop = stageBackend({ name: 'Laptop' });
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ phase: 'requested', targetVersion: '0.2.0', currentVersion: '0.1.0' }), REMOTE_BACKEND_UUID);
    await view.findByTestId('machine-update');

    laptop.setHello({
      protocolVersion: PROTOCOL_VERSION + 1,
      capabilities: [],
      backendId: REMOTE_BACKEND_UUID,
      backendName: 'Laptop',
      launchId: 'launch-v2',
      serverTimeMs: 0,
      clockSkewMs: 0,
      bundleId: '',
      bundleVersion: '0.2.0',
      minShellBuild: 0,
      shellBuild: 0,
    });
    await waitFor(() => expect(view.queryByTestId('machine-update')).toBeNull());
    const row = view.getByTestId('muted-computer');
    expect(row.getAttribute('data-reason')).toBe('self-outdated');
    expect(within(row).getByTestId('muted-computer-reason').textContent).toBe('App update required');
    expect(row.textContent).toContain('Running 0.2.0');
  });
});

describe('summary', () => {
  it('counts the updates waiting across the fleet', async () => {
    const local = getUpdateState();
    local.supported = true;
    local.phase = 'available';
    local.latestVersion = '1.3.0';
    stageBackend({ name: 'Laptop' });
    const view = renderUpdates();
    expect(summary(view)).toBe('1 update available');
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    await waitFor(() => expect(summary(view)).toBe('2 updates available'));
    emitWailsEvent('service:update-status', status({ phase: 'downloading', targetTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    // The update in progress leads, and the one still waiting stays named.
    await waitFor(() => expect(summary(view)).toBe('Updating… · 1 update available'));
    local.phase = 'restarting';
    await waitFor(() => expect(summary(view)).toBe('Restarting…'));
  });

  it('says up to date only once every device said so, and names how many are offline', async () => {
    const local = getUpdateState();
    local.supported = true;
    local.phase = 'idle';
    stageBackend({ name: 'Laptop' });
    stageStudio('reconnecting');
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
    await view.findByTestId('machine-update');
    // The launch check has not answered yet: no claim.
    expect(summary(view)).toBe('1 offline');
    local.phase = 'up-to-date';
    await waitFor(() => expect(summary(view)).toBe('All connected devices up to date · 1 offline'));
  });

  it('says a lone desktop is up to date, without claiming a fleet', () => {
    const local = getUpdateState();
    local.supported = true;
    local.phase = 'up-to-date';
    const view = renderUpdates();
    expect(summary(view)).toBe('Up to date');
  });

  it('says every device is up to date when all of them are', async () => {
    const local = getUpdateState();
    local.supported = true;
    local.phase = 'up-to-date';
    stageBackend({ name: 'Laptop' });
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
    await view.findByTestId('machine-update');
    await waitFor(() => expect(summary(view)).toBe('All devices up to date'));
  });

  it('never calls a phone up to date that no computer told about an APK', async () => {
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    try {
      getUpdateState().supported = false;
      setApkUpdateDriver(noApkActions(), { versionCode: 18, versionName: '1.4.0' });
      const view = renderUpdates();
      // Nothing to claim, so no line at all.
      expect(summary(view)).toBe('');
      expect(view.queryByTestId('fleet-summary')).toBeNull();
      // Its paired computer answered (one it cannot update), and
      // advertised the APK this phone runs.
      emitWailsEvent('service:update-status', status({ remoteUpdatable: false }));
      setApkOffer(null, true);
      await waitFor(() => expect(summary(view)).toBe('Up to date'));
      setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' }, true);
      await waitFor(() => expect(summary(view)).toBe('1 update available'));
    } finally {
      vi.unstubAllGlobals();
    }
  });
});

describe('Check all', () => {
  function checkAllButton(view: View): HTMLButtonElement | null {
    return view.queryByRole('button', { name: 'Check all' }) as HTMLButtonElement | null;
  }

  it('is absent where one device is all there is to check, which its card already offers', () => {
    getUpdateState().supported = true;
    const view = renderUpdates();
    expect(checkAllButton(view)).toBeNull();
    expect(view.getAllByRole('button', { name: 'Check for updates' })).toHaveLength(1);
  });

  it('is absent on a phone with one computer to check, and offered with two', async () => {
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    try {
      getUpdateState().supported = false;
      stageBackend({ name: 'Laptop' });
      await grantBackendScopes('laptop', SCOPES);
      const view = renderUpdates();
      emitWailsEvent('service:update-status', status({ supervised: true }));
      await view.findByTestId('machine-update');
      expect(checkAllButton(view)).toBeNull();
      emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
      await waitFor(() => expect(checkAllButton(view)).not.toBeNull());
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('includes main when checking a development phone and its computer', async () => {
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    try {
      getUpdateState().supported = false;
      const checkMain = vi.fn(async () => {});
      setApkUpdateDriver({ ...noApkActions(), checkMain }, { versionCode: 348, versionName: 'main.348' });
      setMainApkCheck('checked');
      setBindingMock('CheckServiceUpdate', async () => status());
      const view = renderUpdates();
      emitWailsEvent('service:update-status', status({ supervised: true }));
      await view.findByTestId('machine-update');
      await fireEvent.click(checkAllButton(view)!);
      expect(checkMain).toHaveBeenCalledOnce();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('checks every reachable device at once, and one failure leaves the others’ answers', async () => {
    const local = getUpdateState();
    local.supported = true;
    local.phase = 'up-to-date';
    stageBackend({ name: 'Laptop' });
    stageStudio();
    await grantBackendScopes('laptop', SCOPES);
    await grantBackendScopes('studio', SCOPES);
    const pending = new Map<string, { resolve: (s: ServiceUpdateStatus) => void; reject: (e: Error) => void }>();
    const checkService = setBindingMock('CheckServiceUpdate', () => {
      const key = takePinnedBackend() ?? '';
      return new Promise<ServiceUpdateStatus>((resolve, reject) => { pending.set(key, { resolve, reject }); });
    });
    const checkLocal = setBindingMock('CheckForUpdate', async () => ({
      supported: true, available: true, currentVersion: '1.2.0', latestVersion: '1.4.0',
    }));
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
    emitWailsEvent('service:update-status', status({ supervised: true }), STUDIO_UUID);
    await waitFor(() => expect(view.getAllByTestId('machine-update')).toHaveLength(2));

    await fireEvent.click(checkAllButton(view)!);
    // Both computers asked before either answered.
    await waitFor(() => expect(checkService).toHaveBeenCalledTimes(2));
    expect([...pending.keys()].sort()).toEqual(['laptop', 'studio']);
    expect(checkLocal).toHaveBeenCalledOnce();
    const busy = within(view.getByTestId('fleet-summary')).getByRole('button', { name: 'Checking…' }) as HTMLButtonElement;
    expect(busy.disabled).toBe(true);
    expect(summary(view)).toMatch(/^Checking for updates…/);

    pending.get('laptop')!.reject(new Error('Feed unavailable.'));
    pending.get('studio')!.resolve(status({ supervised: true, latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
    const [laptopCard, studioCard] = view.getAllByTestId('machine-update');
    await waitFor(() => expect(laptopCard.textContent).toContain('Couldn’t check for updates. Feed unavailable.'));
    await waitFor(() => expect(within(studioCard).getByRole('button', { name: 'Update to 1.3.0' })).toBeTruthy());
    await waitFor(() => expect(local.latestVersion).toBe('1.4.0'));
    expect(checkAllButton(view)!.disabled).toBe(false);
  });

  it('skips a computer mid-update, an offline one and one without the admin grant', async () => {
    getUpdateState().supported = true;
    getUpdateState().phase = 'up-to-date';
    stageBackend({ name: 'Laptop' });
    stageStudio();
    await grantBackendScopes('laptop', SCOPES);
    await grantBackendScopes('studio', SCOPES.filter((scope) => scope !== 'access:admin'));
    const checkService = setBindingMock('CheckServiceUpdate', async () => status());
    setBindingMock('CheckForUpdate', async () => ({ supported: true, available: false, currentVersion: '1.2.0' }));
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ phase: 'downloading', targetTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    await view.findByTestId('machine-update');
    expect((await view.findByTestId('muted-computer')).getAttribute('data-reason')).toBe('admin');
    // The mid-update computer still counts toward the label.
    await fireEvent.click(checkAllButton(view)!);
    await waitFor(() => expect(getUpdateState().phase).toBe('up-to-date'));
    expect(checkService).not.toHaveBeenCalled();
  });
});

describe('opened on one computer', () => {
  let scroll: ReturnType<typeof vi.spyOn>;
  beforeEach(() => { scroll = vi.spyOn(Element.prototype, 'scrollIntoView'); });
  afterEach(() => { scroll.mockRestore(); });

  async function renderFleet(): Promise<View> {
    getUpdateState().supported = true;
    stageBackend({ name: 'Laptop' });
    stageStudio('reconnecting');
    const view = renderUpdates();
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    await view.findByTestId('machine-update');
    return view;
  }

  function highlighted(view: View): string[] {
    return [...view.container.querySelectorAll('[data-highlighted]')].map((node) => node.getAttribute('data-backend') ?? '');
  }

  it('brings that computer’s card into view and rings it, once', async () => {
    // The card exists before the page mounts, as it does from the pill.
    getUpdateState().supported = true;
    stageBackend({ name: 'Laptop' });
    stageStudio('reconnecting');
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    openComputerUpdates('laptop');
    expect(getSettingsSection()).toBe('updates');
    const view = renderUpdates();
    expect(highlighted(view)).toEqual(['laptop']);
    const card = view.getByTestId('machine-update');
    expect(card.className).toContain('ring-2');
    expect(scroll).toHaveBeenCalledOnce();
    expect(scroll.mock.contexts[0]).toBe(card);
    expect(scroll).toHaveBeenCalledWith({ block: 'nearest' });
    view.unmount();
    // A later visit rings nothing.
    const again = renderUpdates();
    expect(highlighted(again)).toEqual([]);
  });

  it('rings this desktop’s card and a muted row alike', () => {
    getUpdateState().supported = true;
    stageStudio('reconnecting');
    openComputerUpdates(HOME_BACKEND);
    const local = renderUpdates();
    expect(highlighted(local)).toEqual(['']);
    local.unmount();
    openComputerUpdates('studio');
    const muted = renderUpdates();
    expect(highlighted(muted)).toEqual(['studio']);
  });

  it('rings nothing on an ordinary visit, or after a computer was picked elsewhere', async () => {
    openSettingsOverlay('updates');
    const plain = await renderFleet();
    expect(highlighted(plain)).toEqual([]);
    plain.unmount();
    setSettingsComputer('laptop');
    openSettingsOverlay('updates', 'laptop');
    const picked = renderUpdates();
    expect(highlighted(picked)).toEqual([]);
    expect(scroll).not.toHaveBeenCalled();
  });
});

describe('Other versions', () => {
  it('is the local card’s footer, loads releases on open and installs the picked one', async () => {
    const local = getUpdateState();
    local.supported = true;
    local.phase = 'up-to-date';
    const list = setBindingMock('ListReleases', async () => [
      { tag: 'v1.2.0', version: '1.2.0', name: '', publishedAt: '', prerelease: false, isLatest: true, isCurrent: true, isOlder: false },
      { tag: 'v1.1.0', version: '1.1.0', name: '', publishedAt: '', prerelease: false, isLatest: false, isCurrent: false, isOlder: true, notes: 'Older notes' },
    ]);
    const download = setBindingMock('DownloadUpdate', async () => undefined);
    const view = renderUpdates();
    const summaryLine = view.getByText('Other versions');
    const footer = summaryLine.closest('details')!;
    expect(view.getByTestId('local-update').contains(footer)).toBe(true);
    expect(footer.parentElement!.className).toContain('border-t');
    expect(list).not.toHaveBeenCalled();
    footer.open = true;
    await fireEvent(footer, new Event('toggle'));
    const select = await within(footer).findByRole('combobox') as HTMLSelectElement;
    expect(list).toHaveBeenCalledOnce();
    await fireEvent.change(select, { target: { value: 'v1.1.0' } });
    expect(within(footer).getByText(/older than the one installed/)).toBeTruthy();
    expect(within(footer).getByTestId('version-picker-notes').textContent).toContain('Older notes');
    await fireEvent.click(within(footer).getByRole('button', { name: 'Install this version' }));
    await waitFor(() => expect(download).toHaveBeenCalledWith('v1.1.0'));
  });
});
