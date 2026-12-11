// One-shot served-page auto-reload on home wire protocol mismatch.
// Kept minimal so startup only loads the auto-reload listener; banner wording
// and remedies live in ./protocolMismatchBanner.ts and load lazily on mismatch.

import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { ignoreThrow } from '../utils/ignoreFailure';
import { hasUnsavedComposerDrafts } from './composerDraftRegistry.svelte';
import {
  onBackendProtocolMismatchChange,
  type ProtocolMismatch,
} from './transportStatus.svelte';
import { pageSource, type PageSource } from './versionMismatch';

export const PROTOCOL_MISMATCH_RELOAD_KEY = 'ao:protocol-mismatch-reload';

export function protocolMismatchReloadToken(mismatch: ProtocolMismatch): string {
  return `${mismatch.launchId || 'no-launch'}:${mismatch.peerProtocol}`;
}

export interface AutoReloadDeps {
  source?: () => PageSource;
  hasUnsavedDrafts?: () => boolean;
  storage?: Pick<Storage, 'getItem' | 'setItem'> | null;
  reload?: () => void;
  subscribe?: (listener: (backend: BackendKey, mismatch: ProtocolMismatch | null) => void) => () => void;
}

function defaultSessionStorage(): Pick<Storage, 'getItem' | 'setItem'> | null {
  if (typeof window === 'undefined') return null;
  try {
    return window.sessionStorage;
  } catch {
    return null;
  }
}

/**
 * Automatically reloads a served page at most once per (launchId, peerProtocol)
 * when its own home backend reports a wire protocol mismatch and no composer
 * holds unsaved drafts. Returns the unsubscribe teardown.
 */
export function initProtocolMismatchAutoReload(deps: AutoReloadDeps = {}): () => void {
  const getSource = deps.source ?? pageSource;
  const checkDrafts = deps.hasUnsavedDrafts ?? hasUnsavedComposerDrafts;
  const getStorage = () => (deps.storage !== undefined ? deps.storage : defaultSessionStorage());
  const doReload = deps.reload ?? (() => {
    if (typeof window !== 'undefined' && typeof window.location?.reload === 'function') {
      window.location.reload();
    }
  });

  const subscribe = deps.subscribe ?? onBackendProtocolMismatchChange;
  return subscribe((backend, mismatch) => {
    if (backend !== HOME_BACKEND || mismatch === null) return;
    if (getSource() !== 'served') return;
    if (checkDrafts()) return;
    const token = protocolMismatchReloadToken(mismatch);
    const storage = getStorage();
    let alreadyTried = false;
    ignoreThrow(() => {
      alreadyTried = storage?.getItem(PROTOCOL_MISMATCH_RELOAD_KEY) === token;
    }, 'best-effort');
    if (alreadyTried) return;
    ignoreThrow(() => {
      storage?.setItem(PROTOCOL_MISMATCH_RELOAD_KEY, token);
    }, 'best-effort');
    doReload();
  });
}
