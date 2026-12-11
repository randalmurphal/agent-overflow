// Preferences owned by this frontend, independent of any paired computer.
// These values survive forgetting the first host and remain writable while
// every host is offline. Never store credentials here.
import { addErrorToast } from './toast.svelte';
import { createStore, type Cell } from '../utils/store.svelte';
import { createLifetime } from '../utils/lifetime';
import { readStorageValue, removeStorageValue } from '../utils/webStorage';

const PREFIX = 'agent-overflow:frontend:';
const store = createStore();
const failureShown = store.value(() => false);

/**
 * Writes state the person would miss to browser storage. The first failure
 * of a streak toasts `message` with the error; a success ends the streak.
 * Answers whether the write landed; a refusal never throws.
 */
export function saveReported(failed: Cell<boolean>, message: string, write: (storage: Storage) => void): boolean {
  try {
    write(localStorage);
    failed.current = false;
    return true;
  } catch (err) {
    if (!failed.current) {
      failed.current = true;
      addErrorToast(message, err);
    }
    return false;
  }
}

export function readFrontendValue(key: string): unknown {
  const raw = readStorageValue(PREFIX + key);
  if (raw === null) return null;
  try {
    return JSON.parse(raw);
  } catch {
    return null;
  }
}

export function writeFrontendValue(key: string, value: unknown): boolean {
  return saveReported(failureShown, 'This device could not save its preferences. Changes may be lost when the app closes.',
    (storage) => storage.setItem(PREFIX + key, JSON.stringify(value)));
}

/** Answers whether the key is gone; refused storage answers false. */
export function removeFrontendValue(key: string): boolean {
  return removeStorageValue(PREFIX + key);
}

/** Other windows of this frontend share preferences through the browser. */
export function onFrontendValueChanged(key: string, changed: () => void): () => void {
  const receive = (event: StorageEvent) => {
    if (event.storageArea !== localStorage) return;
    if (event.key === null || event.key === PREFIX + key) changed();
  };
  const life = createLifetime();
  life.listen(window, 'storage', receive);
  return life.dispose;
}
