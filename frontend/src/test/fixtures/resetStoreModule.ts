// A module whose state lives in a createStore() binding and that exports no
// reset, for test/resetRegistryStore.test.ts.
import { createStore } from '../../lib/utils/store.svelte';

const store = createStore();
const count = store.state(() => 0);

export function getCount(): number {
  return count.current;
}

export function bump(): void {
  count.current += 1;
}
