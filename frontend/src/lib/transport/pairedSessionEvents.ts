// Leaf event hook notified whenever a backend's stored paired session is saved
// or cleared. Kept separate from deviceSession.ts and scopes.ts to avoid a
// module initialization cycle through bootstrap.ts / wsClient.ts / authReason.ts.

import type { BackendKey } from './backendKey';

type PairedSessionListener = (backend: BackendKey) => void;

const listeners = new Set<PairedSessionListener>();

/** Subscribe to paired-session saves and clears per backend. */
export function onPairedSessionChanged(listener: PairedSessionListener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/** Notify subscribers that `backend`'s stored paired session changed. */
export function notifyPairedSessionChanged(backend: BackendKey): void {
  for (const listener of listeners) {
    try {
      listener(backend);
    } catch (err) {
      console.warn('deviceSession: paired-session change listener threw', err);
    }
  }
}
