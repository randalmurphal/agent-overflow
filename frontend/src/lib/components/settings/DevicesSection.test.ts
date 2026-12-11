import { PROTOCOL_VERSION } from '../../generated/transportConstants';
import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';
import { render, fireEvent, waitFor, within } from '@testing-library/svelte';
import DevicesSection from './DevicesSection.svelte';
import { getSettingsSection } from '../../stores/settingsOverlay.svelte';
import { takeAddDeviceFlow } from '../../stores/addDevice.svelte';
import { setBindingMock, getBindingMock } from '../../../test/mocks/bindings-app';
import { setRunMode, resetRunMode } from '../../../test/runMode';
import { getToasts } from '../../stores/toast.svelte';
import { __setTransportHelloForTest, __setTransportStatusForTest } from '../../stores/transportStatus.svelte';
import { TransportError, type TransportStatusSnapshot } from '../../transport/wsClient';

interface MockDevice {
  id: string;
  label: string;
  class: string;
  platform?: string;
  channel?: string;
  createdAtMs: number;
  lastSeenAtMs?: number;
  revokedAtMs?: number;
  sessions?: Array<{
    id: string;
    binding: string;
    awaitingConfirmation?: boolean;
    createdAtMs: number;
    expiresAtMs: number;
    connections?: number;
    lastUsedAtMs?: number;
    scopes?: string[];
    survivedRevocation?: boolean;
  }>;
}

// The observe tier, as the backend grants it for a `view-only` link
// (internal/transport/scopes.go). Spelled out rather than imported so the
// fixture states what the wire carries.
const OBSERVE: string[] = ['threads:read', 'files:read', 'settings:read', 'tracker:read'];

function overview(overrides: {
  devices?: MockDevice[];
  pendingPairings?: unknown[];
  audit?: unknown[];
} = {}) {
  return {
    devices: overrides.devices ?? [],
    pendingPairings: overrides.pendingPairings ?? [],
    audit: overrides.audit ?? [],
  };
}

const LOCAL_DEVICE: MockDevice = {
  id: 'dev-local',
  label: 'Desktop app',
  class: 'desktop',
  channel: 'local',
  createdAtMs: 1000,
};

const PHONE: MockDevice = {
  id: 'dev-phone',
  label: "Randal's phone",
  class: 'phone',
  platform: 'ios',
  createdAtMs: 2000,
  lastSeenAtMs: Date.now() - 60_000,
  sessions: [
    {
      id: 'ses-1',
      binding: 'device-bound',
      createdAtMs: 2000,
      expiresAtMs: Date.now() + 3_600_000,
      connections: 1,
    },
  ],
};

