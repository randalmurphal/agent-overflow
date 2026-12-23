import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, waitFor, within } from '@testing-library/svelte';
import ComputerRow from './ComputerRow.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { REMOTE_BACKEND_UUID, stageBackend } from '../../../test/helpers/backends';
import { pairViewOnly, resetToLocalPage } from '../../../test/helpers/scopes';
import { attachedBackendEntry, setBackendNickname } from '../../stores/attachedBackends.svelte';
import { computerSSH, saveComputerSSH } from '../../stores/computerSSH.svelte';
import { initServiceUpdates, updatableMachines } from '../../stores/serviceUpdate.svelte';
import { getUpdateState } from '../../stores/updates.svelte';
import { takeRequestedComputerUpdates } from '../../stores/settingsOverlay.svelte';
import type { ServiceUpdateStatus } from '../../stores/bindings';
import {
  closeSettingsOverlay,
  getSettingsComputer,
  getSettingsSection,
  isSettingsOpen,
  openComputerConnectionDetails,
  openSettingsOverlay,
} from '../../stores/settingsOverlay.svelte';
import { detachBackend } from '../../transport/backends';

beforeEach(() => { resetToLocalPage(); });
afterEach(() => { cleanup(); closeSettingsOverlay(); resetToLocalPage(); });

function renderRow(props: Record<string, unknown> = {}) {
  const entry = attachedBackendEntry('laptop')!;
  return render(ComputerRow, { entry, testId: 'attached-system', ...props });
}

function toggle(view: ReturnType<typeof renderRow>): HTMLElement {
  return view.getByTestId('computer-row-toggle');
}

it('stays calm while connected: name, status and version, and nothing to do', async () => {
  stageBackend({ name: 'Laptop' });
  getUpdateState().supported = false;
  initServiceUpdates();
  const view = renderRow();
  emitWailsEvent('service:update-status', { supervised: false, remoteUpdatable: true, available: false, currentVersion: '1.2.0', phase: 'idle' } as ServiceUpdateStatus, REMOTE_BACKEND_UUID);
  await waitFor(() => expect(toggle(view)).toHaveTextContent('v1.2.0'));
  expect(toggle(view)).toHaveTextContent('Laptop');
  expect(view.getByTestId('computer-row-status')).toHaveTextContent('Connected');
  expect(toggle(view)).toHaveAttribute('aria-expanded', 'false');
  expect(view.queryByTestId('computer-row-body')).toBeNull();
  expect(view.queryByRole('button', { name: 'Check now' })).toBeNull();
  expect(view.queryByRole('button', { name: 'Start over SSH' })).toBeNull();
  expect(view.queryByTestId('computer-row-update')).toBeNull();
});

it('offers an available update, which opens Updates for that computer', async () => {
  stageBackend({ name: 'Laptop' });
  getUpdateState().supported = false;
  initServiceUpdates();
  const view = renderRow();
  emitWailsEvent('service:update-status', { supervised: true, available: true, currentVersion: '1.2.0', latestVersion: '1.3.0', phase: 'idle' } as ServiceUpdateStatus, REMOTE_BACKEND_UUID);
  const pill = await view.findByTestId('computer-row-update');
  expect(pill).toHaveTextContent('Update v1.3.0 →');
  // The pill says the newer version; the running one is not repeated.
  expect(toggle(view)).not.toHaveTextContent('1.2.0');
  await fireEvent.click(pill);
  expect(isSettingsOpen()).toBe(true);
  expect(getSettingsSection()).toBe('updates');
  expect(getSettingsComputer()).toBe('laptop');
  // The page it opens rings that computer's card, once.
  expect(takeRequestedComputerUpdates()).toBe('laptop');
  expect(takeRequestedComputerUpdates()).toBeNull();
});

it('answers for the computer this window runs on with its own updater', async () => {
  stageBackend({ name: 'Laptop' });
  const local = getUpdateState();
  local.supported = true;
  local.currentVersion = 'v2.0.0';
  local.latestVersion = '';
  const view = renderRow({ here: true });
  expect(toggle(view)).toHaveTextContent('v2.0.0');
  expect(view.getByTestId('computer-row-status')).toHaveTextContent('Connected · This computer');
  local.latestVersion = 'v2.1.0';
  expect(await view.findByTestId('computer-row-update')).toHaveTextContent('Update v2.1.0 →');
});

