// Guarded web storage for best-effort keys. A browser can refuse storage
// outright (disabled, blocked site data, a sandboxed frame), and then even
// reading the global, `typeof localStorage` included, throws. Here refused
// or absent storage reads as empty, and a refused write or removal answers
// false. State that must fail closed (credentials, trust, membership) reads
// storage directly so a refusal stops its operation
// (`lib/rawStorage.static.test.ts`).
//
// A leaf module: transport code uses it and cannot import a store.

export type StorageArea = 'localStorage' | 'sessionStorage';

function storageArea(area: StorageArea): Storage | null {
  try { return globalThis[area] ?? null; } catch { return null; }
}

export function storageAvailable(area: StorageArea = 'localStorage'): boolean {
  return storageArea(area) !== null;
}

export function readStorageValue(key: string, area: StorageArea = 'localStorage'): string | null {
  try { return storageArea(area)?.getItem(key) ?? null; } catch { return null; }
}

export function writeStorageValue(key: string, value: string, area: StorageArea = 'localStorage'): boolean {
  try {
    const storage = storageArea(area);
    storage?.setItem(key, value);
    return storage !== null;
  } catch { return false; }
}

export function removeStorageValue(key: string, area: StorageArea = 'localStorage'): boolean {
  try {
    const storage = storageArea(area);
    storage?.removeItem(key);
    return storage !== null;
  } catch { return false; }
}

/** The stored keys that start with `prefix`, read as one snapshot. */
export function storageKeysWithPrefix(prefix: string, area: StorageArea = 'localStorage'): string[] {
  const keys: string[] = [];
  try {
    const storage = storageArea(area);
    if (!storage) return keys;
    for (let i = 0; i < storage.length; i++) {
      const key = storage.key(i);
      if (key?.startsWith(prefix)) keys.push(key);
    }
  } catch { return keys; }
  return keys;
}
