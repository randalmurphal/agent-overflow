import { flushSync } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { HOME_BACKEND } from '../transport/backendKey';
import { __resetBackendsForTest, attachBackend, detachBackend } from '../transport/backends';
import { storeBackendEndpoint, forgetBackendEndpoint } from '../transport/homeEndpoint';
import { createWSClient, type ProtocolMismatch, type TransportHello } from '../transport/wsClient';
import { FakeCtor, flushMicrotasks, MockWebSocket } from '../../test/helpers/mockWebSocket';
import { REMOTE_BACKEND_UUID, stageBackend, resetStagedBackends } from '../../test/helpers/backends';
import { resetToLocalPage } from '../../test/helpers/scopes';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { emitWailsEvent } from '../../test/mocks/wailsio-runtime';
import {
  clearBundleNotice,
  noteBundleDownloading,
  noteBundleReady,
} from './bundleNotice.svelte';
import { initServiceUpdates, stopServiceUpdates } from './serviceUpdate.svelte';
import { loadSystems } from './systems.svelte';
import {
  PROTOCOL_MISMATCH_RELOAD_KEY,
  initProtocolMismatchAutoReload,
} from './protocolMismatch.svelte';
import {
  getProtocolMismatchBannerFor,
  resolveProtocolMismatchBanner,
  type ProtocolMismatchBannerInput,
} from './protocolMismatchBanner';
import { onBackendProtocolMismatchChange } from './transportStatus.svelte';

function baseInput(overrides: Partial<ProtocolMismatchBannerInput> = {}): ProtocolMismatchBannerInput {
  const mismatch: ProtocolMismatch = {
    compatibility: 'peer-outdated',
    localProtocol: 2,
    peerProtocol: 1,
    peerVersion: 'v0.0.22',
    launchId: 'launch-1',
  };
  return {
    mismatch,
    backend: 'peer-1',
    computerName: 'Nexus',
    source: 'served',
    page: 'window',
    hasUnsavedDrafts: false,
    remoteUpdatable: false,
    canStepUpHere: false,
    browserUrl: null,
    bundleUpdate: { kind: 'none' },
    apkOfferVersion: '',
    localUpdaterSupported: true,
    ...overrides,
  };
}