it('expands to the connection details, actions and Details, and collapses again', async () => {
  stageBackend({ status: 'reconnecting' });
  setBindingMock('ListBackends', async () => []);
  const onRemove = vi.fn();
  const view = renderRow({ removeLabel: 'Remove', onRemove });
  await fireEvent.click(toggle(view));
  expect(toggle(view)).toHaveAttribute('aria-expanded', 'true');
  const body = within(view.getByTestId('computer-row-body'));
  expect(body.getByTestId('computer-connection')).toBeInTheDocument();
  expect(body.getByRole('button', { name: 'Change address' })).toBeInTheDocument();
  // Remove is folded under More options, and its content mounts only open.
  expect(body.queryByRole('button', { name: 'Remove' })).toBeNull();
  await fireEvent.click(body.getByText('More options'));
  await fireEvent.click(await body.findByRole('button', { name: 'Remove' }));
  expect(onRemove).toHaveBeenCalledOnce();
  // The computer's own name is the row's title: not repeated.
  expect(body.queryByText('Device name')).toBeNull();

  await fireEvent.click(body.getByRole('button', { name: 'Access & network →' }));
  expect(getSettingsSection()).toBe('remote');
  expect(getSettingsComputer()).toBe('laptop');

  await fireEvent.click(toggle(view));
  expect(view.queryByTestId('computer-row-body')).toBeNull();
});

it('names the computer itself under More options once a nickname replaced it', async () => {
  stageBackend({ name: 'Laptop' });
  setBackendNickname('laptop', 'Work laptop');
  const view = renderRow();
  expect(view.getByTestId('computer-row-name')).toHaveTextContent('Work laptop');
  await fireEvent.click(toggle(view));
  await fireEvent.click(view.getByText('More options'));
  const name = (await view.findByText('Device name')).parentElement!;
  expect(name).toHaveTextContent('Laptop');
});

it('offers only an update Settings → Updates can install', async () => {
  stageBackend({ name: 'Laptop' });
  getUpdateState().supported = false;
  initServiceUpdates();
  const view = renderRow();
  // Neither supervised nor updatable over the wire: Updates has no card.
  emitWailsEvent('service:update-status', { supervised: false, remoteUpdatable: false, available: true, currentVersion: '1.2.0', latestVersion: '1.3.0', phase: 'idle' } as ServiceUpdateStatus, REMOTE_BACKEND_UUID);
  await waitFor(() => expect(toggle(view)).toHaveTextContent('v1.2.0'));
  expect(view.queryByTestId('computer-row-update')).toBeNull();
  emitWailsEvent('service:update-status', { supervised: false, remoteUpdatable: true, available: true, currentVersion: '1.2.0', latestVersion: '1.3.0', phase: 'idle' } as ServiceUpdateStatus, REMOTE_BACKEND_UUID);
  expect(await view.findByTestId('computer-row-update')).toHaveTextContent('Update v1.3.0 →');
  expect(updatableMachines(false)).toContain('laptop');
});

// On a phone the name needs the room: the offline row's action takes the
// pill's place, and the pill returns with the connection.
it('gives an offline row its action in place of the update pill', async () => {
  const remote = stageBackend({ name: 'Laptop', status: 'reconnecting' });
  getUpdateState().supported = false;
  initServiceUpdates();
  const view = renderRow();
  emitWailsEvent('service:update-status', { supervised: true, available: true, currentVersion: '1.2.0', latestVersion: '1.3.0', phase: 'idle' } as ServiceUpdateStatus, REMOTE_BACKEND_UUID);
  expect(await view.findByRole('button', { name: 'Check now' })).toBeInTheDocument();
  expect(view.queryByTestId('computer-row-update')).toBeNull();
  remote.setStatus('connected');
  expect(await view.findByTestId('computer-row-update')).toBeInTheDocument();
});

it.each(['unauthorized', 'pairing-required'] as const)('says a %s computer is not connected, and offers no check or start', async (refusal) => {
  stageBackend({ status: refusal });
  saveComputerSSH('laptop', { target: 'gpu', binary: 'agent-overflow' });
  const view = renderRow();
  expect(view.getByTestId('computer-row-status')).toHaveTextContent('Not connected');
  expect(view.queryByRole('button', { name: 'Check now' })).toBeNull();
  expect(view.queryByRole('button', { name: 'Start over SSH' })).toBeNull();
});

it('offers no Remove where the computer cannot be removed here', async () => {
  stageBackend();
  const view = renderRow({ here: true });
  await fireEvent.click(toggle(view));
  await fireEvent.click(view.getByText('More options'));
  await waitFor(() => expect((view.getByTestId('computer-row-details') as HTMLDetailsElement).open).toBe(true));
  expect(view.queryByRole('button', { name: 'Remove' })).toBeNull();
});

