// Settings → Updates, the supervised-machine cards. The section is a
// projection of the serviceUpdate store, so the cases drive that store
// through its own channels and assert what the card says at each phase.

import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import MachineUpdates from './MachineUpdates.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { REMOTE_BACKEND_UUID, stageBackend } from '../../../test/helpers/backends';
import { TransportError } from '../../transport/wsClient';
import { grantBackendScopes } from '../../../test/helpers/scopes';
import { SCOPES } from '../../transport/scopes';
import { takePinnedBackend } from '../../transport/backends';
import {
  initServiceUpdates,
  type ReleaseSummary,
  type ServiceUpdateStatus,
} from '../../stores/serviceUpdate.svelte';
import { getUpdateState } from '../../stores/updates.svelte';

function release(tag: string, overrides: Partial<ReleaseSummary> = {}): ReleaseSummary {
  return {
    tag,
    version: tag.replace(/^v/, ''),
    name: '',
    publishedAt: '',
    prerelease: false,
    isLatest: false,
    isCurrent: false,
    isOlder: false,
    ...overrides,
  } as ReleaseSummary;
}

async function openDisclosure(summary: HTMLElement): Promise<void> {
  const details = summary.closest('details') as HTMLDetailsElement;
  details.open = true;
  await fireEvent(details, new Event('toggle'));
}

function status(overrides: Partial<ServiceUpdateStatus> = {}): ServiceUpdateStatus {
  return {
    supervised: true,
    available: true,
    currentVersion: '1.2.0',
    phase: 'idle',
    ...overrides,
  } as ServiceUpdateStatus;
}