describe('resolveProtocolMismatchBanner', () => {
  it('offers reload for served page mismatched with HOME_BACKEND in either direction', () => {
    const clean = resolveProtocolMismatchBanner(baseInput({
      backend: HOME_BACKEND,
      source: 'served',
      page: 'page',
      mismatch: { compatibility: 'self-outdated', localProtocol: 1, peerProtocol: 2, peerVersion: 'v0.1.0', launchId: 'l1' },
    }));
    expect(clean.kind).toBe('reload');
    expect(clean.unsavedDrafts).toBe(false);
    expect(clean.action).toEqual({ kind: 'reload', label: 'Reload now' });
    expect(clean.message).toContain('Agent Overflow updated (v0.1.0)');
    expect(clean.message).toContain('Reload this page');

    const dirty = resolveProtocolMismatchBanner(baseInput({
      backend: HOME_BACKEND,
      source: 'served',
      page: 'window',
      hasUnsavedDrafts: true,
      mismatch: { compatibility: 'peer-outdated', localProtocol: 2, peerProtocol: 1, peerVersion: 'v0.0.22', launchId: 'l2' },
    }));
    expect(dirty.kind).toBe('reload');
    expect(dirty.unsavedDrafts).toBe(true);
    expect(dirty.message).not.toContain('updated');
    expect(dirty.message).toContain('running an older version (v0.0.22)');
    expect(dirty.message).toContain('unsaved composer text');
    expect(dirty.action).toEqual({ kind: 'reload', label: 'Reload now' });

    const cleanRollback = resolveProtocolMismatchBanner(baseInput({
      backend: HOME_BACKEND,
      source: 'served',
      page: 'page',
      hasUnsavedDrafts: false,
      mismatch: { compatibility: 'peer-outdated', localProtocol: 2, peerProtocol: 1, peerVersion: 'v0.0.22', launchId: 'l3' },
    }));
    expect(cleanRollback.message).not.toContain('updated');
    expect(cleanRollback.message).toContain('running an older version (v0.0.22)');
    expect(cleanRollback.message).toContain('Reload this page to load the matching version.');
  });

  it('selects the right peer-outdated remedy from updateability and step-up capability', () => {
    const directUpdate = resolveProtocolMismatchBanner(baseInput({
      remoteUpdatable: true,
      canStepUpHere: true,
    }));
    expect(directUpdate.action).toEqual({ kind: 'update-peer', label: 'Update Nexus' });

    const browserFallback = resolveProtocolMismatchBanner(baseInput({
      remoteUpdatable: true,
      canStepUpHere: false,
      browserUrl: 'https://nexus.tail.ts.net',
    }));
    expect(browserFallback.action).toEqual({
      kind: 'open-browser',
      label: 'Open in browser',
      url: 'https://nexus.tail.ts.net',
    });

    const onMachine = resolveProtocolMismatchBanner(baseInput({
      remoteUpdatable: false,
      canStepUpHere: false,
    }));
    expect(onMachine.action).toBeNull();
    expect(onMachine.message).toContain('Update Agent Overflow on Nexus');
  });

  it('selects the right self-outdated remedy for phone (device) and desktop (local)', () => {
    const selfOutdated: ProtocolMismatch = {
      compatibility: 'self-outdated',
      localProtocol: 1,
      peerProtocol: 2,
      peerVersion: 'v0.1.0',
      launchId: 'l-new',
    };

    const phoneReady = resolveProtocolMismatchBanner(baseInput({
      source: 'device',
      page: 'app',
      mismatch: selfOutdated,
      bundleUpdate: { kind: 'ready', version: 'v0.1.0' },
    }));
    expect(phoneReady.message).toContain('Close and reopen the app to load v0.1.0');
    expect(phoneReady.action).toBeNull();

    const phoneApk = resolveProtocolMismatchBanner(baseInput({
      source: 'device',
      page: 'app',
      mismatch: selfOutdated,
      apkOfferVersion: 'v0.1.0',
    }));
    expect(phoneApk.action).toEqual({ kind: 'update-app', label: 'Update app' });

    const localDesktop = resolveProtocolMismatchBanner(baseInput({
      source: 'local',
      page: 'window',
      mismatch: selfOutdated,
      localUpdaterSupported: true,
    }));
    expect(localDesktop.message).toContain('Update Agent Overflow on this computer');
    expect(localDesktop.action).toEqual({ kind: 'check-local-update', label: 'Open Updates' });
  });
});

