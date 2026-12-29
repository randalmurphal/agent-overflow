import { BeginPasskeyStepUp, VerifyBrowserUnlock } from './bindings';
import { HOME_BACKEND, backendById, withBackendTarget } from '../transport/backends';
import { answerChallenge, PasskeyAbandonedError, passkeyOfferAnswered, passkeysSupported, passkeysUsable } from '../transport/passkey';
import { createBrowserLock, BROWSER_LOCK_KEY, type BrowserLockState } from '../utils/browserLock';
import { createStore } from '../utils/store.svelte';

const UNLOCKED: Readonly<BrowserLockState> = { enabled: false, locked: false, busy: false, error: '' };
const store = createStore();
const lock = store.raw<Readonly<BrowserLockState>>(() => UNLOCKED);
const controller = store.value<ReturnType<typeof createBrowserLock> | null>(() => null);

/** The lock as the cover and Settings show it. Reactive. */
export const browserLock: Readonly<BrowserLockState> = {
  get enabled() { return lock.current.enabled; },
  get locked() { return lock.current.locked; },
  get busy() { return lock.current.busy; },
  get error() { return lock.current.error; },
};

/** Installed before the application mounts so saved locks cannot flash content. */
export function installBrowserLock(changed: (locked: boolean) => void): () => void {
  if (controller.current) throw new Error('Browser lock is already installed');
  controller.current = createBrowserLock({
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
      // reason it cannot. While the cover is up the Retry button behind it is
      // inert, so an explicit Unlock tap wakes a non-terminal reconnect ladder
      // immediately (leaving terminal refusals untouched).
      const home = backendById(HOME_BACKEND)?.client;
      const status = home?.getStatus().status;
      if (status === 'reconnecting' || status === 'disconnected') {
        home?.triggerReconnect();
      }
      if (!passkeyOfferAnswered()) await home?.ready();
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
      lock.current = next;
      changed(next.locked);
    },
  });
  const visibility = () => controller.current?.visibilityChanged(document.hidden);
  const pagehide = () => controller.current?.visibilityChanged(true);
  const pageshow = (event: PageTransitionEvent) => {
    if (event.persisted) controller.current?.pageRestored();
    visibility();
  };
  const storage = (event: StorageEvent) => {
    if (event.key === BROWSER_LOCK_KEY || event.key === null) controller.current?.preferencesChanged();
  };
  const life = store.lifetime.child();
  // Disposed newest first: the listeners come off before the controller goes.
  life.add(() => {
    controller.current?.dispose();
    controller.current = null;
    lock.current = UNLOCKED;
    changed(false);
  });
  life.listen(document, 'visibilitychange', visibility);
  life.listen(window, 'pagehide', pagehide);
  life.listen(window, 'pageshow', pageshow);
  life.listen(window, 'storage', storage);
  visibility();
  return life.dispose;
}

export function enableBrowserLock(): Promise<void> { return controller.current?.enable() ?? Promise.resolve(); }
export function disableBrowserLock(): void { controller.current?.disable(); }
export function unlockBrowser(): Promise<void> { return controller.current?.unlock() ?? Promise.resolve(); }
export function setBrowserLockLocalPage(value: boolean): void { controller.current?.setLocalPage(value); }