describe('<MachineUpdates>', () => {
  beforeEach(() => {
    // A phone or a browser: no in-app updater shows the page's own
    // computer, so its card is here. The desktop window's case sets it.
    getUpdateState().supported = false;
    initServiceUpdates();
  });

  it('lists a paired desktop beside a supervised host, in words true of both', async () => {
    stageBackend({ name: 'Studio Mac' });
    const { findAllByTestId, getByTestId } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ currentVersion: '1.2.0' }));
    emitWailsEvent(
      'service:update-status',
      status({ supervised: false, remoteUpdatable: true, currentVersion: '1.1.0' }),
      REMOTE_BACKEND_UUID,
    );
    const cards = await findAllByTestId('machine-update');
    expect(cards).toHaveLength(2);
    expect(cards[1].textContent).toContain('Studio Mac');
    expect(cards[1].textContent).toContain('Running 1.1.0');
    // The badge names what kind of computer it is; no copy says "service".
    expect(cards[0].textContent).toContain('Server');
    expect(cards[1].textContent).toContain('Desktop');
    expect(getByTestId('machine-updates').textContent).not.toContain('running as a service');
  });

  it('leaves the desktop’s own computer to the section above it, and lists the others', async () => {
    getUpdateState().supported = true;
    stageBackend({ name: 'Studio Mac' });
    const { findAllByTestId } = render(MachineUpdates);
    const desktop = status({ supervised: false, remoteUpdatable: true, latestVersion: '1.3.0', latestTag: 'v1.3.0' });
    emitWailsEvent('service:update-status', desktop);
    emitWailsEvent('service:update-status', desktop, REMOTE_BACKEND_UUID);
    const cards = await findAllByTestId('machine-update');
    expect(cards).toHaveLength(1);
    expect(cards[0].getAttribute('data-backend')).toBe('laptop');
  });

  it('lists a serve host’s own computer in its browser, where no in-app updater shows it', async () => {
    const { findAllByTestId } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ remoteUpdatable: true }));
    const cards = await findAllByTestId('machine-update');
    expect(cards).toHaveLength(1);
    expect(cards[0].getAttribute('data-backend')).toBe('');
  });

  it('explains why a staged update is waiting and keeps cancellation available', async () => {
    const { findByTestId, getByRole } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({
      phase: 'waiting', targetVersion: '1.3.0', cancelable: true,
      waitingFor: 'Waiting for workflows to finish…',
    }));
    const card = await findByTestId('machine-update');
    expect(card.textContent).toContain('Waiting for workflows to finish…');
    expect(getByRole('button', { name: 'Cancel update' })).toBeTruthy();
    expect(card.textContent).not.toContain('Up to date');
  });

  describe('Close terminals', () => {
    const terminalsWait = {
      phase: 'waiting', targetVersion: '1.3.0', cancelable: true,
      waitingFor: 'Close this computer’s terminals to finish the update.', waitingKind: 'terminals',
    };

    it('is offered beside Cancel update only for a wait on terminals alone', async () => {
      const view = render(MachineUpdates);
      emitWailsEvent('service:update-status', status({ ...terminalsWait, waitingKind: undefined, waitingFor: 'Waiting for workflows to finish…' }));
      await view.findByRole('button', { name: 'Cancel update' });
      expect(view.queryByRole('button', { name: 'Close terminals' })).toBeNull();
      // A computer that predates the kind words the wait without it.
      emitWailsEvent('service:update-status', status({ ...terminalsWait, waitingKind: undefined }));
      await waitFor(() => expect(view.getByText(terminalsWait.waitingFor)).toBeTruthy());
      expect(view.queryByRole('button', { name: 'Close terminals' })).toBeNull();
      expect(view.queryByTestId('close-terminals-impact')).toBeNull();
      emitWailsEvent('service:update-status', status(terminalsWait));
      await view.findByRole('button', { name: 'Close terminals' });
      expect(view.getByRole('button', { name: 'Cancel update' })).toBeTruthy();
      expect(view.getByTestId('close-terminals-impact').textContent?.trim())
        .toBe('Closes every open terminal on this computer and ends anything running in them.');
      emitWailsEvent('service:update-status', status({ phase: 'requested', targetVersion: '1.3.0' }));
      await waitFor(() => expect(view.queryByRole('button', { name: 'Close terminals' })).toBeNull());
    });

    it('closes that computer’s terminals, busy until answered, and shows a refusal', async () => {
      stageBackend({ name: 'Studio Mac' });
      await grantBackendScopes('laptop', SCOPES);
      let fail!: (err: Error) => void;
      const close = setBindingMock('CloseTerminalsForUpdate', () => {
        expect(takePinnedBackend()).toBe('laptop');
        return new Promise<number>((_, reject) => { fail = reject; });
      });
      const view = render(MachineUpdates);
      emitWailsEvent('service:update-status', status(terminalsWait), REMOTE_BACKEND_UUID);
      await fireEvent.click(await view.findByRole('button', { name: 'Close terminals' }));
      const busy = await view.findByRole('button', { name: 'Closing terminals…' }) as HTMLButtonElement;
      expect(busy.disabled).toBe(true);
      expect(close).toHaveBeenCalledOnce();
      fail(new Error('no update is waiting for this computer’s terminals to close'));
      await waitFor(() => expect(view.getByRole('alert').textContent).toContain('No update is waiting for this computer’s terminals to close.'));
      expect(view.getByRole('button', { name: 'Close terminals' })).toBeTruthy();
    });

    it('is hidden from a session that may not operate that computer’s terminals', async () => {
      stageBackend({ name: 'Studio Mac' });
      await grantBackendScopes('laptop', SCOPES.filter((scope) => scope !== 'terminal:operate'));
      const view = render(MachineUpdates);
      emitWailsEvent('service:update-status', status(terminalsWait), REMOTE_BACKEND_UUID);
      await view.findByRole('button', { name: 'Cancel update' });
      expect(view.queryByRole('button', { name: 'Close terminals' })).toBeNull();
    });
  });

  it('renders nothing until a machine reports a supervisor', async () => {
    const { container } = render(MachineUpdates);
    expect(container.textContent).toBe('');
    emitWailsEvent('service:update-status', status({ supervised: false }));
    await waitFor(() => expect(container.textContent).toBe(''));
  });

  it('names each supervised machine and what it runs', async () => {
    stageBackend({ name: 'Laptop' });
    const { findAllByTestId } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ currentVersion: '1.2.0' }));
    emitWailsEvent('service:update-status', status({ currentVersion: '1.1.0' }), REMOTE_BACKEND_UUID);
    const cards = await findAllByTestId('machine-update');
    expect(cards).toHaveLength(2);
    expect(cards[1].textContent).toContain('Laptop');
    expect(cards[1].textContent).toContain('Running 1.1.0');
    expect(cards[0].textContent).toContain('Running 1.2.0');
  });

  it('says why a supervised host cannot update, with no button', async () => {
    const { findByTestId } = render(MachineUpdates);
    emitWailsEvent(
      'service:update-status',
      status({
        available: false,
        latestVersion: '1.3.0',
        unavailable: 'This build has no release artifact a supervisor can stage.',
      }),
    );
    const card = await findByTestId('machine-update');
    expect(card.textContent).toContain('no release artifact');
    expect(card.querySelector('button')).toBeNull();
  });

  it('offers the newer release and sends its tag to that machine', async () => {
    stageBackend();
    const request = setBindingMock('RequestServiceUpdate', async () => undefined);
    const { findByText } = render(MachineUpdates);
    emitWailsEvent(
      'service:update-status',
      status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }),
      REMOTE_BACKEND_UUID,
    );
    await fireEvent.click(await findByText('Update to 1.3.0'));
    await waitFor(() => expect(request).toHaveBeenCalledWith('v1.3.0'));
  });

  it('follows the flow live and hides the picker while it runs', async () => {
    const { findByTestId, queryByText } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
    const card = await findByTestId('machine-update');
    expect(queryByText('Other versions')).not.toBeNull();

    emitWailsEvent(
      'service:update-status',
      status({ phase: 'downloading', targetTag: 'v1.3.0', written: 5 * 1024 * 1024, total: 10 * 1024 * 1024 }),
    );
    await waitFor(() => expect(card.textContent).toContain('Downloading…'));
    expect(card.textContent).toContain('5.0 / 10.0 MB');
    expect(queryByText('Other versions')).toBeNull();
    expect(queryByText('Update to 1.3.0')).toBeNull();

    emitWailsEvent(
      'service:update-status',
      status({ phase: 'requested', targetTag: 'v1.3.0', targetVersion: '1.3.0', updateId: 'u-1' }),
    );
    await waitFor(() => expect(card.textContent).toContain('Restarting into version 1.3.0…'));
  });

  it('falls back to the running version when a backend names no target', async () => {
    // A machine on a build older than this bundle publishes the outcome
    // without a target. The running version is then the closest true answer,
    // and it is better than a sentence with a hole in it.
    const { findByTestId } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ currentVersion: '1.3.0' }));
    emitWailsEvent('service:update-outcome', {
      updateId: 'u-3',
      outcome: 'rolled-back',
      version: '1.3.0',
    });
    const card = await findByTestId('machine-update');
    await waitFor(() =>
      expect(card.textContent).toContain(
        'The update to version 1.3.0 was rolled back. Running 1.3.0.',
      ),
    );
  });

  it('reports how the last update ended, and a flow that failed', async () => {
    const { findByTestId } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ currentVersion: '1.3.0' }));
    emitWailsEvent('service:update-outcome', { updateId: 'u-1', outcome: 'committed', version: '1.3.0' });
    const card = await findByTestId('machine-update');
    await waitFor(() => expect(card.textContent).toContain('Updated to version 1.3.0.'));

    // A rollback names TWO versions: 1.4.0 is what the update was aiming at
    // and 1.3.0 is what came back and is answering right now. Naming only the
    // running one told the person their old version was the one that failed.
    emitWailsEvent('service:update-outcome', {
      updateId: 'u-2',
      outcome: 'rolled-back',
      version: '1.3.0',
      target: '1.4.0',
      reason: 'The new version did not come up.',
    });
    await waitFor(() =>
      expect(card.textContent).toContain(
        'The update to version 1.4.0 was rolled back. Running 1.3.0. The new version did not come up.',
      ),
    );

    emitWailsEvent(
      'service:update-status',
      status({ phase: 'error', error: 'verify: not an Agent Overflow binary' }),
    );
    await waitFor(() => expect(card.textContent).toContain('verify: not an Agent Overflow binary'));
  });

  it('loads that machine’s releases when its picker opens', async () => {
    stageBackend();
    const list = setBindingMock('ListServiceReleases', async () => []);
    const { findAllByText } = render(MachineUpdates);
    emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
    const [summary] = await findAllByText('Other versions');
    const details = summary.closest('details') as HTMLDetailsElement;
    details.open = true;
    await fireEvent(details, new Event('toggle'));
    await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
  });
  it('checks that machine for updates on demand and offers what it found', async () => {
    stageBackend();
    let resolve!: (value: ServiceUpdateStatus) => void;
    const check = setBindingMock('CheckServiceUpdate', () => new Promise<ServiceUpdateStatus>((done) => { resolve = done; }));
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
    const button = await view.findByRole('button', { name: 'Check for updates' });
    await fireEvent.click(button);
    await waitFor(() => expect(check).toHaveBeenCalledOnce());
    const checking = await view.findByRole('button', { name: 'Checking…' }) as HTMLButtonElement;
    expect(checking.disabled).toBe(true);

    resolve(status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
    await view.findByRole('button', { name: 'Update to 1.3.0' });
    expect(view.queryByRole('button', { name: 'Check for updates' })).toBeNull();
    expect(view.getByTestId('machine-update').textContent).not.toContain('Up to date');
  });

  it('confirms a check that found nothing newer', async () => {
    setBindingMock('CheckServiceUpdate', async () => status());
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status());
    const card = await view.findByTestId('machine-update');
    expect(card.textContent).toContain('Up to date.');
    expect(card.textContent).not.toContain('Checked just now');
    await fireEvent.click(view.getByRole('button', { name: 'Check for updates' }));
    await waitFor(() => expect(card.textContent).toContain('Up to date. Checked just now.'));
  });

  it('says an update that never reached a trial did not apply', async () => {
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ currentVersion: '1.3.0' }));
    emitWailsEvent('service:update-outcome', {
      updateId: 'u-9', outcome: 'failed', version: '1.3.0', target: '1.4.0', reason: 'The snapshot failed.',
    });
    const card = await view.findByTestId('machine-update');
    await waitFor(() =>
      expect(card.textContent).toContain('The update to version 1.4.0 didn’t apply. Running 1.3.0. The snapshot failed.'),
    );
    expect(card.textContent).not.toContain('rolled back');
  });

  it('keeps Check for updates disabled while an update is in flight', async () => {
    const check = setBindingMock('CheckServiceUpdate', async () => status());
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ phase: 'staging', targetTag: 'v1.3.0' }));
    const button = await view.findByRole('button', { name: 'Check for updates' }) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    await fireEvent.click(button);
    expect(check).not.toHaveBeenCalled();
  });

  it('says why a check failed and keeps the button', async () => {
    setBindingMock('CheckServiceUpdate', async () => {
      throw new Error('checking for a newer release: feed unavailable');
    });
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status());
    await fireEvent.click(await view.findByRole('button', { name: 'Check for updates' }));
    await waitFor(() =>
      expect(view.getByTestId('machine-update').textContent).toContain('Couldn’t check for updates. Feed unavailable.'),
    );
    expect(view.getByRole('button', { name: 'Check for updates' })).toBeTruthy();
  });

  it('drops the button on a computer whose version cannot check on demand', async () => {
    setBindingMock('CheckServiceUpdate', async () => {
      throw new TransportError('method_not_found', 'This computer does not support this action.');
    });
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status());
    await fireEvent.click(await view.findByRole('button', { name: 'Check for updates' }));
    await waitFor(() => expect(view.queryByRole('button', { name: 'Check for updates' })).toBeNull());
    const card = view.getByTestId('machine-update');
    expect(card.textContent).toContain('checks for updates on its own');
    expect(card.textContent).not.toContain('method not registered');
  });

  it('loads the offered release’s notes only when they are opened', async () => {
    stageBackend();
    const list = setBindingMock('ListServiceReleases', async () => [
      release('v1.3.0', { isLatest: true, notes: '## Fixes\n- The thing' }),
      release('v1.2.0', { isCurrent: true }),
    ]);
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }), REMOTE_BACKEND_UUID);
    const summary = await view.findByText('Release notes for 1.3.0');
    expect(list).not.toHaveBeenCalled();

    await openDisclosure(summary);
    await waitFor(() => expect(list).toHaveBeenCalledOnce());
    const notes = await view.findByTestId('machine-update-notes');
    await waitFor(() => expect(notes.querySelector('pre')?.textContent).toBe('## Fixes\n- The thing'));
  });

  it('says so when the offered release has no notes, and when they cannot load', async () => {
    const list = setBindingMock('ListServiceReleases', async () => [release('v1.3.0', { isLatest: true })]);
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
    await openDisclosure(await view.findByText('Release notes for 1.3.0'));
    await view.findByText('No release notes were published for this version.');

    list.mockImplementation(async () => { throw new Error('list releases: feed unavailable'); });
    emitWailsEvent('service:update-status', status({ latestVersion: '1.4.0', latestTag: 'v1.4.0' }));
    await openDisclosure(await view.findByText('Release notes for 1.4.0'));
    const notes = view.getByTestId('machine-update-notes');
    await waitFor(() => expect(notes.textContent).toContain('Feed unavailable.'));
  });

  it('shows the picked version’s notes in the picker', async () => {
    setBindingMock('ListServiceReleases', async () => [
      release('v1.2.0', { isLatest: true, isCurrent: true }),
      release('v1.1.0', { isOlder: true, notes: 'The older notes' }),
    ]);
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status());
    await openDisclosure(await view.findByText('Other versions'));
    const select = await view.findByRole('combobox') as HTMLSelectElement;
    expect(view.queryByTestId('version-picker-notes')).toBeNull();
    await fireEvent.change(select, { target: { value: 'v1.1.0' } });
    const notes = await view.findByTestId('version-picker-notes');
    expect(notes.textContent).toContain('Release notes for v1.1.0');
    expect(notes.textContent).toContain('The older notes');
  });

  it('shows cancellation only while the selected host advertises it', async () => {
    const cancel = setBindingMock('CancelServiceUpdate', async () => {});
    setBindingMock('GetServiceUpdateStatus', async () => status({ phase: 'canceled' }));
    const view = render(MachineUpdates);
    emitWailsEvent('service:update-status', status({ phase: 'downloading' }));
    await waitFor(() => expect(view.getByTestId('machine-update-progress')).toBeTruthy());
    expect(view.queryByRole('button', { name: 'Cancel update' })).toBeNull();
    emitWailsEvent('service:update-status', status({ phase: 'downloading', cancelable: true }));
    await fireEvent.click(await view.findByRole('button', { name: 'Cancel update' }));
    await waitFor(() => expect(cancel).toHaveBeenCalledOnce());
    await waitFor(() => expect(view.getByText('Update canceled. This computer is still running 1.2.0.')).toBeTruthy());
    expect(view.queryByText('Up to date.')).toBeNull();
  });

});
