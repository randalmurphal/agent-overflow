// A module others register into, whose store a reset clears, for
// test/resetRegistryWiring.test.ts.
import { createStore } from '../../lib/utils/store.svelte';

const store = createStore();
const entries = store.collection(new Set<string>());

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
