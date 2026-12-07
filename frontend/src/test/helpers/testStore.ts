import { createStore, type Store } from '../../lib/utils/store.svelte';

// The stores testStore() made since the last between-test step.
const made: Store[] = [];

/** An isolated store for a factory under test (`createX(testStore())`),
 * made in a test or its hooks. It resets once, after the test that made it,
 * as a FIRST step (config/testResets.ts), while the binding mocks its
 * cleanups may call are still installed. */
export function testStore(): Store {
  const store = createStore();
  made.push(store);
  return store;
}

/** Between-test step: resets the stores made since it last ran, and lets
 * them go. */
export function resetTestStores(): void {
  const errors: unknown[] = [];
  for (const store of made.splice(0)) {
    try {
      store.reset();
    } catch (error) {
      errors.push(error);
    }
  }
  if (errors.length === 1) throw errors[0];
  if (errors.length > 1) throw new AggregateError(errors, 'test store reset failed');
}
