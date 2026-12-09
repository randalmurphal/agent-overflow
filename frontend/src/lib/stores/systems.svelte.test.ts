import { afterEach, describe, expect, it, vi } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { pairViewOnly, resetToLocalPage } from '../../test/helpers/scopes';
import { stageBackend } from '../../test/helpers/backends';
import { resetRegistry } from '../../test/resetRegistry';
import { attachedBackends, backendById } from '../transport/backends';
import { manifestBackendDescriptors } from '../transport/manifestBackends';
import { onPurgeClientState } from '../transport/clientPurge';
import {
  addSystem,
  applyBackendAttach,
  applyBackendSetChange,
  getPendingAttachments,
  loadSystems,
  removeSystem,
  systemLabel,
  systemsLoaded,
  systemStatus,
} from './systems.svelte';
import { getToasts, removeToast } from './toast.svelte';
import { computerSetupOffer } from './computerSetup.svelte';
import { stageNoRemoteBuild } from '../../test/helpers/buildVariant';

const LAPTOP = {
  id: 'laptop',
  backendId: '99999999-8888-4777-8666-555555555555',
  name: 'Laptop',
  nickname: '',
  endpoint: 'https://laptop.example:8123',
  lastReachedMs: 0,
};

/** The published rows, as [id, folded name, nickname]. */
function publishedRows(): [string, string, string | undefined][] {
  return manifestBackendDescriptors().map((row) => [row.id, row.name, row.nickname]);
}

