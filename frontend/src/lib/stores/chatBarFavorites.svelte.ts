// Stars are frontend preferences. A legacy host list seeds this device once;
// subsequent edits work offline and never change another frontend's choices.
import { untrack } from 'svelte';
import { isProviderID } from '../types/providers';
import { ListChatBarFavorites, type ChatBarFavorite } from './bindings';
import { readFrontendValue, writeFrontendValue, onFrontendValueChanged } from './frontendStorage';
import { selectedBackend } from './selectedBackend.svelte';
import { backendById, withBackendTarget } from '../transport/backends';
import { hasScope } from '../transport/scopes';
import { createStore } from '../utils/store.svelte';
import { userFacingError } from '../utils/userFacingError';

const KEY = 'chat-bar-favorites';
const LIMIT = 256;
function identity(row: ChatBarFavorite): string { return `${row.kind}:${row.provider ?? ''}:${row.value}`; }
function validated(value: unknown): ChatBarFavorite[] {
  if (!Array.isArray(value)) return [];
  const rows = new Map<string, ChatBarFavorite>();
  for (const raw of value.slice(0, LIMIT)) {
    if (!raw || typeof raw !== 'object' || raw.kind !== 'model'
      || typeof raw.value !== 'string' || !raw.value || raw.value.length > 4096
      || typeof raw.label !== 'string' || raw.label.length > 1024
      || !isProviderID(raw.provider)) continue;
    const row: ChatBarFavorite = { kind: raw.kind, provider: raw.provider, value: raw.value, label: raw.label,
      createdAt: Number.isSafeInteger(raw.createdAt) && raw.createdAt >= 0 ? raw.createdAt : 0 };
    rows.set(identity(row), row);
  }
  return [...rows.values()];
}
function read(): ChatBarFavorite[] | null {
  const saved = readFrontendValue(KEY);
  return saved === null ? null : validated(saved);
}
const store = createStore();
const favorites = store.raw<ChatBarFavorite[] | null>(() => read());
const error = store.state<string | null>(() => null);
const loading = store.value(() => false);
// Replaced by every local or other-window change, so a migration begun
// before it lands nothing.
const revision = store.value(() => ({}));

/** Lazy, one-time migration. A failed seed can retry on the next menu open. */
export function ensureChatBarFavorites(): void {
  untrack(() => {
    if (favorites.current !== null || loading.current) return;
    const backend = selectedBackend();
    const entry = backendById(backend);
    if (!entry || !hasScope('settings:read', backend)) return;
    const version = revision.current;
    loading.current = true;
    error.current = null;
    void withBackendTarget(backend, () => ListChatBarFavorites()).then((rows) => {
      if (version !== revision.current || backendById(backend) !== entry) return;
      // Another window may have saved stars while this migration was in flight.
      favorites.current = read() ?? validated(rows);
      writeFrontendValue(KEY, favorites.current);
    }).catch((reason) => {
      if (version === revision.current && backendById(backend) === entry) error.current = userFacingError(reason);
    }).finally(() => { if (version === revision.current) loading.current = false; });
  });
}

export function peekChatBarFavorites(): ChatBarFavorite[] { return favorites.current ?? []; }
export function peekChatBarFavoritesError(): string | null { return error.current; }

export async function setChatBarFavorite(favorite: ChatBarFavorite, starred: boolean): Promise<void> {
  const row = validated([favorite])[0];
  if (!row) throw new Error('Invalid favorite.');
  const key = identity(row);
  const previous = read() ?? favorites.current ?? [];
  const updated = previous.filter((entry) => identity(entry) !== key);
  if (starred) {
    if (updated.length >= LIMIT) throw new Error('Remove a favorite before adding another.');
    updated.unshift(row);
  }
  if (!writeFrontendValue(KEY, updated)) throw new Error('This device could not save its favorites.');
  revision.current = {};
  loading.current = false;
  error.current = null;
  favorites.current = updated;
}

// Lasts the page: another window's change, never undone by a reset.
onFrontendValueChanged(KEY, () => {
  revision.current = {};
  loading.current = false;
  error.current = null;
  favorites.current = read();
});
