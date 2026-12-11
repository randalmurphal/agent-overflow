// The per-machine update store: one box per attached backend, fed by the
// status and outcome channels keyed on the frame's origin, read on every
// hello the session holds `access:admin` for, and the request that the
// backend answers with frames rather than a return value.

import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { getBindingMock, setBindingMock } from '../../test/mocks/bindings-app';
import {
  emitWailsEvent,
  wailsListenerCount,
} from '../../test/mocks/wailsio-runtime';
import {
  grantBackendScopes,
  pairViewOnly,
  pairWithScopes,
  resetToLocalPage,
  revokeBackendScopes,
} from '../../test/helpers/scopes';
import {
  REMOTE_BACKEND_UUID,
  resetStagedBackends,
  stageBackend,
} from '../../test/helpers/backends';
import { SCOPES } from '../transport/scopes';
import { takePinnedBackend } from '../transport/backends';
import { HOME_BACKEND } from '../transport/backendKey';
import {
  checkServiceUpdate,
  hasPendingServiceUpdate,
  initServiceUpdates,
  isServiceUpdateInFlight,
  loadMachineUpdate,
  loadServiceReleaseNotes,
  loadServiceReleases,
  machineUpdate,
  requestServiceUpdate,
  updatableMachines,
  type ReleaseSummary,
  type ServiceUpdateStatus,
} from './serviceUpdate.svelte';
import {
  canCloseTerminalsForUpdate,
  canInstallSelectedRelease,
  cancelServiceUpdate,
  closeTerminalsForUpdate,
  selectServiceRelease,
} from './serviceUpdateActions';
import { TransportError } from '../transport/wsClient';

function status(overrides: Partial<ServiceUpdateStatus> = {}): ServiceUpdateStatus {
  return {
    supervised: true,
    available: true,
    currentVersion: '1.2.0',
    phase: 'idle',
    ...overrides,
  } as ServiceUpdateStatus;
}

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

const tick = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

const LAPTOP_HELLO = {
  protocolVersion: PROTOCOL_VERSION,
  capabilities: [],
  backendId: REMOTE_BACKEND_UUID,
  backendName: 'laptop',
  serverTimeMs: 0,
  clockSkewMs: 0,
  bundleId: '',
} as never;

