// Leaf event hook notified whenever a backend's stored paired session is saved
// or cleared, in this tab (deviceSession.ts notifies) or in a sibling tab (the
// storage event, watched while anyone listens). scopes.ts and
// native/biometricStepUp.ts listen.

import { HOME_BACKEND, type BackendKey } from './backendKey';
import { createLifetime, type Lifetime } from '../utils/lifetime';

/** The home backend's paired-session storage key; another backend's key
 * suffixes it with `:<backend id>` (deviceSession.ts#sessionStoreKey). */
export const SESSION_STORE_KEY = 'agent-overflow:deviceSession';

/**
 * Listener invoked with the changed backend key, or `null` when storage was
 * cleared globally (e.g. cross-tab `localStorage.clear()`).
 */
type PairedSessionListener = (backend: BackendKey | null) => void;

const listeners = new Set<PairedSessionListener>();
// The sibling-tab storage watch, held while there are listeners.
let crossTab: Lifetime | null = null;

/** The backend whose session a sibling tab's storage write changed: `null`
 * for a cleared storage, `undefined` for a key that is no session's. */
function changedBackend(event: StorageEvent): BackendKey | null | undefined {
  try {
    if (event.storageArea !== null && event.storageArea !== window.localStorage) return undefined;
  } catch {
    return undefined;
  }
  if (event.key === null) return null;
  if (event.key === SESSION_STORE_KEY) return HOME_BACKEND;
  const prefix = `${SESSION_STORE_KEY}:`;
  return event.key.startsWith(prefix) ? event.key.slice(prefix.length) : undefined;
}

/** Subscribe to paired-session saves and clears per backend. */
export function onPairedSessionChanged(listener: PairedSessionListener): () => void {
  listeners.add(listener);
  if (crossTab === null && typeof window !== 'undefined') {
    crossTab = createLifetime();
    crossTab.listen(window, 'storage', (event) => {
      const backend = changedBackend(event);
      if (backend !== undefined) notifyPairedSessionChanged(backend);
    });
  }
  return () => {
    listeners.delete(listener);
    if (listeners.size > 0) return;
    crossTab?.dispose();
    crossTab = null;
  };
}

/** Notify subscribers that `backend`'s stored paired session changed (`null` = all). */
export function notifyPairedSessionChanged(backend: BackendKey | null): void {
  for (const listener of listeners) {
    try {
      listener(backend);
    } catch (err) {
      console.warn('deviceSession: paired-session change listener threw', err);
    }
  }
}
