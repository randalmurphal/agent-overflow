// View layout belongs to this frontend. The old server bucket is read once
// for migration; subsequent boots, edits and host removals are local only.
// Callers own value schemas and reactivity. No credentials or history here.
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { withBackendTarget } from '../transport/backends';
import { onPurgeClientState } from '../transport/clientPurge';
import { readBeforeDeadline } from '../utils/readBeforeDeadline';
import { COMPUTER_READ_DEADLINE_MS } from '../pageTiming';
import { GetUIState } from './bindings';
import { addErrorToast } from './toast.svelte';

const BUCKET_KEY = 'agent-overflow:uistate:bucket';
const MIGRATED_KEY = 'agent-overflow:uistate:frontend';
const stores = new Map<BackendKey, ViewStore>();
interface ViewStore {
  backend: BackendKey;
  bucket: Map<string, string>;
  hydrated: boolean;
  migratedWritten: boolean;
  touched: Set<string>;
  loading: Promise<boolean> | null;
  generation: number;
}
let saveFailureShown = false;
const keyFor = (key: string, backend: BackendKey) => backend ? `${key}:${backend}` : key;

// Guarded access to browser storage for best-effort keys outside the view
// bucket. A browser can refuse storage outright (disabled, blocked site
// data, a sandboxed frame), and then reading even the global throws. Here
// refused storage reads as empty and a refused removal answers false.
// State that must fail closed (credentials, trust, membership) reads
// storage directly so a refusal stops its operation.
function browserStorage(): Storage | null {
  try { return globalThis.localStorage ?? null; } catch { return null; }
}
export function localStorageAvailable(): boolean { return browserStorage() !== null; }
export function readLocalValue(key: string): string | null {
  try { return browserStorage()?.getItem(key) ?? null; } catch { return null; }
}
export function removeLocalValue(key: string): boolean {
  try {
    const storage = browserStorage();
    storage?.removeItem(key);
    return storage !== null;
  } catch { return false; }
}
/** The stored keys that start with `prefix`, read as one snapshot. */
export function localKeysWithPrefix(prefix: string): string[] {
  const keys: string[] = [];
  try {
    const storage = browserStorage();
    if (!storage) return keys;
    for (let i = 0; i < storage.length; i++) {
      const key = storage.key(i);
      if (key?.startsWith(prefix)) keys.push(key);
    }
  } catch { return keys; }
  return keys;
}
function readBucket(backend: BackendKey): Map<string, string> {
  try {
    const parsed: unknown = JSON.parse(readLocalValue(keyFor(BUCKET_KEY, backend)) ?? '{}');
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return new Map();
    return new Map(Object.entries(parsed).filter((entry): entry is [string, string] => typeof entry[1] === 'string'));
  } catch { return new Map(); }
}
function storeFor(backend: BackendKey): ViewStore {
  let store = stores.get(backend);
  if (!store) {
    const migrated = readLocalValue(keyFor(MIGRATED_KEY, backend)) === '1';
    store = { backend, bucket: readBucket(backend), hydrated: migrated, migratedWritten: migrated,
      touched: new Set(), loading: null, generation: 0 };
    stores.set(backend, store);
  }
  return store;
}
function persist(store: ViewStore): void {
  try {
    localStorage.setItem(keyFor(BUCKET_KEY, store.backend), JSON.stringify(Object.fromEntries(store.bucket)));
    if (!store.migratedWritten) {
      localStorage.setItem(keyFor(MIGRATED_KEY, store.backend), '1');
      store.migratedWritten = true;
    }
    saveFailureShown = false;
  } catch (err) {
    if (!saveFailureShown) {
      saveFailureShown = true;
      addErrorToast('This device could not save its layout. Changes may be lost when the app closes.', err);
    }
  }
}
export function appStorageGet(key: string, backend: BackendKey = HOME_BACKEND): string | null {
  return storeFor(backend).bucket.get(key) ?? null;
}
export function appStorageSet(key: string, value: string, backend: BackendKey = HOME_BACKEND): void {
  const store = storeFor(backend);
  if (store.bucket.get(key) === value && (store.hydrated || store.touched.has(key))) return;
  store.bucket.set(key, value);
  if (!store.hydrated) store.touched.add(key);
  persist(store);
}
export function appStorageDelete(key: string, backend: BackendKey = HOME_BACKEND): void {
  const store = storeFor(backend);
  if (!store.bucket.has(key) && (store.hydrated || store.touched.has(key))) return;
  store.bucket.delete(key);
  if (!store.hydrated) store.touched.add(key);
  persist(store);
}
export function appStorageAdoptLegacyKey(key: string, legacyKey: string, parse: (raw: string) => string | null): string | null {
  const existing = appStorageGet(key);
  if (existing !== null) return existing;
  const raw = readLocalValue(legacyKey);
  if (raw === null) return null;
  // A removal storage refuses leaves the legacy key; adoption is idempotent.
  removeLocalValue(legacyKey);
  const value = parse(raw);
  if (value !== null) appStorageSet(key, value);
  return value;
}
export function hydrateAppStorage(backend: BackendKey = HOME_BACKEND): Promise<boolean> {
  const store = storeFor(backend);
  if (store.hydrated) return Promise.resolve(true);
  if (store.loading) return store.loading;
  const generation = store.generation;
  store.loading = (async () => {
    try {
      const server = await readBeforeDeadline(withBackendTarget(backend, () => GetUIState()), COMPUTER_READ_DEADLINE_MS);
      if (stores.get(backend) !== store || store.generation !== generation) return false;
      for (const [key, value] of Object.entries(server ?? {})) {
        // Existing local state and a deletion made during migration win.
        if (typeof value === 'string' && !store.bucket.has(key) && !store.touched.has(key)) store.bucket.set(key, value);
      }
      store.hydrated = true;
      store.touched.clear();
      persist(store);
      return true;
    } catch { return false; } finally { store.loading = null; }
  })();
  return store.loading;
}
export function isAppStorageHydrated(backend: BackendKey = HOME_BACKEND): boolean { return storeFor(backend).hydrated; }
/** Writes are synchronous; retained as the caller's explicit durability boundary. */
export async function flushAppStorage(_backend: BackendKey = HOME_BACKEND): Promise<void> {}

// Invalidate a legacy migration from the departed host, retaining this
// frontend's layout. Entity detach closes that host's panes separately.
onPurgeClientState((scope) => {
  for (const store of stores.values()) if (scope === null || scope === store.backend) ++store.generation;
});
export function reinitAppStorageForTest(): void { stores.clear(); saveFailureShown = false; }
export function resetAppStorageForTest(): void {
  for (const backend of new Set([HOME_BACKEND, ...stores.keys()])) {
    try {
      localStorage.removeItem(keyFor(BUCKET_KEY, backend));
      localStorage.removeItem(keyFor(MIGRATED_KEY, backend));
    } catch { /* absent storage */ }
  }
  reinitAppStorageForTest();
}