describe('serviceUpdate store', () => {
  beforeEach(() => {
    resetToLocalPage();
  });

  afterEach(() => {
    revokeBackendScopes('laptop');
    resetToLocalPage();
  });

  describe('the passive load', () => {
    it('reads the status on the owner’s own screen and keeps it per machine', async () => {
      const read = setBindingMock('GetServiceUpdateStatus', async () => status());
      await loadMachineUpdate(HOME_BACKEND);
      expect(read).toHaveBeenCalledTimes(1);
      expect(machineUpdate(HOME_BACKEND).status?.currentVersion).toBe('1.2.0');
      expect(machineUpdate('laptop').status).toBeNull();
    });

    it('issues nothing from a view-only session', async () => {
      const read = setBindingMock('GetServiceUpdateStatus', async () => status());
      await pairViewOnly();
      await loadMachineUpdate(HOME_BACKEND);
      expect(read).not.toHaveBeenCalled();
      expect(machineUpdate(HOME_BACKEND).status).toBeNull();
      expect(machineUpdate(HOME_BACKEND).loadError).toBe('');
    });

    it('reads it for a device paired with full access, which holds the scope', async () => {
      const read = setBindingMock('GetServiceUpdateStatus', async () => status());
      await pairWithScopes(SCOPES);
      await loadMachineUpdate(HOME_BACKEND);
      expect(read).toHaveBeenCalledTimes(1);
    });

    it('is silent on a scope refusal, and loud on any other failure', async () => {
      setBindingMock('GetServiceUpdateStatus', async () => {
        throw new TransportError('scope_required', 'access:admin required', { scope: 'access:admin' });
      });
      await loadMachineUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).loadError).toBe('');

      setBindingMock('GetServiceUpdateStatus', async () => {
        throw new Error('socket closed');
      });
      await loadMachineUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).loadError).toBe('Socket closed.');
    });
  });

  describe('the channels', () => {
    it('keys a status frame by the backend it arrived from', () => {
      initServiceUpdates();
      stageBackend();
      emitWailsEvent('service:update-status', status({ currentVersion: '1.2.0' }));
      emitWailsEvent(
        'service:update-status',
        status({ currentVersion: '1.1.0', phase: 'downloading', written: 10, total: 100 }),
        REMOTE_BACKEND_UUID,
      );
      expect(machineUpdate(HOME_BACKEND).status?.currentVersion).toBe('1.2.0');
      expect(machineUpdate(HOME_BACKEND).status?.phase).toBe('idle');
      expect(machineUpdate('laptop').status?.phase).toBe('downloading');
      expect(machineUpdate('laptop').status?.written).toBe(10);
    });

    it('replaces the status wholesale rather than merging fields', () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ phase: 'downloading', written: 10, total: 100 }));
      emitWailsEvent('service:update-status', status({ phase: 'idle' }));
      expect(machineUpdate(HOME_BACKEND).status?.written).toBeUndefined();
    });

    it('keeps the outcome beside the status, keyed the same way', () => {
      initServiceUpdates();
      emitWailsEvent(
        'service:update-outcome',
        { updateId: 'u-1', outcome: 'rolled-back', version: '1.3.0', reason: 'health check failed' },
        REMOTE_BACKEND_UUID,
      );
      // An unknown origin keys to home, so the frame above lands on the
      // laptop only once the laptop is attached.
      expect(machineUpdate(HOME_BACKEND).outcome?.updateId).toBe('u-1');
    });

    it('subscribes once and tears down', () => {
      const stop = initServiceUpdates();
      initServiceUpdates();
      expect(wailsListenerCount('service:update-status')).toBe(1);
      expect(wailsListenerCount('service:update-outcome')).toBe(1);
      stop();
      expect(wailsListenerCount('service:update-status')).toBe(0);
      expect(wailsListenerCount('service:update-outcome')).toBe(0);
    });
  });

  describe('the hello edge', () => {
    it('reads every attached machine on init and again on each hello', async () => {
      const read = setBindingMock('GetServiceUpdateStatus', async () => status());
      // The laptop is attached with an admin grant; the load asks for it
      // before it fires, so a machine attached view-only is never read.
      const laptop = stageBackend({ hello: LAPTOP_HELLO });
      await grantBackendScopes('laptop', SCOPES);
      initServiceUpdates();
      await tick();
      // Home has said nothing in this fixture (null hello), so only the
      // laptop, which has, is read at init.
      expect(read).toHaveBeenCalledTimes(1);
      laptop.setHello(null);
      laptop.setHello(LAPTOP_HELLO);
      await tick();
      expect(read).toHaveBeenCalledTimes(2);
    });

    it('reads nothing off a machine attached without the grant', async () => {
      const read = setBindingMock('GetServiceUpdateStatus', async () => status());
      stageBackend({ hello: LAPTOP_HELLO });
      initServiceUpdates();
      await tick();
      expect(read).not.toHaveBeenCalled();
      expect(machineUpdate('laptop').status).toBeNull();
    });

    it('keeps a machine’s box through a dropped socket, and forgets it on detach', async () => {
      setBindingMock('GetServiceUpdateStatus', async () => status({ phase: 'requested' }));
      const laptop = stageBackend({ hello: LAPTOP_HELLO });
      await grantBackendScopes('laptop', SCOPES);
      initServiceUpdates();
      await tick();
      expect(machineUpdate('laptop').status?.phase).toBe('requested');
      laptop.setHello(null);
      expect(machineUpdate('laptop').status?.phase).toBe('requested');
      resetStagedBackends();
      expect(machineUpdate('laptop').status).toBeNull();
    });
  });

  describe('the derived answers', () => {
    it('lists the attached machines whose backend reports a supervisor', () => {
      initServiceUpdates();
      stageBackend();
      expect(updatableMachines(false)).toEqual([]);
      emitWailsEvent('service:update-status', status({ supervised: false }));
      emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
      expect(updatableMachines(false)).toEqual(['laptop']);
    });

    it('lists a paired desktop beside a supervised host, and the page’s own computer only where the local updater does not show it', () => {
      initServiceUpdates();
      stageBackend();
      const desktop = status({ supervised: false, remoteUpdatable: true });
      emitWailsEvent('service:update-status', desktop);
      emitWailsEvent('service:update-status', status({ remoteUpdatable: true }), REMOTE_BACKEND_UUID);
      // A phone or a browser: every paired computer, its home included.
      expect(updatableMachines(false)).toEqual([HOME_BACKEND, 'laptop']);
      // The desktop's own window: its own computer is the section above.
      expect(updatableMachines(true)).toEqual(['laptop']);
    });

    it('lights the badge only for a remote-updatable machine with a newer release', () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ supervised: false, latestVersion: '9.0.0' }));
      expect(hasPendingServiceUpdate(false)).toBe(false);
      emitWailsEvent('service:update-status', status({ latestVersion: '' }));
      expect(hasPendingServiceUpdate(false)).toBe(false);
      emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      expect(hasPendingServiceUpdate(false)).toBe(true);
    });

    it('lights the badge for a paired desktop, and leaves the page’s own computer to the local updater', () => {
      initServiceUpdates();
      stageBackend();
      const offer = { supervised: false, remoteUpdatable: true, latestVersion: '1.3.0', latestTag: 'v1.3.0' };
      emitWailsEvent('service:update-status', status(offer));
      expect(hasPendingServiceUpdate(false)).toBe(true);
      expect(hasPendingServiceUpdate(true)).toBe(false);
      emitWailsEvent('service:update-status', status(offer), REMOTE_BACKEND_UUID);
      expect(hasPendingServiceUpdate(true)).toBe(true);
    });

    it('names the in-flight phases', () => {
      for (const p of ['resolving', 'downloading', 'verifying', 'staging', 'requested']) {
        expect(isServiceUpdateInFlight(p)).toBe(true);
      }
      for (const p of ['idle', 'error', '']) expect(isServiceUpdateInFlight(p)).toBe(false);
    });
  });

  describe('requesting', () => {
    it('sends the tag to that machine, clears the last outcome, and lets the frames drive the phase', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ latestTag: 'v1.3.0', latestVersion: '1.3.0' }));
      emitWailsEvent('service:update-outcome', { updateId: 'u-0', outcome: 'committed', version: '1.2.0' });
      const request = setBindingMock('RequestServiceUpdate', async () => undefined);
      const p = requestServiceUpdate(HOME_BACKEND, 'v1.3.0');
      expect(machineUpdate(HOME_BACKEND).requesting).toBe(true);
      expect(machineUpdate(HOME_BACKEND).outcome).toBeNull();
      await p;
      expect(request).toHaveBeenCalledWith('v1.3.0');
      // The return value says nothing; the first frame does.
      expect(machineUpdate(HOME_BACKEND).requesting).toBe(true);
      emitWailsEvent('service:update-status', status({ phase: 'resolving', targetTag: 'v1.3.0' }));
      expect(machineUpdate(HOME_BACKEND).requesting).toBe(false);
      expect(machineUpdate(HOME_BACKEND).status?.phase).toBe('resolving');
    });

    it('shows a refusal and does not double-fire while a flow is on', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status());
      const request = setBindingMock('RequestServiceUpdate', async () => {
        throw new Error('a trial boot is already mid-update');
      });
      await requestServiceUpdate(HOME_BACKEND, 'v1.3.0');
      expect(machineUpdate(HOME_BACKEND).requesting).toBe(false);
      expect(machineUpdate(HOME_BACKEND).requestError).toBe('A trial boot is already mid-update.');

      emitWailsEvent('service:update-status', status({ phase: 'downloading' }));
      await requestServiceUpdate(HOME_BACKEND, 'v1.3.0');
      expect(request).toHaveBeenCalledTimes(1);
    });
  });

  describe('Check for updates', () => {
    it('runs on the captured computer and shows the release it found', async () => {
      stageBackend();
      await grantBackendScopes('laptop', SCOPES);
      initServiceUpdates();
      emitWailsEvent('service:update-status', status(), REMOTE_BACKEND_UUID);
      const check = setBindingMock('CheckServiceUpdate', async () => {
        expect(takePinnedBackend()).toBe('laptop');
        expect(machineUpdate('laptop').checking).toBe(true);
        return status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' });
      });
      await checkServiceUpdate('laptop');
      expect(check).toHaveBeenCalledOnce();
      expect(machineUpdate('laptop').status?.latestVersion).toBe('1.3.0');
      expect(machineUpdate('laptop').checking).toBe(false);
      expect(hasPendingServiceUpdate(true)).toBe(true);
      expect(machineUpdate(HOME_BACKEND).status).toBeNull();
    });

    it('does not check while an update is in flight or a check is running', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ phase: 'downloading' }));
      const check = setBindingMock('CheckServiceUpdate', async () => status());
      await checkServiceUpdate(HOME_BACKEND);
      expect(check).not.toHaveBeenCalled();

      emitWailsEvent('service:update-status', status());
      let resolve!: (value: ServiceUpdateStatus) => void;
      check.mockImplementation(() => new Promise<ServiceUpdateStatus>((done) => { resolve = done; }));
      const first = checkServiceUpdate(HOME_BACKEND);
      await checkServiceUpdate(HOME_BACKEND);
      expect(check).toHaveBeenCalledOnce();
      resolve(status());
      await first;
      expect(machineUpdate(HOME_BACKEND).checking).toBe(false);
    });

    it('keeps a frame that landed during the check over its older answer', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status());
      let resolve!: (value: ServiceUpdateStatus) => void;
      setBindingMock('CheckServiceUpdate', () => new Promise<ServiceUpdateStatus>((done) => { resolve = done; }));
      const checking = checkServiceUpdate(HOME_BACKEND);
      emitWailsEvent('service:update-status', status({ latestVersion: '1.4.0', latestTag: 'v1.4.0' }));
      resolve(status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      await checking;
      expect(machineUpdate(HOME_BACKEND).status?.latestVersion).toBe('1.4.0');
    });

    it('shows why a check failed, and clears it on the next one', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      const check = setBindingMock('CheckServiceUpdate', async () => {
        throw new Error('checking for a newer release: feed unavailable');
      });
      await checkServiceUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).checkError).toBe('Feed unavailable.');
      expect(machineUpdate(HOME_BACKEND).status?.latestVersion).toBe('1.3.0');
      expect(machineUpdate(HOME_BACKEND).checking).toBe(false);

      check.mockImplementation(async () => status());
      await checkServiceUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).checkError).toBe('');

      // The hourly check publishing a different offer supersedes a failed one.
      check.mockImplementation(async () => { throw new Error('feed unavailable'); });
      await checkServiceUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).checkError).toBe('Feed unavailable.');
      emitWailsEvent('service:update-status', status({ phase: 'staging' }));
      expect(machineUpdate(HOME_BACKEND).checkError).toBe('Feed unavailable.');
      emitWailsEvent('service:update-status', status({ latestVersion: '1.4.0', latestTag: 'v1.4.0' }));
      expect(machineUpdate(HOME_BACKEND).checkError).toBe('');
    });

    it('stands down on a computer whose version has no manual check, until it runs another version', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ currentVersion: '1.2.0' }));
      const check = setBindingMock('CheckServiceUpdate', async () => {
        throw new TransportError('method_not_found', 'This computer does not support this action.');
      });
      await checkServiceUpdate(HOME_BACKEND);
      expect(check).toHaveBeenCalledOnce();
      expect(machineUpdate(HOME_BACKEND).checkUnavailable).toBe(true);
      expect(machineUpdate(HOME_BACKEND).checkError).toBe('');
      expect(machineUpdate(HOME_BACKEND).checking).toBe(false);

      emitWailsEvent('service:update-status', status({ currentVersion: '1.2.0', phase: 'error' }));
      expect(machineUpdate(HOME_BACKEND).checkUnavailable).toBe(true);
      emitWailsEvent('service:update-status', status({ currentVersion: '1.3.0' }));
      expect(machineUpdate(HOME_BACKEND).checkUnavailable).toBe(false);
    });

    it('relists an open picker when the check finds a release it does not hold', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status());
      const list = setBindingMock('ListServiceReleases', async () => [release('v1.2.0', { isCurrent: true, isLatest: true })]);
      await loadServiceReleases(HOME_BACKEND);
      list.mockImplementation(async () => [
        release('v1.3.0', { isLatest: true, notes: 'New things' }),
        release('v1.2.0', { isCurrent: true }),
      ]);
      setBindingMock('CheckServiceUpdate', async () => status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      await checkServiceUpdate(HOME_BACKEND);
      await tick();
      expect(list).toHaveBeenCalledTimes(2);
      expect(machineUpdate(HOME_BACKEND).releases.map((r) => r.tag)).toEqual(['v1.3.0', 'v1.2.0']);

      // A check that finds the same release lists nothing again.
      await checkServiceUpdate(HOME_BACKEND);
      await tick();
      expect(list).toHaveBeenCalledTimes(2);
    });

    it('relists an opened listing when a pushed frame changes the offer', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status());
      const list = setBindingMock('ListServiceReleases', async () => [release('v1.2.0', { isCurrent: true, isLatest: true })]);
      // Never opened: the frame loads nothing.
      emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      expect(list).not.toHaveBeenCalled();

      await loadServiceReleases(HOME_BACKEND);
      list.mockImplementation(async () => [
        release('v1.4.0', { isLatest: true, notes: 'Newest' }),
        release('v1.2.0', { isCurrent: true }),
      ]);
      emitWailsEvent('service:update-status', status({ latestVersion: '1.4.0', latestTag: 'v1.4.0' }));
      expect(machineUpdate(HOME_BACKEND).releasesLoading).toBe(true);
      await tick();
      expect(list).toHaveBeenCalledTimes(2);
      expect(machineUpdate(HOME_BACKEND).releases[0].notes).toBe('Newest');

      // A phase frame with the same offer lists nothing again.
      emitWailsEvent('service:update-status', status({ latestVersion: '1.4.0', latestTag: 'v1.4.0', phase: 'error' }));
      await tick();
      expect(list).toHaveBeenCalledTimes(2);
    });

    it('says a check found nothing newer until the next check or a different offer', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status());
      const check = setBindingMock('CheckServiceUpdate', async () => status());
      await checkServiceUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).checkedUpToDate).toBe(true);
      emitWailsEvent('service:update-status', status({ phase: 'error' }));
      expect(machineUpdate(HOME_BACKEND).checkedUpToDate).toBe(true);
      emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      expect(machineUpdate(HOME_BACKEND).checkedUpToDate).toBe(false);

      check.mockImplementation(async () => status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      await checkServiceUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).checkedUpToDate).toBe(false);

      check.mockImplementation(async () => { throw new Error('feed unavailable'); });
      emitWailsEvent('service:update-status', status());
      await checkServiceUpdate(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).checkedUpToDate).toBe(false);
    });
  });

  describe('release notes', () => {
    it('load with the listing on demand, once while it holds the release', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ latestVersion: '1.3.0', latestTag: 'v1.3.0' }));
      const list = setBindingMock('ListServiceReleases', async () => [
        release('v1.3.0', { isLatest: true, notes: 'Fixes the thing' }),
      ]);
      expect(list).not.toHaveBeenCalled();
      loadServiceReleaseNotes(HOME_BACKEND, 'v1.3.0');
      loadServiceReleaseNotes(HOME_BACKEND, 'v1.3.0');
      await tick();
      expect(list).toHaveBeenCalledOnce();
      expect(machineUpdate(HOME_BACKEND).releases[0].notes).toBe('Fixes the thing');
      loadServiceReleaseNotes(HOME_BACKEND, 'v1.3.0');
      await tick();
      expect(list).toHaveBeenCalledOnce();
    });

    it('drop with the listing when the machine runs another version', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ currentVersion: '1.2.0' }));
      setBindingMock('ListServiceReleases', async () => [release('v1.3.0', { isLatest: true, notes: 'n' })]);
      await loadServiceReleases(HOME_BACKEND);
      emitWailsEvent('service:update-status', status({ currentVersion: '1.2.0', phase: 'staging' }));
      expect(machineUpdate(HOME_BACKEND).releasesLoaded).toBe(true);
      emitWailsEvent('service:update-status', status({ currentVersion: '1.3.0' }));
      expect(machineUpdate(HOME_BACKEND).releasesLoaded).toBe(false);
      expect(machineUpdate(HOME_BACKEND).releases).toEqual([]);
      expect(machineUpdate(HOME_BACKEND).selectedTag).toBe('');
    });
  });

  describe('the release picker', () => {
    it('loads per machine, defaults to the latest stable, and keeps a listed pick', async () => {
      setBindingMock('ListServiceReleases', async () => [
        release('v1.3.0', { isLatest: true }),
        release('v1.2.0', { isCurrent: true }),
        release('v1.1.0', { isOlder: true }),
      ]);
      await loadServiceReleases(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).releasesLoaded).toBe(true);
      expect(machineUpdate(HOME_BACKEND).selectedTag).toBe('v1.3.0');
      expect(machineUpdate('laptop').releasesLoaded).toBe(false);

      selectServiceRelease(HOME_BACKEND, 'v1.1.0');
      await loadServiceReleases(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).selectedTag).toBe('v1.1.0');
      expect(getBindingMock('ListServiceReleases')).toHaveBeenCalledTimes(2);
    });

    it('allows Install for a listed non-current release while nothing is in flight', async () => {
      initServiceUpdates();
      emitWailsEvent('service:update-status', status());
      setBindingMock('ListServiceReleases', async () => [
        release('v1.2.0', { isCurrent: true, isLatest: true }),
        release('v1.1.0', { isOlder: true }),
      ]);
      await loadServiceReleases(HOME_BACKEND);
      expect(canInstallSelectedRelease(HOME_BACKEND)).toBe(false);
      selectServiceRelease(HOME_BACKEND, 'v1.1.0');
      expect(canInstallSelectedRelease(HOME_BACKEND)).toBe(true);
      emitWailsEvent('service:update-status', status({ phase: 'staging' }));
      expect(canInstallSelectedRelease(HOME_BACKEND)).toBe(false);
    });

    it('reports a failed list', async () => {
      setBindingMock('ListServiceReleases', async () => {
        throw new Error('release feed unreachable');
      });
      await loadServiceReleases(HOME_BACKEND);
      expect(machineUpdate(HOME_BACKEND).releasesError).toBe('Release feed unreachable.');
      expect(machineUpdate(HOME_BACKEND).releasesLoading).toBe(false);
    });
  });
  it('does not offer cancellation to a host that did not advertise it', async () => {
    const cancel = setBindingMock('CancelServiceUpdate', async () => {});
    initServiceUpdates();
    emitWailsEvent('service:update-status', status({ phase: 'downloading' }));
    await cancelServiceUpdate(HOME_BACKEND);
    expect(cancel).not.toHaveBeenCalled();
  });

  it('cancels on the captured computer and refreshes its resulting state', async () => {
    stageBackend();
    await grantBackendScopes('laptop', SCOPES);
    initServiceUpdates();
    emitWailsEvent('service:update-status', status({ phase: 'downloading', cancelable: true }), REMOTE_BACKEND_UUID);
    const cancel = setBindingMock('CancelServiceUpdate', async () => { expect(takePinnedBackend()).toBe('laptop'); });
    setBindingMock('GetServiceUpdateStatus', async () => { expect(takePinnedBackend()).toBe('laptop'); return status({ phase: 'canceled' }); });
    await cancelServiceUpdate('laptop');
    expect(cancel).toHaveBeenCalledOnce();
    expect(machineUpdate('laptop').status?.phase).toBe('canceled');
    expect(machineUpdate('laptop').canceling).toBe(false);
  });

  describe('Close terminals', () => {
    const terminalsWait = { phase: 'waiting', waitingFor: 'Close this computer’s terminals to finish the update.', waitingKind: 'terminals' };

    it('is offered only for a wait on terminals alone, with both grants on that computer', async () => {
      stageBackend();
      await grantBackendScopes('laptop', SCOPES);
      initServiceUpdates();
      emitWailsEvent('service:update-status', status({ phase: 'waiting', waitingFor: 'Waiting for workflows to finish…' }), REMOTE_BACKEND_UUID);
      expect(canCloseTerminalsForUpdate('laptop')).toBe(false);
      emitWailsEvent('service:update-status', status(terminalsWait), REMOTE_BACKEND_UUID);
      expect(canCloseTerminalsForUpdate('laptop')).toBe(true);
      // A computer that predates the kind words the same wait without it.
      emitWailsEvent('service:update-status', status({ ...terminalsWait, waitingKind: undefined }), REMOTE_BACKEND_UUID);
      expect(canCloseTerminalsForUpdate('laptop')).toBe(false);
      emitWailsEvent('service:update-status', status({ ...terminalsWait, phase: 'requested' }), REMOTE_BACKEND_UUID);
      expect(canCloseTerminalsForUpdate('laptop')).toBe(false);

      emitWailsEvent('service:update-status', status(terminalsWait), REMOTE_BACKEND_UUID);
      await grantBackendScopes('laptop', SCOPES.filter((scope) => scope !== 'terminal:operate'));
      expect(canCloseTerminalsForUpdate('laptop')).toBe(false);
      await grantBackendScopes('laptop', SCOPES.filter((scope) => scope !== 'access:admin'));
      expect(canCloseTerminalsForUpdate('laptop')).toBe(false);
    });

    it('closes them on the captured computer and shows it busy until answered', async () => {
      stageBackend();
      await grantBackendScopes('laptop', SCOPES);
      initServiceUpdates();
      emitWailsEvent('service:update-status', status(terminalsWait), REMOTE_BACKEND_UUID);
      let answer!: (closed: number) => void;
      const close = setBindingMock('CloseTerminalsForUpdate', () => {
        expect(takePinnedBackend()).toBe('laptop');
        return new Promise<number>((done) => { answer = done; });
      });
      const closing = closeTerminalsForUpdate('laptop');
      expect(machineUpdate('laptop').closingTerminals).toBe(true);
      // A second press while the first is out sends nothing.
      await closeTerminalsForUpdate('laptop');
      expect(close).toHaveBeenCalledOnce();
      answer(2);
      await closing;
      expect(machineUpdate('laptop').closingTerminals).toBe(false);
      expect(machineUpdate('laptop').requestError).toBe('');
    });

    it('shows a refusal and sends nothing when not offered', async () => {
      stageBackend();
      await grantBackendScopes('laptop', SCOPES);
      initServiceUpdates();
      const close = setBindingMock('CloseTerminalsForUpdate', async () => {
        throw new Error('no update is waiting for this computer’s terminals to close');
      });
      emitWailsEvent('service:update-status', status({ phase: 'waiting', waitingFor: 'Waiting for turns and queued work to finish…' }), REMOTE_BACKEND_UUID);
      await closeTerminalsForUpdate('laptop');
      expect(close).not.toHaveBeenCalled();

      emitWailsEvent('service:update-status', status(terminalsWait), REMOTE_BACKEND_UUID);
      await closeTerminalsForUpdate('laptop');
      expect(close).toHaveBeenCalledOnce();
      expect(machineUpdate('laptop').requestError).toBe('No update is waiting for this computer’s terminals to close.');
      expect(machineUpdate('laptop').closingTerminals).toBe(false);
    });
  });

  it('does not let an older status read undo a live update transition', async () => {
    initServiceUpdates();
    let resolve!: (value: ServiceUpdateStatus) => void;
    setBindingMock('GetServiceUpdateStatus', () => new Promise<ServiceUpdateStatus>((done) => { resolve = done; }));
    const reading = loadMachineUpdate(HOME_BACKEND);
    emitWailsEvent('service:update-status', status({ phase: 'requested' }));
    resolve(status({ phase: 'idle' }));
    await reading;
    expect(machineUpdate(HOME_BACKEND).status?.phase).toBe('requested');
  });

  it('refreshes after reconnect even when the hello metadata is identical', async () => {
    const laptop = stageBackend({ hello: LAPTOP_HELLO });
    await grantBackendScopes('laptop', SCOPES);
    const read = setBindingMock('GetServiceUpdateStatus', async () => status());
    initServiceUpdates();
    await tick();
    expect(read).toHaveBeenCalledTimes(1);
    laptop.setStatus('reconnecting');
    laptop.setStatus('connected');
    laptop.setHello(LAPTOP_HELLO);
    await tick();
    expect(read).toHaveBeenCalledTimes(2);
  });

  it('reconciles unseen lastOutcome from a status push cancelling an in-flight pull and after restart while requesting', async () => {
    const oldVerdict = { updateId: 'upd-old', outcome: 'committed', version: '1.1.0' };
    const newVerdict = {
      updateId: 'upd-new',
      outcome: 'rolled-back',
      version: '1.1.0',
      target: '1.2.0',
      reason: 'boot probe failed',
    };
    let resolvePull!: (value: ServiceUpdateStatus) => void;
    setBindingMock('GetServiceUpdateStatus', () => new Promise<ServiceUpdateStatus>((resolve) => {
      resolvePull = resolve;
    }));
    setBindingMock('RequestServiceUpdate', async () => undefined);

    const stop = initServiceUpdates();
    try {
      // 1. Status push arriving before an in-flight pull resolves cancels the pull
      // and must reconcile lastOutcome itself.
      const pulling = loadMachineUpdate(HOME_BACKEND);
      emitWailsEvent('service:update-status', status({ lastOutcome: oldVerdict }));
      expect(machineUpdate(HOME_BACKEND).outcome).toEqual(oldVerdict);
      resolvePull(status({ lastOutcome: oldVerdict }));
      await pulling;
      expect(machineUpdate(HOME_BACKEND).outcome).toEqual(oldVerdict);

      // 2. Starting a new update clears the shown verdict while requesting stays true;
      // a post-restart idle status carrying a new verdict must surface it even if
      // intermediate pushes and the outcome frame were missed.
      await requestServiceUpdate(HOME_BACKEND, 'v1.2.0');
      expect(machineUpdate(HOME_BACKEND).requesting).toBe(true);
      expect(machineUpdate(HOME_BACKEND).outcome).toBeNull();
      emitWailsEvent('service:update-status', status({ lastOutcome: newVerdict }));
      expect(machineUpdate(HOME_BACKEND).outcome).toEqual(newVerdict);
    } finally {
      stop();
    }
  });

});
