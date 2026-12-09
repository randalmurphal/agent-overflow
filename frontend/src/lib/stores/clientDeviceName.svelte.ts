import { readFrontendValue, writeFrontendValue, onFrontendValueChanged } from './frontendStorage';
import { suggestDeviceLabel } from '../utils/deviceLabel';
import { createStore } from '../utils/store.svelte';

const KEY = 'device-name';
function read(): string | null {
  const value = readFrontendValue(KEY);
  return typeof value === 'string' && Array.from(value).length <= 80 && !/\p{Cc}/u.test(value)
    ? value.trim() : null;
}
const store = createStore();
const saved = store.state(() => read());
const status = store.state(() => '');
const listeners = store.collection(new Set<() => void>());

export function clientDeviceName(): string { return saved.current || suggestDeviceLabel(); }
export function hasClientDeviceName(): boolean { return saved.current !== null; }
export function clientDeviceNameStatus(): string { return status.current; }
export function setClientDeviceNameStatus(value: string): void { status.current = value; }

export function saveClientDeviceName(value: string): void {
  const name = value.trim();
  if (Array.from(name).length > 80 || /\p{Cc}/u.test(name)) {
    throw new Error('Use a device name of 80 characters or fewer without control characters.');
  }
  if (!writeFrontendValue(KEY, name)) throw new Error('Could not save this device’s name.');
  saved.current = name;
  for (const listener of listeners) listener();
}

export function onClientDeviceNameChanged(listener: () => void): () => void {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

// Lasts the page: another window's rename, never undone by a reset.
onFrontendValueChanged(KEY, () => {
  saved.current = read();
  for (const listener of listeners) listener();
});