describe('systems store', () => {

  afterEach(() => {
    resetToLocalPage();
    for (const toast of getToasts()) removeToast(toast.id);
  });

  it('does not resurrect a removed computer from a stale list or attachment result', async () => {
    let reply!: (rows: typeof LAPTOP[]) => void;
    let calls = 0;
    setBindingMock('ListBackends', () => ++calls === 1
      ? new Promise<typeof LAPTOP[]>((resolve) => { reply = resolve; }) : Promise.resolve([]));
    setBindingMock('RemoveBackend', async () => {});
    const loading = loadSystems();
    await removeSystem('laptop');
    reply([LAPTOP]);
    await loading;
    expect(manifestBackendDescriptors()).toEqual([]);
    expect(backendById('laptop')).toBeUndefined();
    applyBackendAttach({ id: 'laptop', attached: true });
    await loadSystems();
    expect(backendById('laptop')).toBeUndefined();
  });

  it('replaces the catalog for membership changes only from its own controller', async () => {
    const list = setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();
    expect(backendById('laptop')).toBeDefined();
    list.mockResolvedValue([]);
    applyBackendSetChange({ action: 'membership', id: '' }, 'laptop');
    expect(list).toHaveBeenCalledOnce();
    applyBackendSetChange({ action: 'membership', id: '' });
    await loadSystems();
    expect(backendById('laptop')).toBeUndefined();
    expect(manifestBackendDescriptors()).toEqual([]);
  });

  it('loads the list once', async () => {
    const list = setBindingMock('ListBackends', async () => [LAPTOP]);
    await Promise.all([loadSystems(), loadSystems()]);
    expect(list).toHaveBeenCalledTimes(1);
    expect(publishedRows()).toEqual([['laptop', 'Laptop', '']]);
    expect(systemsLoaded()).toBe(true);
  });

  it('does not load for a session without host', async () => {
    const list = setBindingMock('ListBackends', async () => [LAPTOP]);
    await pairViewOnly();
    await loadSystems();
    expect(list).not.toHaveBeenCalled();
    expect(systemsLoaded()).toBe(false);
  });

  // Bug 1: the descriptor used to publish an empty backendId, so the entry
  // answered to its registry id alone and every UUID-keyed consumer (event
  // origins, nicknames, the nearby-computer filter) drew a blank.
  it('publishes the profile UUID so the registry entry answers to it', async () => {
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();
    expect(backendById('laptop')?.backendId).toBe(LAPTOP.backendId);
    expect(backendById(LAPTOP.backendId)?.id).toBe('laptop');
  });

  const ROUTE = { endpoint: 'https://192.168.1.4:7777', kind: 'lan', original: true, inUse: true, outcome: 'ok', checkedAtMs: 5 };

  // The descriptor has no field for reachability or sync errors; the side
  // map is where the section reads them, and a removal drops its entry.
  it('keeps the status fields the descriptor has no room for', async () => {
    setBindingMock('ListBackends', async () => [
      { ...LAPTOP, lastReachedMs: 123, deviceNameSyncError: 'x', ownDeviceSyncError: 'y', routes: [ROUTE] },
    ]);
    await loadSystems();
    expect(systemStatus('laptop')).toEqual({
      lastReachedMs: 123, deviceNameSyncError: 'x', ownDeviceSyncError: 'y', routes: [ROUTE],
    });
    setBindingMock('RemoveBackend', async () => {});
    await removeSystem('laptop');
    expect(systemStatus('laptop')).toBeUndefined();
  });

  it('holds a pairing as pending until backend:attach retires it, then opens the door', async () => {
    setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '42',
    }));
    const list = setBindingMock('ListBackends', async () => [LAPTOP]);
    const row = await addSystem('https://laptop.example:8123/pair#tok');
    expect(row.verificationNumber).toBe('42');
    expect(getPendingAttachments()).toEqual([row]);

    expect(computerSetupOffer(), 'offered before the pairing was confirmed').toBeNull();
    applyBackendAttach({ id: 'laptop', attached: true });
    expect(getToasts().map((toast) => toast.message)).toEqual(['Attached Laptop']);
    expect(getPendingAttachments()).toEqual([]);
    // A pairing this page started offers to set the computer up.
    expect(computerSetupOffer()).toBe('laptop');
    // The transport registry learned the door from the event, not from a
    // manifest re-fetch.
    expect(backendById('laptop')?.name).toBe('Laptop');
    await Promise.resolve();
    expect(list).toHaveBeenCalled();
  });

  // The event hub subscribes EVERY attached backend, so this handler is
  // reachable from a machine that is not the one whose profile directory
  // the three system RPCs act on, and the descriptor it would build names
  // this machine's own proxy path. A frame from anywhere but home would
  // register a door home does not serve.
  it('says nothing about a frame that arrived on another backend', async () => {
    setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '42',
    }));
    await addSystem('link');

    applyBackendAttach({ id: 'laptop', attached: true }, 'desktop');
    expect(getToasts()).toEqual([]);
    // The pending row survives: the pairing home is waiting on has not
    // been answered, and retiring it would drop the confirmation UI.
    expect(getPendingAttachments().map((p) => p.id)).toEqual(['laptop']);
    expect(backendById('laptop')).toBeUndefined();
  });

  // The host starts the confirmation wait before AddBackend answers, and
  // the transport writes events queued for this connection ahead of the
  // reply, so a wait that ends at once reports before the row exists.
  it('settles a pairing whose outcome arrived before the AddBackend reply', async () => {
    setBindingMock('AddBackend', async () => {
      applyBackendAttach({ id: 'laptop', attached: false, error: 'declined' });
      return { id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '42' };
    });
    await addSystem('link');
    expect(getPendingAttachments()).toEqual([]);
    expect(getToasts().map((toast) => toast.message)).toEqual(['Could not attach Laptop: declined']);
  });

  it('settles a pairing whose outcome follows the AddBackend reply', async () => {
    setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '42',
    }));
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await addSystem('link');
    expect(getPendingAttachments().map((p) => p.id)).toEqual(['laptop']);
    applyBackendAttach({ id: 'laptop', attached: true });
    expect(getPendingAttachments()).toEqual([]);
    expect(getToasts().map((toast) => toast.message)).toEqual(['Attached Laptop']);
  });

  // An SSH setup redeems in the backend: its outcome refreshes the list and
  // names no raw id in a toast; the dialog says it connected.
  it('refreshes for a pairing this page did not start without a toast', async () => {
    const list = setBindingMock('ListBackends', async () => [LAPTOP]);
    applyBackendAttach({ id: 'laptop', attached: true });
    await vi.waitFor(() => expect(backendById('laptop')).toBeDefined());
    expect(list).toHaveBeenCalled();
    expect(getToasts()).toEqual([]);
    // Another window's pairing, an SSH setup (which offers from its own
    // tracker) or a reconnect is no offer here.
    expect(computerSetupOffer()).toBeNull();
  });

  it('offers no setup for a refused pairing or a membership change', async () => {
    setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '42',
    }));
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await addSystem('link');
    applyBackendAttach({ id: 'laptop', attached: false, error: 'declined' });
    applyBackendSetChange({ action: 'membership', id: '' });
    await vi.waitFor(() => expect(backendById('laptop')).toBeDefined());
    expect(computerSetupOffer()).toBeNull();
  });

  it('reports a refused pairing by name and attaches nothing', async () => {
    setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '42',
    }));
    await addSystem('link');
    applyBackendAttach({ id: 'laptop', attached: false, error: 'declined' });
    expect(getToasts().map((toast) => toast.message)).toEqual(['Could not attach Laptop: declined']);
    expect(getPendingAttachments()).toEqual([]);
    expect(backendById('laptop')).toBeUndefined();
  });

  // A cancelled pairing ends the host's wait, which arrives here as a
  // refusal for a row this page already dropped. The person who cancelled
  // it is not owed a "could not attach" toast about it.
  it('says nothing about a refusal for a pairing this page no longer holds', async () => {
    setBindingMock('AddBackend', async () => ({
      id: 'laptop', name: 'Laptop', endpoint: LAPTOP.endpoint, verificationNumber: '42',
    }));
    await addSystem('link');
    setBindingMock('RemoveBackend', async () => {});
    await removeSystem('laptop');
    applyBackendAttach({ id: 'laptop', attached: false, error: 'forgotten' });
    expect(getToasts()).toEqual([]);
    expect(getPendingAttachments()).toEqual([]);
  });

  it('detaches the registry entry when a system is removed', async () => {
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();
    const remove = setBindingMock('RemoveBackend', async () => {});
    await removeSystem('laptop');
    expect(remove).toHaveBeenCalledWith('laptop', false);
    expect(manifestBackendDescriptors()).toEqual([]);
    expect(attachedBackends().some((b) => b.id === 'laptop')).toBe(false);
  });

  it('folds the nickname into the published name, nickname first', async () => {
    setBindingMock('ListBackends', async () => [{ ...LAPTOP, nickname: 'Work laptop' }]);
    await loadSystems();
    expect(publishedRows()).toEqual([['laptop', 'Work laptop', 'Work laptop']]);
    expect(systemLabel({ id: 'x', name: 'Named', nickname: '' })).toBe('Named');
    expect(systemLabel({ id: 'x', name: '', nickname: '' })).toBe('x');
  });

  // `backend:attach` reported only how a pairing ENDED, so a removal or a
  // rename made in one window left every other page on this host showing a
  // machine that is gone, or the superseded nickname, until reload.
  it('drops a row another page removed', async () => {
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();

    applyBackendSetChange({ action: 'removed', id: 'laptop' });

    expect(manifestBackendDescriptors()).toEqual([]);
    // The same purge a local removeSystem does: the door is closed too, not
    // just the row forgotten.
    expect(attachedBackends().some((b) => b.id === 'laptop')).toBe(false);
  });

  // A removal nobody here asked for — the far owner revoked this device —
  // used to look exactly like one this page made: the row vanished. The
  // reason on the frame is what tells the two apart, and the label is read
  // before the row goes, since afterwards nothing on this side knows the
  // machine's name.
  it('says which computer ended access, before forgetting its row', async () => {
    stageBackend();
    setBindingMock('ListBackends', async () => [{ ...LAPTOP, nickname: 'Work laptop' }]);
    await loadSystems();

    applyBackendSetChange({ action: 'removed', id: 'laptop', reason: 'ended-by-computer' });

    expect(getToasts().map((t) => [t.type, t.message])).toEqual([[
      'warning', "Work laptop ended this computer's access. Pair again from Settings → Devices → Computers.",
    ]]);
    expect(manifestBackendDescriptors()).toEqual([]);
    expect(attachedBackends().some((b) => b.id === 'laptop')).toBe(false);
  });

  // A page that never opened Settings holds no list row, but its transport
  // registry carries every attached door, which is enough for a name.
  it('names the computer from the registry when the list was never loaded', () => {
    stageBackend();

    applyBackendSetChange({ action: 'removed', id: 'laptop', reason: 'ended-by-computer' });

    expect(getToasts().map((t) => t.message)).toEqual([
      "Laptop ended this computer's access. Pair again from Settings → Devices → Computers.",
    ]);
    expect(attachedBackends().some((b) => b.id === 'laptop')).toBe(false);
  });

  it('says nothing about a removal this installation made', async () => {
    stageBackend();
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();

    applyBackendSetChange({ action: 'removed', id: 'laptop' });

    expect(getToasts()).toEqual([]);
    expect(manifestBackendDescriptors()).toEqual([]);
  });

  // An own-device retire announces the removal, then the membership change
  // whose re-read no longer lists the machine: one purge, no toast.
  it('forgets a retired own device once, without a toast', async () => {
    stageBackend();
    let rows = [LAPTOP];
    setBindingMock('ListBackends', async () => rows);
    await loadSystems();
    const purged: string[] = [];
    const off = onPurgeClientState((scope) => { if (scope === 'laptop') purged.push(scope); });

    rows = [];
    applyBackendSetChange({ action: 'removed', id: 'laptop' });
    applyBackendSetChange({ action: 'membership', id: '' });
    await loadSystems(); // joins the membership change's re-read
    off();

    expect(getToasts()).toEqual([]);
    expect(manifestBackendDescriptors()).toEqual([]);
    expect(attachedBackends().some((b) => b.id === 'laptop')).toBe(false);
    expect(purged).toEqual(['laptop']);
  });

  it('notifies the backend client when Go reports a computer reachable again', () => {
    const { reconnect, notifyReachable } = stageBackend();

    applyBackendSetChange({ action: 'reachable', id: 'laptop' });

    expect(notifyReachable).toHaveBeenCalledTimes(1);
    expect(reconnect).not.toHaveBeenCalled();
  });

  // A rename lands in fields only the authoritative list holds — the folded
  // label, and on a device-name-sync change the error text — so both re-read
  // it rather than patching a mirror that no longer exists.
  it('re-reads and republishes on a rename another page made', async () => {
    const list = setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();
    expect(publishedRows()).toEqual([['laptop', 'Laptop', '']]);

    list.mockResolvedValue([{ ...LAPTOP, nickname: 'Work laptop' }]);
    applyBackendSetChange({ action: 'renamed', id: 'laptop', nickname: 'Work laptop' });
    await loadSystems();

    expect(publishedRows()).toEqual([['laptop', 'Work laptop', 'Work laptop']]);
    expect(backendById('laptop')?.name).toBe('Work laptop');
  });

  it('clears a nickname a rename emptied', async () => {
    const list = setBindingMock('ListBackends', async () => [{ ...LAPTOP, nickname: 'Old' }]);
    await loadSystems();

    list.mockResolvedValue([LAPTOP]);
    applyBackendSetChange({ action: 'renamed', id: 'laptop' });
    await loadSystems();

    expect(publishedRows()).toEqual([['laptop', 'Laptop', '']]);
  });

  it('re-reads the list when device name sync state changes', async () => {
    const list = setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();
    expect(systemStatus('laptop')?.deviceNameSyncError).toBe('');

    list.mockResolvedValue([{ ...LAPTOP, deviceNameSyncError: 'pending' }]);
    applyBackendSetChange({ action: 'device-name-sync', id: 'laptop' });
    await loadSystems();

    expect(systemStatus('laptop')?.deviceNameSyncError).toBe('pending');
  });

  // The event hub subscribes EVERY attached backend, and these three RPCs act
  // on THIS machine's profile directory: another backend's frame names an id
  // in its own directory, which would drop the wrong row here.
  it('refuses a frame that did not come from home', async () => {
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();

    applyBackendSetChange({ action: 'removed', id: 'laptop' }, 'desktop');

    expect(publishedRows().map((row) => row[0])).toEqual(['laptop']);
  });

  it('ignores an unnamed row and an action it does not know', async () => {
    setBindingMock('ListBackends', async () => [LAPTOP]);
    await loadSystems();

    applyBackendSetChange({ action: 'removed', id: '' });
    applyBackendSetChange({ action: 'attached' as never, id: 'laptop' });

    expect(publishedRows().map((row) => row[0])).toEqual(['laptop']);
  });
});

