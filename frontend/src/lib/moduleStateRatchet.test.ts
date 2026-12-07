// Freezes the module state under lib/stores/ that no createStore()
// (utils/store.svelte.ts) owns, and the hand-written reset...ForTest exports.
// New state goes in a store; a migrated module leaves the baseline in the
// same change.

import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../test/sourceScan';
import { compareToBaseline } from '../test/lifetimeSourceScan';
import { describeModuleState, MODULE_STATE_POINTER, scanModuleState, type ModuleStateSite } from '../test/moduleStateSourceScan';
import baseline from '../test/moduleStateRatchetBaseline.json';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/lib/stores/**/*.ts', '!**/*.{test,spec}.ts', '!**/*.manual.ts', '!**/*.d.ts'],
  { query: '?raw', import: 'default', eager: true },
));

const keys = (sites: ModuleStateSite[]) => sites.map((site) => site.key);

describe('module state source scan', () => {
  it('finds each kind of unowned module state', () => {
    const sites = scanModuleState('lib/stores/sample.svelte.ts', `
      import { SvelteMap } from 'svelte/reactivity';
      let count = $state(0);
      const snapshot = $state.raw<ReadonlySet<string>>(new Set()) as ReadonlySet<string>;
      let timer: number | null = null;
      var legacy = 1, { a, b: [c] } = pair();
      const byId = new SvelteMap<string, number>();
      const seen = new Set<string>();
      const seeded = new Map([['a', 1]]);
      const queue: string[] = [];
      const pendingByRank: Array<string | undefined> = [];
      const counters = { hits: 0 };
      const cache: Record<string, number> = {};
      export function push(id: string) {
        queue.push(id);
        seeded.set(id, 2);
        pendingByRank[0] ??= id;
        counters.hits++;
        delete (cache as Record<string, number>)[id];
      }
      export function resetSampleForTest() {}
      export const clearSampleForTest = () => {};
      function teardown() {}
      export { teardown as __teardownSampleForTest };
    `);
    expect(keys(sites)).toEqual([
      'lib/stores/sample.svelte.ts|state|count',
      'lib/stores/sample.svelte.ts|state|snapshot',
      'lib/stores/sample.svelte.ts|binding|timer',
      'lib/stores/sample.svelte.ts|binding|legacy',
      'lib/stores/sample.svelte.ts|binding|a',
      'lib/stores/sample.svelte.ts|binding|c',
      'lib/stores/sample.svelte.ts|collection|byId',
      'lib/stores/sample.svelte.ts|collection|seen',
      'lib/stores/sample.svelte.ts|collection|seeded',
      'lib/stores/sample.svelte.ts|collection|queue',
      'lib/stores/sample.svelte.ts|collection|pendingByRank',
      'lib/stores/sample.svelte.ts|collection|counters',
      'lib/stores/sample.svelte.ts|collection|cache',
      'lib/stores/sample.svelte.ts|reset|resetSampleForTest',
      'lib/stores/sample.svelte.ts|reset|clearSampleForTest',
      'lib/stores/sample.svelte.ts|reset|__teardownSampleForTest',
    ]);
    expect(sites.map((site) => site.line)).toEqual([3, 4, 5, 6, 6, 6, 7, 8, 9, 10, 11, 12, 13, 21, 22, 24]);
    expect(describeModuleState(sites[0])).toBe(`lib/stores/sample.svelte.ts:3: state count\n    key: ${sites[0].key}`);
  });

  it('ignores store cells, lookup tables, weak collections, local state, comments and strings', () => {
    expect(scanModuleState('lib/stores/sample.svelte.ts', `
      import { createStore } from '../utils/store.svelte';
      // let leaked = $state(0); const seen = new Set();
      const doc = 'let leaked = $state(0)';
      const store = createStore();
      const count = store.state(() => 0);
      const byId = store.collection(new Map<string, number>());
      const NAMES = new Set(['a', 'b']);
      const ORDER = ['a', 'b'];
      const CONFIG = { limit: 10 };
      const frozen = Object.freeze(new Map([['a', 1]]));
      const owners = new WeakMap<object, string>();
      const doubled = $derived(count.current * 2);
      export function read(name: string) {
        let local = $state(0);
        const scratch = new Set<string>();
        scratch.add(name);
        owners.set({}, name);
        return NAMES.has(name) && ORDER.includes(name) && CONFIG.limit > 0;
      }
      function resetHelperForTest() {}
    `)).toEqual([]);
  });

  it('fails a new site and a renamed site, and a stale baseline entry', () => {
    const before = scanModuleState('lib/stores/sample.ts', 'let count = 0;');
    const frozen = keys(before);
    expect(compareToBaseline(before, frozen)).toEqual({ unexpected: [], stale: [] });

    const added = scanModuleState('lib/stores/sample.ts', 'let count = 0;\nlet leak = $state(0);');
    expect(keys(compareToBaseline(added, frozen).unexpected)).toEqual(['lib/stores/sample.ts|state|leak']);

    const renamed = scanModuleState('lib/stores/sample.ts', 'let total = 0;');
    expect(compareToBaseline(renamed, frozen)).toEqual({ unexpected: renamed, stale: frozen });

    expect(compareToBaseline([], frozen)).toEqual({ unexpected: [], stale: frozen });
  });
});

describe('module state ratchet', () => {
  const sites = sources.files(/\.ts$/).flatMap((file) => scanModuleState(repoPath(file), sources.text(file)));
  const { unexpected, stale } = compareToBaseline(sites, baseline);

  it('adds no module state outside a store', () => {
    expect(
      unexpected.map(describeModuleState),
      `New module state outside a store. ${MODULE_STATE_POINTER} A site that was only renamed keeps its exemption `
        + 'by replacing its old key in src/test/moduleStateRatchetBaseline.json with the key printed here.',
    ).toEqual([]);
  });

  it('keeps no baseline entry for state that is gone', () => {
    expect(stale, 'Delete these keys from src/test/moduleStateRatchetBaseline.json; the baseline only shrinks.').toEqual([]);
  });

  it('keeps the baseline sorted and unique', () => {
    expect(baseline).toEqual([...new Set(baseline)].sort());
  });
});