describe('<DevicesSection>', () => {
  beforeEach(() => {
    resetRunMode();
    setBindingMock('GetNetworkSettings', async () => ({ bindAll: false, url: '', token: '' }));
    // The passkeys block mounts inside the granted branch and loads its
    // own list, so every case here reaches it. Empty: what it renders is
    // PasskeysBlock.test.ts's subject, not this file's.
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => []);
  });

  afterEach(() => {
    resetRunMode();
    __setTransportHelloForTest(null);
  });

  it('offers SSH and an address in its sheet only where this window keeps its own computers', async () => {
    setBindingMock('GetAccessOverview', async () => overview());
    const host = render(DevicesSection);
    await fireEvent.click(await host.findByRole('button', { name: 'Allow a device to connect' }));
    const sheet = within(await host.findByTestId('add-device-sheet'));
    for (const name of [/^Phone or tablet/, /^Another computer/, /^Server over SSH/, /^Manual or headless/]) {
      expect(sheet.getByRole('button', { name })).toBeInTheDocument();
    }
    // Those two connect this window, on Computers.
    await fireEvent.click(sheet.getByRole('button', { name: /^Manual or headless/ }));
    expect(getSettingsSection()).toBe('systems');
    expect(takeAddDeviceFlow()).toBe('manual');
    host.unmount();

    setRunMode('client');
    const connected = render(DevicesSection);
    await fireEvent.click(await connected.findByRole('button', { name: 'Allow a device to connect' }));
    const offered = within(await connected.findByTestId('add-device-sheet'));
    expect(offered.queryByRole('button', { name: /^Server over SSH/ })).toBeNull();
    expect(offered.queryByRole('button', { name: /^Manual or headless/ })).toBeNull();
    expect(offered.getByRole('button', { name: /^Phone or tablet/ })).toBeInTheDocument();
  });

  it('opens pairing for the device it was opened for', async () => {
    setBindingMock('GetAccessOverview', async () => overview());
    const view = render(DevicesSection, { pairOnOpen: 'computer' });
    const dialog = within(await view.findByRole('dialog', { name: 'Allow a device to connect' }));
    expect(dialog.getByRole('button', { name: /Another computer/ })).toBeInTheDocument();
    expect(dialog.queryByRole('button', { name: /Phone or tablet/ })).toBeNull();
  });

  it('opens pairing with the backend’s verdict on whether this caller may add a personal device', async () => {
    // Read ahead of the modal, so it opens showing ordinary Full access
    // rather than a "My device" that swaps out a round trip later.
    __setTransportHelloForTest({
      backendId: 'mac', backendName: 'Mac', capabilities: ['own-devices.v1', 'pairing.networks.v1'], protocolVersion: PROTOCOL_VERSION,
      serverTimeMs: 0, clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0,
    });
    setBindingMock('GetAccessOverview', async () => overview({ devices: [LOCAL_DEVICE] }));
    const verdict = setBindingMock('ListOwnDevices', async () => ({
      connectedBackendIds: [], excludedBackendIds: [], enabled: false, selfKeyThumbprint: '', members: [], canEnroll: false,
    }));
    const view = render(DevicesSection);
    await waitFor(() => expect(verdict).toHaveBeenCalled());
    await fireEvent.click(await view.findByRole('button', { name: 'Allow a device to connect' }));
    await fireEvent.click(within(await view.findByTestId('add-device-sheet')).getByRole('button', { name: /^Phone or tablet/ }));
    expect(await view.findByRole('radio', { name: 'Full access' })).toBeChecked();
    expect(view.queryByRole('radio', { name: 'My device' })).toBeNull();
  });

  // The computer's own window is not a device someone else holds, and the
  // backend refuses to revoke it: it is not listed at all.
  it('leaves the local channel out of the list', async () => {
    setBindingMock('GetAccessOverview', async () => overview({ devices: [LOCAL_DEVICE, PHONE] }));
    const { findAllByTestId, queryByText, getAllByRole } = render(DevicesSection);
    const rows = await findAllByTestId('access-device');
    expect(rows).toHaveLength(1);
    expect(rows[0]!.textContent).toContain("Randal's phone");
    expect(queryByText('This computer')).toBeNull();
    expect(queryByText('Desktop app')).toBeNull();
    expect(getAllByRole('button', { name: 'Revoke' })).toHaveLength(1);
  });

  it('says no device is paired when only the local window holds access', async () => {
    setBindingMock('GetAccessOverview', async () => overview({ devices: [LOCAL_DEVICE] }));
    const { findByTestId } = render(DevicesSection);
    expect((await findByTestId('devices-empty')).textContent).toContain('No other devices paired yet.');
  });

  // Cleanly revoked devices fold away; one whose credential outlived the
  // revocation stays in the main list, in red, so the warning is never folded.
  it('folds cleanly revoked devices and keeps one with a standing credential in the list', async () => {
    const survivor = {
      id: 'ses-standing', binding: 'device-bound', createdAtMs: 2000,
      expiresAtMs: Date.now() + 3_600_000, connections: 1, survivedRevocation: true,
    };
    setBindingMock('GetAccessOverview', async () =>
      overview({
        devices: [
          { ...PHONE, id: 'dev-clean', label: 'Old tablet', revokedAtMs: Date.now() - 3_600_000, sessions: [] },
          { ...PHONE, id: 'dev-gone', label: 'Old laptop', revokedAtMs: Date.now() - 7_200_000, sessions: [] },
          { ...PHONE, id: 'dev-standing', label: 'Lost phone', revokedAtMs: Date.now() - 60_000, sessions: [survivor] },
        ],
      }),
    );
    const { findByTestId, getAllByTestId } = render(DevicesSection);
    const folded = (await findByTestId('revoked-devices')) as HTMLDetailsElement;
    expect(folded.open).toBe(false);
    expect(folded.querySelector('summary')?.textContent).toBe('Revoked devices (2)');
    const rows = getAllByTestId('revoked-device');
    const standing = rows.find((row) => row.textContent?.includes('Lost phone'))!;
    expect(folded.contains(standing)).toBe(false);
    expect(standing.className).toContain('border-error');
    expect(rows.filter((row) => folded.contains(row)).map((row) => row.textContent?.includes('Old'))).toEqual([true, true]);
  });

  it('leaves no fold when nothing was revoked cleanly', async () => {
    setBindingMock('GetAccessOverview', async () => overview({ devices: [PHONE] }));
    const { findAllByTestId, queryByTestId } = render(DevicesSection);
    await findAllByTestId('access-device');
    expect(queryByTestId('revoked-devices')).toBeNull();
  });

  // A passkey whose counter stopped moving is a security warning: the
  // folded Passkeys disclosure opens itself to show it.
  it('opens the Passkeys disclosure while a passkey carries a clone warning', async () => {
    setBindingMock('GetAccessOverview', async () => overview());
    const closed = render(DevicesSection);
    expect(((await closed.findByTestId('passkeys-disclosure')) as HTMLDetailsElement).open).toBe(false);
    closed.unmount();

    setBindingMock('ListPasskeys', async () => [{
      id: 'pk-1', label: 'iPhone', createdAtMs: Date.now() - 86_400_000, lastUsedAtMs: Date.now() - 3_600_000,
      relyingPartyId: 'ao.example.com', usable: true, usableHere: true, cloneWarning: true, backedUp: true, transports: [],
    }]);
    const warned = render(DevicesSection);
    await waitFor(() => expect((warned.getByTestId('passkeys-disclosure') as HTMLDetailsElement).open).toBe(true));
    expect(warned.getByTestId('passkey-clone-warning')).toBeTruthy();

    // The warning clears (the passkey was replaced): the fold stays as the
    // person has it rather than snapping shut under them.
    const list = setBindingMock('ListPasskeys', async () => []);
    const disclosure = warned.getByTestId('passkeys-disclosure') as HTMLDetailsElement;
    await fireEvent(disclosure, new Event('toggle'));
    await waitFor(() => expect(list).toHaveBeenCalled());
    await waitFor(() => expect(warned.queryByTestId('passkey-clone-warning')).toBeNull());
    expect(disclosure.open).toBe(true);
  });

  it('folds recent activity behind its count', async () => {
    setBindingMock('GetAccessOverview', async () => overview({ audit: [{ atMs: Date.now() - 1000, event: 'device_paired', outcome: 'ok' }] }));
    const { findByTestId } = render(DevicesSection);
    const activity = (await findByTestId('recent-activity')) as HTMLDetailsElement;
    expect(activity.open).toBe(false);
    expect(activity.querySelector('summary')?.textContent).toBe('Recent activity (1)');
  });

  it('revokes a paired device only on the second, arming click', async () => {
    setBindingMock('GetAccessOverview', async () => overview({ devices: [LOCAL_DEVICE, PHONE] }));
    const revoke = setBindingMock('RevokeAccessDevice', async () => ({
      deviceMoved: true,
      sessionsEnded: 1,
      connectionsClosed: 2,
    }));
    const { findByRole } = render(DevicesSection);

    const button = await findByRole('button', { name: 'Revoke' });
    await fireEvent.click(button);
    expect(revoke).not.toHaveBeenCalled();

    const armed = await findByRole('button', { name: 'Confirm revoke' });
    await fireEvent.click(armed);
    await waitFor(() => expect(revoke).toHaveBeenCalledWith('dev-phone'));
  });

  // A revoke that swept nothing has to say so. Reporting success uniformly
  // is how a device that kept access went unnoticed
  // (docs/specs/remote-access.md §2).
  it('reports what a revoke actually did, including when it did nothing', async () => {
    setBindingMock('GetAccessOverview', async () => overview({ devices: [PHONE] }));
    setBindingMock('RevokeAccessDevice', async () => ({
      deviceMoved: true,
      sessionsEnded: 2,
      connectionsClosed: 1,
    }));
    const { findByRole } = render(DevicesSection);
    await fireEvent.click(await findByRole('button', { name: 'Revoke' }));
    await fireEvent.click(await findByRole('button', { name: 'Confirm revoke' }));
    await waitFor(() =>
      expect(getToasts().at(-1)?.message).toBe(
        "Revoked Randal's phone. 2 sessions ended, 1 connection closed.",
      ),
    );

    setBindingMock('RevokeAccessDevice', async () => ({
      deviceMoved: false,
      sessionsEnded: 0,
      connectionsClosed: 0,
    }));
    await fireEvent.click(await findByRole('button', { name: 'Revoke' }));
    await fireEvent.click(await findByRole('button', { name: 'Confirm revoke' }));
    await waitFor(() =>
      expect(getToasts().at(-1)?.message).toBe(
        "Randal's phone was already revoked. Nothing was live.",
      ),
    );
  });

  it('ends a single session through its own two-step control', async () => {
    setBindingMock('GetAccessOverview', async () => overview({ devices: [PHONE] }));
    const revoke = setBindingMock('RevokeAccessSession', async () => undefined);
    const { findByRole } = render(DevicesSection);

    await fireEvent.click(await findByRole('button', { name: 'End' }));
    await fireEvent.click(await findByRole('button', { name: 'Confirm end' }));
    await waitFor(() => expect(revoke).toHaveBeenCalledWith('ses-1'));
  });

  it('surfaces a redeemed pairing with its verification number and confirms it', async () => {
    setBindingMock('GetAccessOverview', async () =>
      overview({
        pendingPairings: [
          {
            linkId: 'link-1',
            createdAtMs: 1000,
            expiresAtMs: Date.now() + 300_000,
            redeemed: true,
            deviceLabel: 'iPhone',
            verificationNumber: '481 923',
          },
        ],
      }),
    );
    const confirm = setBindingMock('ConfirmDevicePairing', async () => undefined);
    const { findByText, findByRole } = render(DevicesSection);

    await findByText('481 923');
    await fireEvent.click(await findByRole('button', { name: 'It matches — allow' }));
    await waitFor(() => expect(confirm).toHaveBeenCalledWith('link-1'));
    // Settling an action reloads the overview.
    await waitFor(() =>
      expect(getBindingMock('GetAccessOverview')!.mock.calls.length).toBeGreaterThan(1),
    );
  });

  it('discloses delegated phone step-up trust on redeemed pending pairings only when allowed by server policy', async () => {
    setBindingMock('GetAccessOverview', async () =>
      overview({
        pendingPairings: [
          {
            linkId: 'link-phone',
            createdAtMs: 1000,
            expiresAtMs: Date.now() + 300_000,
            redeemed: true,
            deviceLabel: 'Pixel 9',
            verificationNumber: '481 923',
            allowsDeviceStepUpEnrollment: true,
          },
        ],
      }),
    );
    const first = render(DevicesSection);
    await first.findByText('481 923');
    expect(
      first.getByText(/trusts the app on that phone to enforce biometric or screen-lock verification/),
    ).toBeTruthy();
    first.unmount();

    setBindingMock('GetAccessOverview', async () =>
      overview({
        pendingPairings: [
          {
            linkId: 'link-browser',
            createdAtMs: 1000,
            expiresAtMs: Date.now() + 300_000,
            redeemed: true,
            deviceLabel: 'Safari',
            verificationNumber: '912 444',
            allowsDeviceStepUpEnrollment: false,
          },
        ],
      }),
    );
    const second = render(DevicesSection);
    await second.findByText('912 444');
    expect(
      second.queryByText(/trusts the app on that phone to enforce biometric or screen-lock verification/),
    ).toBeNull();
  });

  it('says a pending device another owner view already approved is allowed, and reloads the list', async () => {
    const pending = {
      linkId: 'link-1', createdAtMs: 1000, expiresAtMs: Date.now() + 300_000,
      redeemed: true, deviceLabel: 'iPhone', verificationNumber: '481 923',
    };
    const load = setBindingMock('GetAccessOverview', async () => overview({ pendingPairings: [pending] }));
    setBindingMock('ConfirmDevicePairing', async () => {
      load.mockResolvedValue(overview({ devices: [{ ...PHONE, label: 'iPhone' }] }));
      throw new TransportError('pairing_already_allowed', 'this device is already allowed');
    });
    const { findByText, findByRole } = render(DevicesSection);
    await fireEvent.click(await findByRole('button', { name: 'It matches — allow' }));
    await waitFor(() => expect(getToasts().map((toast) => [toast.type, toast.message])).toContainEqual(['info', 'iPhone is already allowed.']));
    expect(getToasts().filter((toast) => toast.type === 'error')).toHaveLength(0);
    await findByText('iPhone');
    expect(load.mock.calls.length).toBeGreaterThan(1);
  });

  it('says an approval whose access was removed since is refused, and never that it is allowed', async () => {
    const pending = {
      linkId: 'link-1', createdAtMs: 1000, expiresAtMs: Date.now() + 300_000,
      redeemed: true, deviceLabel: 'iPhone', verificationNumber: '481 923',
    };
    setBindingMock('GetAccessOverview', async () => overview({ pendingPairings: [pending] }));
    setBindingMock('ConfirmDevicePairing', async () => {
      throw new TransportError('pairing_access_ended', 'this device was allowed, and its access has since ended or expired; pair it again');
    });
    const { findByRole } = render(DevicesSection);
    await fireEvent.click(await findByRole('button', { name: 'It matches — allow' }));
    await waitFor(() => expect(getToasts().map((toast) => [toast.type, toast.message])).toContainEqual(
      ['error', 'Failed to allow the device: this device was allowed, and its access has since ended or expired; pair it again'],
    ));
    expect(getToasts().filter((toast) => toast.type === 'info')).toHaveLength(0);
  });

  it('offers cancel on a link nothing has opened yet', async () => {
    setBindingMock('GetAccessOverview', async () =>
      overview({
        pendingPairings: [
          {
            linkId: 'link-2',
            createdAtMs: 1000,
            expiresAtMs: Date.now() + 240_000,
            redeemed: false,
          },
        ],
      }),
    );
    const cancel = setBindingMock('CancelDevicePairing', async () => undefined);
    const { findByRole } = render(DevicesSection);

    await fireEvent.click(await findByRole('button', { name: 'Cancel link' }));
    await waitFor(() => expect(cancel).toHaveBeenCalledWith('link-2'));
  });

  it('lists a revoked device apart, with restore instead of revoke', async () => {
    setBindingMock('GetAccessOverview', async () =>
      overview({
        devices: [
          LOCAL_DEVICE,
          { ...PHONE, revokedAtMs: Date.now() - 3_600_000, sessions: [] },
        ],
      }),
    );
    const restore = setBindingMock('RestoreAccessDevice', async () => undefined);
    const { findByRole, queryByRole, findByTestId } = render(DevicesSection);

    await findByTestId('revoked-device');
    // A revoked row offers restore, never a second revoke.
    expect(queryByRole('button', { name: 'Revoke' })).toBeNull();
    await fireEvent.click(await findByRole('button', { name: 'Restore' }));
    await waitFor(() => expect(restore).toHaveBeenCalledWith('dev-phone'));
  });

  it('labels a device by what its session was actually granted', async () => {
    setBindingMock('GetAccessOverview', async () =>
      overview({
        devices: [
          { ...PHONE, sessions: [{ ...PHONE.sessions![0]!, scopes: OBSERVE }] },
          {
            ...PHONE,
            id: 'dev-laptop',
            label: 'A laptop',
            platform: 'macos',
            sessions: [
              { ...PHONE.sessions![0]!, id: 'ses-2', scopes: [...OBSERVE, 'threads:operate'] },
            ],
          },
        ],
      }),
    );
    const { findByText, queryByText } = render(DevicesSection);

    // The label rides the GRANT SET, never the device class: both rows
    // here are the same class and only one is read-only.
    await findByText(/ios · View only · connected now/);
    expect(queryByText(/macos · View only/)).toBeNull();
    await findByText(/macos · connected now/);
  });

  it('says so when a paired device holds nothing', async () => {
    setBindingMock('GetAccessOverview', async () =>
      overview({ devices: [{ ...PHONE, sessions: [] }] }),
    );
    const { findByText } = render(DevicesSection);
    // Used to read exactly like a device that was connected.
    await findByText(/ios · signed out/);
  });

  it('renders a credential that outlived its revocation as the anomaly it is', async () => {
    const survivor = {
      id: 'ses-standing',
      binding: 'device-bound',
      createdAtMs: 2000,
      expiresAtMs: Date.now() + 3_600_000,
      connections: 2,
      survivedRevocation: true,
    };
    setBindingMock('GetAccessOverview', async () =>
      overview({
        devices: [{ ...PHONE, revokedAtMs: Date.now() - 3_600_000, sessions: [survivor] }],
      }),
    );
    const end = setBindingMock('RevokeAccessSession', async () => undefined);
    const { findByRole, findByTestId, findByText } = render(DevicesSection);

    const note = await findByTestId('revoked-device-standing');
    expect(note.textContent).toMatch(/still standing/);
    await findByText(/2 connections/);

    // And the way out is on the row: end the credential that survived.
    await fireEvent.click(await findByRole('button', { name: 'End' }));
    await fireEvent.click(await findByRole('button', { name: 'Confirm end' }));
    await waitFor(() => expect(end).toHaveBeenCalledWith('ses-standing'));
  });

  it('forgets a revoked device on the second click, never the first', async () => {
    setBindingMock('GetAccessOverview', async () =>
      overview({
        devices: [{ ...PHONE, revokedAtMs: Date.now() - 3_600_000, sessions: [] }],
      }),
    );
    const forget = setBindingMock('ForgetAccessDevice', async () => undefined);
    const { findByRole } = render(DevicesSection);

    // Arming only. Deleting a row is destructive, so it takes the same
    // two steps a revoke does.
    await fireEvent.click(await findByRole('button', { name: 'Forget' }));
    expect(forget).not.toHaveBeenCalled();
    await fireEvent.click(await findByRole('button', { name: 'Confirm forget' }));
    await waitFor(() => expect(forget).toHaveBeenCalledWith('dev-phone'));
  });

  it('allows an authorized connected window to manage the selected computer', async () => {
    setRunMode('client');
    const read = setBindingMock('GetAccessOverview', async () => overview());
    const { findByRole } = render(DevicesSection);
    expect(await findByRole('button', { name: 'Allow a device to connect' })).toBeVisible();
    await waitFor(() => expect(read).toHaveBeenCalledTimes(1));
  });

  it('refreshes reachability when a tailnet joins after the section mounted', async () => {
    setBindingMock('GetAccessOverview', async () => overview());
    let running = false;
    const network = setBindingMock('GetNetworkSettings', async () => ({
      bindAll: false, tailnet: { running, dnsName: 'ao.test.ts.net', https: true },
    }));
    const { findByRole, findByTestId, queryByText } = render(DevicesSection);
    await waitFor(() => expect(network).toHaveBeenCalled());
    running = true;
    await fireEvent.click(await findByRole('button', { name: /Allow a device to connect/i }));
    await fireEvent.click(within(await findByTestId('add-device-sheet')).getByRole('button', { name: /^Phone or tablet/ }));
    await findByRole('button', { name: /Phone or tablet/ });
    await waitFor(() => expect(network).toHaveBeenCalledTimes(2));
    expect(queryByText(/currently reaches this computer only/)).toBeNull();
  });
});

