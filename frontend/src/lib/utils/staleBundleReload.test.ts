import { afterEach, describe, expect, it, vi } from 'vitest';
import type { TransportHello } from '../transport/wsClient';
import {
  __resetStaleBundleReloadForTest,
  installStaleBundleReload,
} from './staleBundleReload';

function helloWith(bundleId: string): TransportHello {
  return {
    protocolVersion: 1,
    capabilities: [],
    backendId: 'b-1',
    backendName: 'Mac',
    launchId: 'launch-1',
    bundleId,
    bundleVersion: '0.0.20',
    minShellBuild: 0,
    bootFailures: [],
    serverTimeMs: Date.now(),
    clockSkewMs: 0,
  };
}

function indexHtml(entrySrc: string): string {
  return `<!doctype html><html><head><script type="module" crossorigin src="${entrySrc}"></script></head><body></body></html>`;
}

function makeHelloBus() {
  let listener: ((hello: TransportHello | null) => void) | null = null;
  return {
    subscribe: (handler: (hello: TransportHello | null) => void) => {
      listener = handler;
      return () => {
        if (listener === handler) listener = null;
      };
    },
    emit: (hello: TransportHello | null) => {
      listener?.(hello);
    },
  };
}

function dispatchPreloadError(): Event {
  const event = new CustomEvent('vite:preloadError', {
    cancelable: true,
    detail: new Error('Unable to preload chunk'),
  });
  window.dispatchEvent(event);
  return event;
}

function flushAsync(): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, 0));
}

describe('installStaleBundleReload', () => {
  afterEach(() => {
    __resetStaleBundleReloadForTest();
    sessionStorage.clear();
    vi.restoreAllMocks();
  });

  it('reloads once after hello.bundleId changes only when the origin is reachable, and never loops', async () => {
    const bus = makeHelloBus();
    const reload = vi.fn();
    let reachable = false;
    let online = true;
    const fetcher = vi.fn(async () => {
      if (!reachable) throw new TypeError('Failed to fetch');
      return new Response(indexHtml('/assets/index-new.js'), { status: 200 });
    });

    installStaleBundleReload({
      isNative: () => false,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => online,
      currentEntryScript: () => '/assets/index-old.js',
    });

    bus.emit(helloWith('bundle-1'));
    bus.emit(helloWith('bundle-2'));

    // Offline (navigator.onLine = false): must not reload even though hello B arrived earlier.
    online = false;
    dispatchPreloadError();
    await flushAsync();
    expect(fetcher).not.toHaveBeenCalled();
    expect(reload).not.toHaveBeenCalled();

    // Online according to navigator, but host unreachable: must still not reload.
    online = true;
    reachable = false;
    dispatchPreloadError();
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1));
    await flushAsync();
    expect(reload).not.toHaveBeenCalled();

    // Once reachable, reloads once for bundle-2.
    reachable = true;
    dispatchPreloadError();
    await vi.waitFor(() => expect(reload).toHaveBeenCalledTimes(1));

    // A second preload error in the same page while reload is in flight is suppressed.
    const second = dispatchPreloadError();
    expect(second.defaultPrevented).toBe(true);
    expect(reload).toHaveBeenCalledTimes(1);

    // After reload (fresh install with the same sessionStorage), another error
    // for the same bundle-2 target does not loop.
    installStaleBundleReload({
      isNative: () => false,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => true,
      currentEntryScript: () => '/assets/index-old.js',
    });
    bus.emit(helloWith('bundle-1'));
    bus.emit(helloWith('bundle-2'));
    dispatchPreloadError();
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    await flushAsync();
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it('reloads before an updated hello only when /index.html advertises a different entry script', async () => {
    const bus = makeHelloBus();
    const reload = vi.fn();
    let servedEntry = '/assets/index-old.js';
    const fetcher = vi.fn(async () => new Response(indexHtml(servedEntry), { status: 200 }));

    installStaleBundleReload({
      isNative: () => false,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => true,
      currentEntryScript: () => '/assets/index-old.js',
    });

    // Healthy current build (e.g. a module evaluation error): served entry matches running entry.
    dispatchPreloadError();
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1));
    await flushAsync();
    expect(reload).not.toHaveBeenCalled();

    // Backend updated to a new entry script before updated hello arrived -> reload once.
    servedEntry = '/assets/index-new.js';
    dispatchPreloadError();
    await vi.waitFor(() => expect(reload).toHaveBeenCalledTimes(1));

    // Fresh install seeing the same new entry script in sessionStorage must not loop.
    installStaleBundleReload({
      isNative: () => false,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => true,
      currentEntryScript: () => '/assets/index-old.js',
    });
    dispatchPreloadError();
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3));
    await flushAsync();
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it('fails closed without reloading when sessionStorage refuses the guard write', async () => {
    const bus = makeHelloBus();
    const reload = vi.fn();
    const fetcher = vi.fn(async () => new Response(indexHtml('/assets/index-new.js'), { status: 200 }));
    vi.spyOn(sessionStorage, 'setItem').mockImplementation(() => {
      throw new DOMException('QuotaExceededError', 'QuotaExceededError');
    });

    installStaleBundleReload({
      isNative: () => false,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => true,
      currentEntryScript: () => '/assets/index-old.js',
    });

    bus.emit(helloWith('bundle-1'));
    bus.emit(helloWith('bundle-2'));

    dispatchPreloadError();
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1));
    await flushAsync();
    expect(reload).not.toHaveBeenCalled();

    // Reinstalling under the same refused storage still fails closed.
    installStaleBundleReload({
      isNative: () => false,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => true,
      currentEntryScript: () => '/assets/index-old.js',
    });
    dispatchPreloadError();
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2));
    await flushAsync();
    expect(reload).not.toHaveBeenCalled();
  });

  it('does not probe or reload when the browser is offline or running in the native shell', async () => {
    const bus = makeHelloBus();
    const reload = vi.fn();
    const fetcher = vi.fn();

    installStaleBundleReload({
      isNative: () => false,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => false,
      currentEntryScript: () => '/assets/index-old.js',
    });

    dispatchPreloadError();
    await flushAsync();
    expect(fetcher).not.toHaveBeenCalled();
    expect(reload).not.toHaveBeenCalled();

    installStaleBundleReload({
      isNative: () => true,
      onHelloChange: bus.subscribe,
      fetcher,
      reload,
      isOnline: () => true,
      currentEntryScript: () => '/assets/index-old.js',
    });

    bus.emit(helloWith('bundle-1'));
    bus.emit(helloWith('bundle-2'));
    dispatchPreloadError();
    await flushAsync();
    expect(fetcher).not.toHaveBeenCalled();
    expect(reload).not.toHaveBeenCalled();
  });
});
