import { onTestFinished } from 'vitest';
import { createStore, type Store } from '../../lib/utils/store.svelte';

/** An isolated store for a factory under test (`createX(testStore())`),
 * reset when the test that made it finishes. Call it inside a test. */
export function testStore(): Store {
  const store = createStore();
  onTestFinished(() => store.reset());
  return store;
}