it('offers Check now on an offline row, which opens the details on the check', async () => {
  stageBackend({ status: 'reconnecting' });
  const checked = [{ endpoint: 'https://192.168.1.4:7777', kind: 'lan', original: true, inUse: true, outcome: 'timeout', checkedAtMs: Date.now() }];
  setBindingMock('ListBackends', async () => [{ id: 'laptop', backendId: 'laptop', name: 'Laptop', nickname: '', endpoint: '', lastReachedMs: 0, routes: checked }]);
  const check = setBindingMock('CheckBackendRoutes', async () => checked);
  const view = renderRow();
  expect(view.getByTestId('computer-row-status')).toHaveTextContent('Offline');
  await fireEvent.click(view.getByRole('button', { name: 'Check now' }));
  expect(check).toHaveBeenCalledWith('laptop');
  expect(toggle(view)).toHaveAttribute('aria-expanded', 'true');
  expect((view.getByTestId('computer-connection') as HTMLDetailsElement).open).toBe(true);
  await waitFor(() => expect(view.getByTestId('computer-route-outcome')).toHaveTextContent('Timed out'));
  // Expanded, the quick action is the details' own Check now.
  expect(view.getAllByRole('button', { name: 'Check now' })).toHaveLength(1);
  // Opening the row again by its toggle reads; it does not check again.
  await fireEvent.click(toggle(view));
  await fireEvent.click(toggle(view));
  expect((view.getByTestId('computer-connection') as HTMLDetailsElement).open).toBe(false);
  expect(check).toHaveBeenCalledOnce();
});

it('keeps a connecting row calm: no quick action until it is offline', async () => {
  const remote = stageBackend({ status: 'disconnected' });
  const view = renderRow();
  expect(view.getByTestId('computer-row-status')).toHaveTextContent('Connecting…');
  expect(view.queryByRole('button', { name: 'Check now' })).toBeNull();
  remote.setStatus('reconnecting');
  expect(await view.findByRole('button', { name: 'Check now' })).toBeInTheDocument();
});

it('starts a remembered offline computer over SSH without spending another pairing', async () => {
  const remote = stageBackend({ status: 'reconnecting' });
  const view = renderRow();
  expect(view.queryByText('Start over SSH')).toBeNull();
  saveComputerSSH('laptop', { target: 'gpu', binary: '/opt/ao' });
  const start = setBindingMock('StartSSHComputer', async () => {});
  // SSH is the action that helps; Check now gives way to it.
  const button = await view.findByRole('button', { name: 'Start over SSH' });
  expect(view.queryByRole('button', { name: 'Check now' })).toBeNull();
  await fireEvent.click(button);
  await waitFor(() => expect(start).toHaveBeenCalledWith({ target: 'gpu', binary: '/opt/ao' }));
  remote.setStatus('connected');
  await waitFor(() => expect(view.queryByText('Start over SSH')).toBeNull());
});

it('keeps desktop SSH and connection checks unavailable to a paired frontend', async () => {
  stageBackend({ status: 'reconnecting' });
  saveComputerSSH('laptop', { target: 'gpu', binary: 'agent-overflow' });
  await pairViewOnly();
  const view = renderRow();
  expect(view.queryByText('Start over SSH')).toBeNull();
  expect(view.queryByText('Check now')).toBeNull();
});

it('forgets the SSH alias when the computer is removed', () => {
  stageBackend();
  saveComputerSSH('laptop', { target: 'gpu', binary: 'agent-overflow' });
  detachBackend('laptop');
  expect(computerSSH('laptop')).toBeUndefined();
});

it('opens for a deep link and brings itself into view, and the person’s collapse holds', async () => {
  stageBackend();
  const scroll = vi.spyOn(Element.prototype, 'scrollIntoView');
  try {
    openSettingsOverlay('systems', 'laptop');
    const view = renderRow();
    expect(toggle(view)).toHaveAttribute('aria-expanded', 'true');
    expect(scroll).toHaveBeenCalledWith({ block: 'nearest' });
    await fireEvent.click(toggle(view));
    expect(toggle(view)).toHaveAttribute('aria-expanded', 'false');
    // Another computer asked for, then this one again: it opens again.
    openSettingsOverlay('systems', 'other');
    openSettingsOverlay('systems', 'laptop');
    await waitFor(() => expect(toggle(view)).toHaveAttribute('aria-expanded', 'true'));
  } finally {
    scroll.mockRestore();
  }
});

it('stays collapsed when another computer is asked for', () => {
  stageBackend();
  openSettingsOverlay('systems', 'other');
  const view = renderRow();
  expect(toggle(view)).toHaveAttribute('aria-expanded', 'false');
});

it('opens and loads the connection details the offline strip asked for', async () => {
  stageBackend({ status: 'reconnecting' });
  const list = setBindingMock('ListBackends', async () => []);
  openComputerConnectionDetails('laptop');
  const view = renderRow();
  expect(toggle(view)).toHaveAttribute('aria-expanded', 'true');
  expect((view.getByTestId('computer-connection') as HTMLDetailsElement).open).toBe(true);
  await waitFor(() => expect(list).toHaveBeenCalled());
});