describe('systems store across a reset', () => {
  it('ends a read begun before the reset: no publish, no re-read, and the read after it stays in flight', async () => {
    let answerStale: ((rows: typeof LAPTOP[]) => void) | undefined;
    setBindingMock('ListBackends', () => new Promise<typeof LAPTOP[]>((resolve) => { answerStale = resolve; }));
    const stale = loadSystems();
    await vi.waitFor(() => expect(answerStale).toBeDefined());

    expect(await resetRegistry.reset()).toEqual([]); // as between two tests
    resetToLocalPage();
    let answerFresh: ((rows: typeof LAPTOP[]) => void) | undefined;
    const list = setBindingMock('ListBackends', () => new Promise<typeof LAPTOP[]>((resolve) => { answerFresh = resolve; }));
    const fresh = loadSystems();
    await vi.waitFor(() => expect(answerFresh).toBeDefined());

    let staleEnded = false;
    void stale.then(() => { staleEnded = true; });
    answerStale!([LAPTOP]);
    await vi.waitFor(() => expect(staleEnded).toBe(true));
    expect(loadSystems()).toBe(fresh);
    expect(list).toHaveBeenCalledOnce();
    expect(backendById('laptop')).toBeUndefined();
    expect(publishedRows()).toEqual([]);

    answerFresh!([]);
    await fresh;
    expect(systemsLoaded()).toBe(true);
  });
});

describe('systems store without remote access', () => {

  it('lists no computers, including on a membership event or gap', async () => {
    let calls = 0;
    setBindingMock('ListBackends', async () => { calls += 1; return []; });
    stageNoRemoteBuild();
    await loadSystems();
    applyBackendSetChange({ action: 'membership', id: '' });
    await Promise.resolve();
    expect(calls).toBe(0);
    expect(systemsLoaded()).toBe(false);
    expect(getToasts()).toEqual([]);
  });
});