describe('getProtocolMismatchBannerFor live sources', () => {
  function makeHello(overrides: Partial<TransportHello> = {}): TransportHello {
    return {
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
      ...overrides,
    };
  }

  afterEach(() => {
    stopServiceUpdates();
    clearBundleNotice();
    forgetBackendEndpoint('laptop');
    resetStagedBackends();
    vi.unstubAllGlobals();
  });

  it('resolves peer-outdated browserUrl from systemStatus, hello.routes, and storedBackendEndpoint', async () => {
    resetToLocalPage();
    initServiceUpdates();
    const laptop = stageBackend({
      id: 'laptop',
      backendId: REMOTE_BACKEND_UUID,
      name: 'Laptop',
      hello: makeHello({ routes: [{ endpoint: 'https://hello-route.tail.ts.net' }] }),
    });
    emitWailsEvent(
      'service:update-status',
      { supervised: true, remoteUpdatable: true, available: true, currentVersion: '0.0.22', phase: 'idle' },
      REMOTE_BACKEND_UUID,
    );

    // 1. At boot before loadSystems() has run, hello.routes provides the HTTPS URL.
    expect(getProtocolMismatchBannerFor('laptop')?.action).toEqual({
      kind: 'open-browser',
      label: 'Open in browser',
      url: 'https://hello-route.tail.ts.net',
    });

    // 2. When systemStatus has routes, it takes precedence over hello.routes,
    // and prefers a trusted HTTPS route without a pinned cert fingerprint over
    // a self-signed pinned HTTPS route.
    setBindingMock('ListBackends', async () => [{
      id: 'laptop',
      backendId: REMOTE_BACKEND_UUID,
      name: 'Laptop',
      nickname: '',
      endpoint: 'https://pinned.local:8443',
      routes: [
        { endpoint: 'https://pinned.local:8443', kind: 'lan', certFingerprint: 'aa:bb:cc', inUse: true },
        { endpoint: 'https://system-route.tail.ts.net', kind: 'tailnet', inUse: false },
      ],
    }]);
    await loadSystems();
    expect(getProtocolMismatchBannerFor('laptop')?.action).toEqual({
      kind: 'open-browser',
      label: 'Open in browser',
      url: 'https://system-route.tail.ts.net',
    });

    // 3. When neither systemStatus nor hello.routes has an HTTPS URL, storedBackendEndpoint supplies it.
    setBindingMock('ListBackends', async () => [{
      id: 'laptop',
      backendId: REMOTE_BACKEND_UUID,
      name: 'Laptop',
      nickname: '',
      endpoint: 'http://192.168.1.5:3000',
      routes: [{ endpoint: 'http://192.168.1.5:3000', kind: 'lan', inUse: true }],
    }]);
    await loadSystems();
    laptop.setHello(makeHello({ routes: [] }));
    storeBackendEndpoint('laptop', 'https://stored-route.tail.ts.net');
    expect(getProtocolMismatchBannerFor('laptop')?.action).toEqual({
      kind: 'open-browser',
      label: 'Open in browser',
      url: 'https://stored-route.tail.ts.net',
    });

    // 4. Plain HTTP stored endpoint is not offered as an HTTPS browser URL.
    storeBackendEndpoint('laptop', 'http://192.168.1.5:3000');
    expect(getProtocolMismatchBannerFor('laptop')?.action).toBeNull();
  });

  it('reactively updates the self-outdated device banner across bundleNotice none -> downloading -> ready', () => {
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    stageBackend({
      id: 'laptop',
      backendId: REMOTE_BACKEND_UUID,
      name: 'Laptop',
      hello: makeHello({ protocolVersion: PROTOCOL_VERSION + 1, bundleVersion: 'v0.2.0' }),
    });

    const seen: string[] = [];
    const stop = $effect.root(() => {
      $effect(() => {
        seen.push(getProtocolMismatchBannerFor('laptop')?.message ?? '');
      });
    });
    try {
      flushSync();
      expect(seen.at(-1)).toContain('Install a newer version of the Agent Overflow app');

      noteBundleDownloading('v0.2.0');
      flushSync();
      expect(seen.at(-1)).toContain('Downloading update v0.2.0…');

      noteBundleReady('v0.2.0');
      flushSync();
      expect(seen.at(-1)).toContain('Close and reopen the app to load v0.2.0');

      clearBundleNotice();
      flushSync();
      expect(seen.at(-1)).toContain('Install a newer version of the Agent Overflow app');
    } finally {
      stop();
    }
  });
});

