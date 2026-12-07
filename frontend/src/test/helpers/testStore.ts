import { createStore, type Store } from '../../lib/utils/store.svelte';

// Every store testStore() made in this file, reset after every test.
const made: Store[] = [];

/** An isolated store for a factory under test (`createX(testStore())`).
 * It resets after every test as a FIRST step (config/testResets.ts),
 * while the binding mocks its cleanups may call are still installed. */
export function testStore(): Store {
  const store = createStore();
  made.push(store);
  return store;
}

/** Between-test step: resets every store testStore() made. */
export function resetTestStores(): void {
  const errors: unknown[] = [];
  for (const store of made) {
    try {
      store.reset();
    } catch (error) {
      errors.push(error);
    }
  }
  if (errors.length === 1) throw errors[0];
  if (errors.length > 1) throw new AggregateError(errors, 'test store reset failed');
}
