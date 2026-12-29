// Shared effective foreground tracker (document visibility AND native client
// lease). Leaf store with no dependencies on other stores so both
// `timelineCatchup.ts` and `transportStatus.svelte.ts` can observe one
// deduplicated edge without duplicate DOM listeners or import cycles.

import { clientLease, onClientLeaseChange } from '../transport/lease';
import { documentHidden } from '../utils/pageVisibility';
import { createStore } from '../utils/store.svelte';

type ForegroundListener = (foreground: boolean) => void;

const store = createStore();
const listeners = store.registry(new Set<ForegroundListener>());
const wasForeground = store.value(() => isAppForeground());
const visibilityWatched = store.value(() => false);

/** Whether this client is currently visible and has an active native lease. */
export function isAppForeground(): boolean {
  return !documentHidden() && clientLease() === 'active';
}

/**
 * Lazily attach the document visibilitychange listener on this store's
 * lifetime (never called during `store.wiring` so test resets always attach
 * against the active test's DOM).
 */
export function ensureAppForegroundDomWatch(): void {
  if (visibilityWatched.current || typeof document === 'undefined') return;
  visibilityWatched.current = true;
  store.lifetime.listen(document, 'visibilitychange', syncAppForeground);
}

/**
 * Evaluate the effective foreground edge and notify subscribers exactly once
 * per transition. Safe and idempotent to call from both App.svelte and the
 * document listener.
 */
export function syncAppForeground(): void {
  const nowForeground = isAppForeground();
  if (nowForeground === wasForeground.current) return;
  wasForeground.current = nowForeground;
  for (const listener of listeners) {
    try {
      listener(nowForeground);
    } catch (err) {
      console.warn('appForeground: listener threw', err);
    }
  }
}

/** Subscribe to effective foreground transitions (visible && native active). */
export function onAppForegroundChange(listener: ForegroundListener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

store.onReset(() => {
  wasForeground.current = isAppForeground();
});

const wiring = store.wiring((life) => {
  wasForeground.current = isAppForeground();
  life.add(onClientLeaseChange(() => syncAppForeground()));
});

/** Wire foreground tracking to native lease edges. Installed by `stores/wireAppStores.ts`. */
export function wireAppForeground(): () => void {
  return wiring();
}
