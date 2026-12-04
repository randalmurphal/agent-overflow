// Recover a browser tab left open across a backend update when a lazy JS/CSS
// chunk from the previous build returns 404.
//
// When a host updates Agent Overflow, its embedded frontend assets get new
// content hashes. A paired browser tab that stayed open reconnects seamlessly
// on the new WebSocket, so it is still running the previous build's entry
// bundle; the next lazy import (Settings, Review, Issues, Mermaid, etc.) then
// requests a retired chunk path and Vite dispatches `vite:preloadError`.
//
// Always verify two facts before navigating:
//   1. The origin is reachable right now (`GET /index.html` with `no-store`),
//      so an offline or sleeping-host tab never replaces the running SPA with
//      a browser error page — even after an earlier `hello` announced a newer
//      bundle.
//   2. The server is actually serving a different build (either HOME's `hello`
//      reported a changed `bundleId`, or the freshly fetched `/index.html`
//      names a different entry module script than the running document), so a
//      runtime module-evaluation error on a healthy build never reloads the
//      page.
//   3. The reload guard was durably written to `sessionStorage` keyed by that
//      target build; if storage refuses the write, fail closed without
//      reloading so a persistent error cannot loop across navigations.

import { isNativeShell } from '../native/platform';
import { HOME_BACKEND } from '../transport/backendKey';
import { backendById } from '../transport/backends';
import type { TransportHello } from '../transport/wsClient';

const RELOAD_GUARD_KEY = 'agent-overflow:staleBundleReload';
const MODULE_SCRIPT_SRC_RE =
  /<script\b[^>]*\btype=["']module["'][^>]*\bsrc=["']([^"']+)["']|<script\b[^>]*\bsrc=["']([^"']+)["'][^>]*\btype=["']module["']/i;

interface ReloadRecord {
  target: string;
  at: number;
}

export interface StaleBundleReloadOptions {
  isNative?: () => boolean;
  onHelloChange?: (handler: (hello: TransportHello | null) => void) => () => void;
  fetcher?: typeof fetch;
  reload?: () => void;
  now?: () => number;
  currentEntryScript?: () => string;
}

function readReloadRecord(): ReloadRecord | null {
  if (typeof sessionStorage === 'undefined') return null;
  try {
    const raw = sessionStorage.getItem(RELOAD_GUARD_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as Partial<ReloadRecord>;
    if (typeof parsed.target !== 'string' || !parsed.target) return null;
    if (typeof parsed.at !== 'number' || !Number.isFinite(parsed.at)) return null;
    return { target: parsed.target, at: parsed.at };
  } catch {
    return null;
  }
}

function writeReloadRecord(record: ReloadRecord): boolean {
  if (typeof sessionStorage === 'undefined') return false;
  try {
    sessionStorage.setItem(RELOAD_GUARD_KEY, JSON.stringify(record));
    return true;
  } catch {
    // Storage refused (private mode, quota). Fail closed: without a durable
    // cross-navigation guard, reloading risks an infinite loop on mount.
    return false;
  }
}

function extractModuleScriptSrc(html: string): string {
  const match = MODULE_SCRIPT_SRC_RE.exec(html);
  return match?.[1] || match?.[2] || '';
}

function documentEntryScriptSrc(): string {
  if (typeof document === 'undefined') return '';
  return document.querySelector('script[type="module"][src]')?.getAttribute('src') ?? '';
}

let installedUninstall: (() => void) | null = null;

/**
 * Install the `vite:preloadError` recovery listener on browser pages.
 * Idempotent: returns the teardown function (and tears down any prior install
 * when called with custom test options).
 */
export function installStaleBundleReload(opts: StaleBundleReloadOptions = {}): () => void {
  installedUninstall?.();
  installedUninstall = null;

  if (typeof window === 'undefined') return () => {};
  const isNative = opts.isNative ?? isNativeShell;
  if (isNative()) return () => {};

  const now = opts.now ?? (() => Date.now());
  const reload = opts.reload ?? (() => window.location.reload());
  const fetcher = opts.fetcher ?? globalThis.fetch.bind(globalThis);
  const currentEntryScript = opts.currentEntryScript ?? documentEntryScriptSrc;
  const subscribeHello =
    opts.onHelloChange
    ?? ((handler: (hello: TransportHello | null) => void) =>
      backendById(HOME_BACKEND)?.client.onHelloChange(handler) ?? (() => {}));

  let initialBundleId = '';
  let updatedBundleId: string | null = null;
  let reloading = false;
  let probing = false;

  const stopHello = subscribeHello((hello) => {
    const id = hello?.bundleId ?? '';
    if (!id) return;
    if (!initialBundleId) {
      initialBundleId = id;
      return;
    }
    if (id !== initialBundleId) {
      updatedBundleId = id;
    }
  });

  const triggerReload = (target: string): boolean => {
    if (reloading) return true;
    const prev = readReloadRecord();
    if (prev?.target === target) return false;
    if (!writeReloadRecord({ target, at: now() })) return false;
    reloading = true;
    reload();
    return true;
  };

  const onPreloadError = (event: Event): void => {
    if (reloading) {
      event.preventDefault();
      return;
    }
    // Always verify reachability with a live no-store fetch rather than
    // gating on navigator.onLine: Linux WebKitGTK and LAN/Tailscale-only
    // peers can report navigator.onLine === false while the host is reachable,
    // and conversely navigator.onLine can stay true on a dropped link.
    if (probing) return;
    probing = true;
    void (async () => {
      try {
        const res = await fetcher('/index.html', { cache: 'no-store' });
        if (!res.ok) {
          await res.body?.cancel();
          return;
        }
        if (updatedBundleId !== null) {
          await res.body?.cancel();
          triggerReload(`bundle:${updatedBundleId}`);
          return;
        }
        const html = await res.text();
        const servedEntry = extractModuleScriptSrc(html);
        const currentEntry = currentEntryScript();
        if (servedEntry && currentEntry && servedEntry !== currentEntry) {
          triggerReload(`entry:${servedEntry}`);
        }
      } catch {
        // Offline or backend restarting; leave the loaded SPA intact.
      } finally {
        probing = false;
      }
    })();
  };

  window.addEventListener('vite:preloadError', onPreloadError);

  const uninstall = (): void => {
    window.removeEventListener('vite:preloadError', onPreloadError);
    stopHello();
    if (installedUninstall === uninstall) installedUninstall = null;
  };
  installedUninstall = uninstall;
  return uninstall;
}

/** Test seam: tear down any installed listener between tests. */
export function __resetStaleBundleReloadForTest(): void {
  installedUninstall?.();
  installedUninstall = null;
}