describe('<DevicesSection> pending-pairing poll', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetRunMode();
    setBindingMock('GetNetworkSettings', async () => ({ bindAll: false, url: '', token: '' }));
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => []);
  });

  afterEach(() => {
    __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null } as TransportStatusSnapshot);
    resetRunMode();
    vi.useRealTimers();
  });

  it('asks quietly: one request at a time, none while offline, and no toast for a tick that fails', async () => {
    const pending = overview({
      pendingPairings: [{ linkId: 'link-3', createdAtMs: 1000, expiresAtMs: Date.now() + 240_000, redeemed: false }],
    });
    const read = setBindingMock('GetAccessOverview', async () => pending);
    const toasts = getToasts().length;
    const view = render(DevicesSection);
    await vi.waitFor(() => expect(view.getByRole('button', { name: 'Cancel link' })).toBeTruthy());
    expect(read).toHaveBeenCalledTimes(1);

    let refuse!: (reason: Error) => void;
    read.mockImplementation(() => new Promise((_, reject) => { refuse = reject; }));
    await vi.advanceTimersByTimeAsync(3_000);
    expect(read).toHaveBeenCalledTimes(2);
    // In flight: the next tick joins nothing rather than stacking a request.
    await vi.advanceTimersByTimeAsync(3_000);
    expect(read).toHaveBeenCalledTimes(2);
    refuse(new Error('backend restarting'));
    await vi.advanceTimersByTimeAsync(0);
    expect(getToasts()).toHaveLength(toasts);

    // Offline: a tick asks nothing of a backend that cannot answer.
    __setTransportStatusForTest({ status: 'reconnecting', nextAttemptAt: null } as TransportStatusSnapshot);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(read).toHaveBeenCalledTimes(2);

    __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null } as TransportStatusSnapshot);
    read.mockImplementation(async () => pending);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(read).toHaveBeenCalledTimes(3);
  });
});