describe('initProtocolMismatchAutoReload', () => {
  afterEach(() => {
    __resetBackendsForTest();
  });

  it('auto-reloads once per (launchId, peerProtocol), respects loop guard, and holds when drafts are unsaved', async () => {
    MockWebSocket.reset();
    const store = new Map<string, string>();
    const storage = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => { store.set(k, v); },
    };
    const reload = vi.fn();
    let dirty = true;

    const client = createWSClient({
      backend: HOME_BACKEND,
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://127.0.0.1:1/ws', launchId: 'launch-a' }),
    });
    const listeners = new Set<(backend: string, mismatch: ProtocolMismatch | null) => void>();
    const unsub = client.onHelloChange(() => {
      for (const l of listeners) l(HOME_BACKEND, client.getProtocolMismatch());
    });

    // Wire a direct spy over the real wsClient mismatch stream using a paired
    // backend entry to verify transportStatus forwarding as well.
    attachBackend({
      id: 'peer-ignore',
      backendId: 'b-ignore',
      name: 'Peer',
      wsUrl: 'ws://127.0.0.1:2/ws',
      bootstrapUrl: '/backends/peer-ignore/bootstrap.json',
    });

    const stop = initProtocolMismatchAutoReload({
      source: () => 'served',
      hasUnsavedDrafts: () => dirty,
      storage,
      reload,
    });

    try {
      // Also exercise the real onBackendProtocolMismatchChange registry for a
      // non-home backend to confirm it never auto-reloads a served page.
      let seenPeer = false;
      const stopPeerWatch = onBackendProtocolMismatchChange((id) => {
        if (id === 'peer-ignore') seenPeer = true;
      });
      expect(seenPeer).toBe(true);
      stopPeerWatch();

      const ready = client.ready();
      await flushMicrotasks();
      const ws = MockWebSocket.instances[0]!;
      ws.acceptOpen();
      await ready;

      // Simulate home wsClient emitting a mismatch through a controlled callback:
      // test the auto-reload coordinator with direct backend registration via home.
      // Drive the standalone client directly to verify its mismatch transitions.
      ws.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION + 1,
        backendId: 'b-home',
        backendName: 'Home',
        bundleVersion: 'v0.2.0',
        launchId: 'launch-a',
        capabilities: [],
      });
      expect(client.getProtocolMismatch()?.compatibility).toBe('self-outdated');
      expect(reload).not.toHaveBeenCalled();

      // Now test the coordinator with a fake listener stream so we verify
      // dirty-draft hold, clean auto-reload once, and sessionStorage loop guard.
      const emit = (mismatch: ProtocolMismatch | null) => {
        for (const l of listeners) l(HOME_BACKEND, mismatch);
      };
      const stopLocal = initProtocolMismatchAutoReload({
        source: () => 'served',
        hasUnsavedDrafts: () => dirty,
        storage,
        reload,
        subscribe: (listener) => {
          listeners.add(listener);
          return () => { listeners.delete(listener); };
        },
      });
      try {
        // Dirty composer holds auto-reload.
        emit({
          compatibility: 'self-outdated',
          localProtocol: PROTOCOL_VERSION,
          peerProtocol: PROTOCOL_VERSION + 1,
          peerVersion: 'v0.2.0',
          launchId: 'launch-a',
        });
        expect(reload).not.toHaveBeenCalled();

        // Clean composer triggers auto-reload once and persists token.
        dirty = false;
        emit({
          compatibility: 'self-outdated',
          localProtocol: PROTOCOL_VERSION,
          peerProtocol: PROTOCOL_VERSION + 1,
          peerVersion: 'v0.2.0',
          launchId: 'launch-b',
        });
        expect(reload).toHaveBeenCalledTimes(1);
        expect(store.get(PROTOCOL_MISMATCH_RELOAD_KEY)).toBe(`launch-b:${PROTOCOL_VERSION + 1}`);

        // Re-firing the same (launchId, peerProtocol) hits the loop guard.
        emit({
          compatibility: 'self-outdated',
          localProtocol: PROTOCOL_VERSION,
          peerProtocol: PROTOCOL_VERSION + 1,
          peerVersion: 'v0.2.0',
          launchId: 'launch-b',
        });
        expect(reload).toHaveBeenCalledTimes(1);

        // A newer launchId reloads once more.
        emit({
          compatibility: 'self-outdated',
          localProtocol: PROTOCOL_VERSION,
          peerProtocol: PROTOCOL_VERSION + 1,
          peerVersion: 'v0.2.0',
          launchId: 'launch-c',
        });
        expect(reload).toHaveBeenCalledTimes(2);
      } finally {
        stopLocal();
      }
    } finally {
      unsub();
      stop();
      detachBackend('peer-ignore');
      client.close();
    }
  });

  it('fails closed without reloading when sessionStorage is unavailable or throws', () => {
    const mismatch: ProtocolMismatch = {
      compatibility: 'self-outdated',
      localProtocol: PROTOCOL_VERSION,
      peerProtocol: PROTOCOL_VERSION + 1,
      peerVersion: 'v0.2.0',
      launchId: 'launch-x',
    };
    const reloadNull = vi.fn();
    let emitNull: ((backend: string, m: ProtocolMismatch | null) => void) | null = null;
    const stopNull = initProtocolMismatchAutoReload({
      source: () => 'served',
      hasUnsavedDrafts: () => false,
      storage: null,
      reload: reloadNull,
      subscribe: (l) => { emitNull = l; return () => {}; },
    });
    try {
      emitNull!(HOME_BACKEND, mismatch);
      expect(reloadNull).not.toHaveBeenCalled();
    } finally {
      stopNull();
    }

    const reloadThrowing = vi.fn();
    let emitThrowing: ((backend: string, m: ProtocolMismatch | null) => void) | null = null;
    const stopThrowing = initProtocolMismatchAutoReload({
      source: () => 'served',
      hasUnsavedDrafts: () => false,
      storage: {
        getItem: () => null,
        setItem: () => { throw new Error('quota exceeded'); },
      },
      reload: reloadThrowing,
      subscribe: (l) => { emitThrowing = l; return () => {}; },
    });
    try {
      emitThrowing!(HOME_BACKEND, mismatch);
      expect(reloadThrowing).not.toHaveBeenCalled();
    } finally {
      stopThrowing();
    }
  });
});
