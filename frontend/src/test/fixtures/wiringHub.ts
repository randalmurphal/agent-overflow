// A module others register into, for test/resetRegistryWiring.test.ts: a
// reset between tests clears its registry, a restart of it alone keeps it.
import { createStore } from '../../lib/utils/store.svelte';

const store = createStore();
const entries = store.registry(new Set<string>());

/** Registers `entry`; returns the release. */
export function joinHub(entry: string): () => void {
  entries.add(entry);
  return () => {
    entries.delete(entry);
  };
}

export function hubEntries(): string[] {
  return [...entries];
}
