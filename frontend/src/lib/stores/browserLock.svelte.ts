import { BeginPasskeyStepUp, VerifyBrowserUnlock } from './bindings';
import { HOME_BACKEND, backendById, withBackendTarget } from '../transport/backends';
import { answerChallenge, PasskeyAbandonedError, passkeyOfferAnswered, passkeysSupported, passkeysUsable } from '../transport/passkey';
import { createBrowserLock, BROWSER_LOCK_KEY, type BrowserLockState } from '../utils/browserLock';
import { createLifetime } from '../utils/lifetime';

export const browserLock = $state<BrowserLockState>({ enabled: false, locked: false, busy: false, error: '' });
let controller: ReturnType<typeof createBrowserLock> | null = null;

/** Installed before the application mounts so saved locks cannot flash content. */
export function installBrowserLock(changed: (locked: boolean) => void): () => void {
  if (controller) throw new Error('Browser lock is already installed');
  controller = createBrowserLock({
    storage: {
      getItem: (key) => localStorage.getItem(key),
      setItem: (key, value) => localStorage.setItem(key, value),
      removeItem: (key) => localStorage.removeItem(key),
    },
    verify: async () => {
      const unusable = new Error('Use HTTPS at the configured passkey domain and a registered passkey.');
      if (!passkeysSupported()) throw unusable;
      // The cover is up before the first manifest says whether this backend
      // offers passkeys. Connecting fetches that answer, or fails with the
      // reason it cannot.
      if (!passkeyOfferAnswered()) await backendById(HOME_BACKEND)?.client.ready();
      if (!passkeysUsable()) throw unusable;
      const challenge = await withBackendTarget(HOME_BACKEND, () => BeginPasskeyStepUp());
      let response: string;
      try {
        response = await answerChallenge(challenge, 'get');
      } catch (error) {
        if (error instanceof PasskeyAbandonedError) throw new Error('The prompt was canceled or declined. Try again when you are ready.', { cause: error });
        throw error;
      }
      await withBackendTarget(HOME_BACKEND, () => VerifyBrowserUnlock(challenge.ceremonyId, JSON.parse(response)));
    },
    changed: (next) => {
      Object.assign(browserLock, next);
      changed(next.locked);
    },
  });
  const visibility = () => controller?.visibilityChanged(document.hidden);
  const pagehide = () => controller?.visibilityChanged(true);
  const pageshow = (event: PageTransitionEvent) => {
    if (event.persisted) controller?.pageRestored();
    visibility();
  };
  const storage = (event: StorageEvent) => {
    if (event.key === BROWSER_LOCK_KEY || event.key === null) controller?.preferencesChanged();
  };
  const life = createLifetime();
  // Disposed newest first: the listeners come off before the controller goes.
  life.add(() => {
    controller?.dispose();
    controller = null;
    Object.assign(browserLock, { enabled: false, locked: false, busy: false, error: '' });
    changed(false);
  });
  life.listen(document, 'visibilitychange', visibility);
  life.listen(window, 'pagehide', pagehide);
  life.listen(window, 'pageshow', pageshow);
  life.listen(window, 'storage', storage);
  visibility();
  return life.dispose;
}

export function enableBrowserLock(): Promise<void> { return controller?.enable() ?? Promise.resolve(); }
export function disableBrowserLock(): void { controller?.disable(); }
export function unlockBrowser(): Promise<void> { return controller?.unlock() ?? Promise.resolve(); }
export function setBrowserLockLocalPage(value: boolean): void { controller?.setLocalPage(value); }
