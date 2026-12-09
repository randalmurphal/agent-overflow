// Selected account and generation belong to a computer and provider.
import { SvelteMap } from 'svelte/reactivity';
import type { ProviderAccountEvent } from '../types/events';

import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { onBackendDetached } from '../transport/backends';
import { compositeKey } from '../utils/compositeKey';
import { createStore } from '../utils/store.svelte';

type Provider = ProviderAccountEvent['provider'];
type Account = ProviderAccountEvent['account'] & {
  accountId?: string;
  generation?: number;
};

const store = createStore();
const accounts = store.collection(new SvelteMap<string, Account>());
const generations = store.collection(new Map<string, number>());

export function setProviderAccount(
  provider: Provider,
  account: ProviderAccountEvent['account'],
  accountId?: string,
  generation?: number,
  backend: BackendKey = HOME_BACKEND,
): void {
  const key = compositeKey(backend, provider);
  if (generation !== undefined && (generations.get(key) ?? 0) > generation) return;
  accounts.set(key, { ...account, accountId, generation });
  if (generation !== undefined) generations.set(key, generation);
}

export function getProviderAccount(provider: Provider, backend: BackendKey = HOME_BACKEND): Account | null {
  const key = compositeKey(backend, provider);
  return accounts.get(key) ?? null;
}

export function clearProviderAccount(provider: Provider, generation?: number, backend: BackendKey = HOME_BACKEND): void {
  const key = compositeKey(backend, provider);
  if (generation !== undefined && (generations.get(key) ?? 0) > generation) return;
  accounts.delete(key);
  if (generation !== undefined) generations.set(key, generation);
}

onBackendDetached(({ backendId }) => {
  const prefix = compositeKey(backendId, '');
  for (const key of accounts.keys()) {
    if (key.startsWith(prefix)) accounts.delete(key);
  }
  for (const key of generations.keys()) {
    if (key.startsWith(prefix)) generations.delete(key);
  }
});
