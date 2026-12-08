// Usage events invalidate persisted queries; no token or cost totals live here.
// Listeners exist only while a usage surface is mounted: thread listeners for
// one thread's query, global listeners for aggregate queries, which every
// thread's usage changes.
import { createStore } from '../utils/store.svelte';

type ThreadListener = (error?: string) => void;
type GlobalListener = () => void;

const store = createStore();
const listeners = store.collection(new Map<string, Set<ThreadListener>>());
const globalListeners = store.collection(new Set<GlobalListener>());

export function onThreadUsageRefresh(threadId: string, listener: ThreadListener): () => void {
  let entries = listeners.get(threadId);
  if (!entries) { entries = new Set(); listeners.set(threadId, entries); }
  entries.add(listener);
  return () => {
    entries.delete(listener);
    if (!entries.size) listeners.delete(threadId);
  };
}

/** Subscribe an aggregate (not thread-scoped) usage surface to every usage change. */
export function onGlobalUsageRefresh(listener: GlobalListener): () => void {
  globalListeners.add(listener);
  return () => { globalListeners.delete(listener); };
}

export function bumpUsageRefresh(threadId: string, error?: string): void {
  for (const listener of listeners.get(threadId) ?? []) listener(error);
  for (const listener of globalListeners) listener();
}

/** Invalidate all mounted usage surfaces after a `usage:thread_cost` gap. */
export function bumpAllUsageRefresh(): void {
  for (const entries of listeners.values()) {
    for (const listener of entries) listener();
  }
  for (const listener of globalListeners) listener();
}
