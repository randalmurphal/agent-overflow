// A module that registers into another at boot through store.wiring, for
// test/resetRegistryWiring.test.ts.
import { createStore } from '../../lib/utils/store.svelte';
import { hubEntries, joinHub } from './wiringHub';

const store = createStore();
const wiring = store.wiring((life) => {
  life.add(joinHub('wired'));
});

/** What is registered in the hub now. */
export function registered(): string[] {
  return hubEntries();
}

/** Installs the module's registration. */
export function wireFixture(): () => void {
  return wiring();
}
