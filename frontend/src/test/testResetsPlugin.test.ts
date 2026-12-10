import { describe, expect, it } from 'vitest';
import { asTransformed } from '../../scripts/knipResetExports';
import { createStore } from '../lib/utils/store.svelte';
import { calledByName, moduleKey, refuseTopLevelHooks, registration, workerOwnedSvelteTimer } from './config/testResetsPlugin';
import { WORKER_TIMEOUT_KEY } from './config/sharedWorkerKeys';
import { RESET_REGISTRY_KEY } from './config/testResets';

const STORE = 'src/lib/stores/example.svelte.ts';

/** Runs a registration line against `registry`, with the module's locals. */
function evaluate(line: string, locals: Record<string, unknown>, registry: unknown): void {
  const key = Symbol.for(RESET_REGISTRY_KEY);
  const holder = globalThis as { [key: symbol]: unknown };
  const installed = holder[key];
  holder[key] = registry;
  try {
    new Function(...Object.keys(locals), line)(...Object.values(locals));
  } finally {
    holder[key] = installed;
  }
}

describe('registration', () => {
  it('runs by name only the reset exports that take no required argument', () => {
    const line = registration(STORE, [
      'export function resetCountForTest() {}',
      'export function resetToForTest(value) {}',
      'export function clearWithDefaultForTest(value = 1, ...rest) {}',
      'const resetLocalForTest = () => {};',
      'export const clearAliasForTest = resetLocalForTest;',
      'export function count() {}',
    ].join('\n'));
    const seen: unknown[] = [];
    evaluate(line!, { resetCountForTest: 1, resetToForTest: 2, clearWithDefaultForTest: 3, clearAliasForTest: 4 }, {
      loaded: (...args: unknown[]) => seen.push(args),
    });
    expect(seen).toEqual([[STORE, { resetCountForTest: 1, clearWithDefaultForTest: 3, clearAliasForTest: 4 }, ['resetCountForTest', 'clearWithDefaultForTest', 'clearAliasForTest']]]);
  });

  it('follows an export list to the local it names', () => {
    const line = registration(STORE, 'function reset() {}\nexport { reset as resetAllForTest };');
    const seen: unknown[] = [];
    evaluate(line!, { reset: 'fn' }, { loaded: (...args: unknown[]) => seen.push(args) });
    expect(seen).toEqual([[STORE, { resetAllForTest: 'fn' }, ['resetAllForTest']]]);
  });

  it('fails loudly when the registry is not installed', () => {
    const line = registration(STORE, 'export function resetCountForTest() {}');
    expect(() => evaluate(line!, { resetCountForTest: 1 }, undefined)).toThrow(
      `the test reset registry is not installed: the setup file must import src/test/resetRegistry.ts before ${STORE} loads`,
    );
  });

  it('rejects a reset export whose arguments it cannot see', () => {
    expect(() => registration(STORE, 'export const resetCountForTest = makeReset();')).toThrow(
      'cannot tell whether resetCountForTest takes an argument: declare it as a function',
    );
  });

  it('rejects a plural ForTests reset export that would silently skip between-test reset', () => {
    expect(() => registration(STORE, 'export function resetCountForTests() {}')).toThrow(
      `${STORE} exports resetCountForTests, which misses the between-test reset name pattern: rename it to singular ...ForTest so the test reset registry runs it`,
    );
  });

  it('rejects an export testResets.ts names that the module does not have', () => {
    expect(() => registration('src/test/helpers/backends.ts', 'export function stageBackend() {}')).toThrow(
      'testResets.ts names resetStagedBackends in src/test/helpers/backends.ts, which does not export it',
    );
  });

  it('passes only the exports a step calls and the resets that run by name', () => {
    const key = 'src/lib/stores/transportStatus.svelte.ts';
    const line = registration(key, [
      'export function __setTransportStatusForTest(status) {}',
      'export function __setTransportHelloForTest(next, backend) {}',
      'export function resetOtherForTest() {}',
      'export function transportStatus() {}',
    ].join('\n'));
    const seen: unknown[] = [];
    evaluate(line!, { __setTransportStatusForTest: 1, __setTransportHelloForTest: 5, resetOtherForTest: 3, transportStatus: 4 }, {
      loaded: (...args: unknown[]) => seen.push(args),
    });
    // The step's export, and the reset that runs by name; not the module's
    // other exports.
    expect(seen).toEqual([[key, { resetOtherForTest: 3, __setTransportStatusForTest: 1 }, ['resetOtherForTest']]]);
  });

  it('registers the wiring exports to run at load and before every test, and refuses one that takes an argument', () => {
    const line = registration(STORE, [
      'export function wireExample() {}',
      'export function wiredCount() {}',
      'export function resetOtherForTest() {}',
    ].join('\n'));
    const seen: unknown[] = [];
    evaluate(line!, { wireExample: 1, resetOtherForTest: 2 }, { loaded: (...args: unknown[]) => seen.push(args) });
    expect(seen).toEqual([[STORE, { resetOtherForTest: 2, wireExample: 1 }, ['resetOtherForTest'], [], ['wireExample']]]);
    expect(calledByName(STORE, 'export function wireExample() {}').passed).toEqual(new Map([['wireExample', 'wireExample']]));
    expect(() => registration(STORE, 'export function wireExample(store) {}')).toThrow(
      `${STORE} exports wireExample, a wiring the test reset registry installs before every test with no argument: take none`,
    );
  });

  it('refuses a wiring exported other than as a function declaration under its own name', () => {
    for (const source of [
      'export const wireExample = () => wiring();',
      'function install() {}\nexport { install as wireExample };',
      'export let wireExample = function () {};',
    ]) {
      expect(() => registration(STORE, source), source).toThrow(
        `${STORE} exports wireExample, a wiring, other than as \`export function wireExample()\``,
      );
    }
  });

  it('has a source module without resets say when it has loaded, and leaves a package alone', () => {
    const line = registration(STORE, 'export function count() {}');
    let settled = 0;
    evaluate(line!, {}, { settled: () => settled++ });
    expect(settled).toBe(1);
    expect(registration('some-package/index.js', 'export function resetCountForTest() {}')).toBeNull();
  });
});

describe('store registration', () => {
  const reset = () => {};
  const other = () => {};

  it('registers a top-level store by its binding, ahead of the reset exports, kept alive by the module\'s own exports', () => {
    const line = registration(STORE, [
      "import { createStore } from '../utils/store.svelte';",
      "import { helper } from './helper';",
      'const store = createStore();',
      'export function getCount() {}',
      'export const { getMinuteNow, nested: { deep } } = make(store);',
      'export const [first, ...rest] = pair(store);',
      'export function resetOtherForTest() {}',
      'export { helper };',
      'function factory() { const local = createStore(); return local; }',
    ].join('\n'));
    const seen: unknown[] = [];
    const restart = () => {};
    evaluate(line!, { store: { reset, restart }, resetOtherForTest: other, getCount: 1, getMinuteNow: 2, deep: 3, first: 5, rest: 6, helper: 4 }, {
      loaded: (...args: unknown[]) => seen.push(args),
    });
    // The function-local store is not registered; the imported helper does
    // not own this module. The restart a mid-test reset runs sits beside
    // the reset.
    expect(seen).toStrictEqual([[STORE, { store: reset, 'store#restart': restart, resetOtherForTest: other }, ['store', 'resetOtherForTest'], [1, 2, 3, 5, 6, other]]]);
  });

  it('finds createStore imported under another name or through a namespace', () => {
    for (const source of [
      "import { createStore as makeStore } from '$lib/utils/store.svelte.ts';\nconst cells = makeStore();\nexport function read() {}",
      "import * as stores from '../../lib/utils/store.svelte';\nconst cells = stores.createStore();\nexport function read() {}",
    ]) {
      const seen: unknown[] = [];
      evaluate(registration(STORE, source)!, { cells: { reset }, read: 1 }, { loaded: (...args: unknown[]) => seen.push(args) });
      expect(seen).toEqual([[STORE, { cells: reset }, ['cells'], [1]]]);
    }
  });

  it('resolves a relative import against the importing module', () => {
    for (const [key, from] of [
      ['src/lib/utils/scroll/intent.ts', '../store.svelte'],
      ['src/lib/utils/grid.ts', './store.svelte'],
      ['src/lib/utils/scroll/grid.ts', '../../utils/store.svelte.ts'],
      [STORE, '../utils/store.svelte'],
    ]) {
      const source = `import { createStore } from '${from}';\nconst store = createStore();\nexport function read() {}`;
      expect(calledByName(key, source).stores, `${key} importing ${from}`).toEqual(new Map([['store', 'store.reset']]));
    }
    // Another utils/store.svelte that is not the primitive.
    const other = "import { createStore } from './store.svelte';\nconst store = createStore();\nexport function read() {}";
    expect(calledByName('src/lib/components/utils/example.ts', other).stores).toEqual(new Map());
  });

  it('ignores a createStore that is not the store primitive\'s', () => {
    const plain = { auto: [], passed: new Map(), stores: new Map(), owners: [], wires: [] };
    expect(calledByName(STORE, "import { createStore } from 'redux';\nconst store = createStore();")).toEqual(plain);
    expect(calledByName(STORE, 'function createStore() {}\nconst store = createStore();')).toEqual(plain);
  });

  it('refuses a store made at module load other than as a bound const', () => {
    const imports = "import { createStore } from '../utils/store.svelte';\nimport * as stores from '../utils/store.svelte';\n";
    for (const body of [
      'export const { getTicks } = createClock(createStore());',
      'const clock = createClock(stores.createStore());\nexport function read() {}',
      'let store = createStore();\nexport function read() {}',
      'const holder = { store: createStore() };\nexport function read() {}',
      'export default createStore();',
      'const store = createStore();\nconst other = createStore().state(() => 0);\nexport function read() {}',
    ]) {
      expect(() => calledByName(STORE, imports + body), body).toThrow(
        `${STORE} calls createStore() at module load other than as \`const store = createStore()\``,
      );
    }
    // A call in a function body, a method or a class runs later, not at load.
    expect(() => calledByName(STORE, imports + [
      'export function make() { return createStore(); }',
      'export const later = () => createClock(createStore());',
      'export class Holder { store = createStore(); }',
    ].join('\n'))).not.toThrow();
    // A static field or block runs as the class loads.
    for (const body of ['export class Holder { static store = createStore(); }', 'export class Holder { static { createStore(); } }']) {
      expect(() => calledByName(STORE, imports + body), body).toThrow(`${STORE} calls createStore() at module load`);
    }
  });

  it('refuses a store lifetime acquired at module load (directly, via factory, or via alias), and allows it on use', () => {
    const line = registration(STORE, [
      "import { createStore } from '../utils/store.svelte';",
      'const store = createStore();',
      'export function read() {}',
    ].join('\n'))!;
    const loaded = () => {};

    // Top-level acquisition, factory acquisition, and alias acquisition all fail at load.
    const direct = createStore();
    direct.lifetime.add(() => {});
    expect(() => evaluate(line, { store: direct, read: 1 }, { loaded })).toThrow(`${STORE} uses a store's lifetime at module load`);

    const fromFactory = createStore();
    const createClock = (s: ReturnType<typeof createStore>) => {
      s.lifetime.add(() => {});
      return { read: () => 1 };
    };
    createClock(fromFactory);
    expect(() => evaluate(line, { store: fromFactory, read: 1 }, { loaded })).toThrow(`${STORE} uses a store's lifetime at module load`);

    const viaAlias = createStore();
    const life = viaAlias.lifetime;
    life.add(() => {});
    expect(() => evaluate(line, { store: viaAlias, read: 1 }, { loaded })).toThrow(`${STORE} uses a store's lifetime at module load`);

    // Holding a reference to `store.lifetime` or acquiring inside a function passes at load.
    const lazy = createStore();
    const held = lazy.lifetime;
    expect(held.size).toBe(0);
    const seen: unknown[] = [];
    evaluate(line, { store: lazy, read: 1 }, { loaded: (...args: unknown[]) => seen.push(args) });
    expect(seen).toHaveLength(1);
    held.add(() => {});
    expect(held.size).toBe(1);
    lazy.reset();
    direct.reset();
    fromFactory.reset();
    viaAlias.reset();
  });

  it('counts a default export as an owner, and refuses a store module that exports nothing of its own', () => {
    const imports = "import { createStore } from '../utils/store.svelte';\nimport { helper } from './helper';\nconst store = createStore();\n";
    expect(calledByName(STORE, imports + 'export default function read() {}').owners).toEqual(['read']);
    expect(calledByName(STORE, imports + 'function read() {}\nexport default read;').owners).toEqual(['read']);
    for (const body of ['export default () => 0;', 'export { helper };', '']) {
      expect(() => calledByName(STORE, imports + body), body).toThrow(
        `${STORE} has a createStore() binding but exports no binding of its own`,
      );
    }
  });

  it('reads the module as the Svelte compiler emits it', async () => {
    const path = '/repo/frontend/src/lib/stores/example.svelte.ts';
    const code = await asTransformed(path, [
      "import { createStore, type Store } from '../utils/store.svelte';",
      'function createClock(store: Store) {',
      '  let ticks = $state(0);',
      '  return { getTicks: () => ticks + store.lifetime.size };',
      '}',
      'const store = createStore();',
      'export const { getTicks } = createClock(store);',
    ].join('\n'));
    expect(calledByName(STORE, code)).toEqual({ auto: ['store'], passed: new Map(), stores: new Map([['store', 'store.reset']]), owners: ['getTicks'], wires: [] });
  });

  it('lets testResets.ts name a store binding as it names an export', () => {
    // FIRST names reviewPane's store, a store binding.
    const first = calledByName('src/lib/stores/reviewPane.svelte.ts', [
      "import { createStore } from '../utils/store.svelte';",
      'const store = createStore();',
      'export function read() {}',
    ].join('\n'));
    expect(first).toEqual({
      auto: [],
      passed: new Map(),
      stores: new Map([['store', 'store.reset']]),
      owners: ['read'],
      wires: [],
    });
  });
});

describe('refuseTopLevelHooks', () => {
  const HELPER = 'src/lib/utils/helper.ts';

  it('refuses a helper that registers a hook at its top level, however it imports it', () => {
    for (const code of [
      "import { beforeEach } from 'vitest';\nbeforeEach(() => {});",
      "import { afterAll as done } from 'vitest';\ndone(() => {});",
      "import * as v from 'vitest';\nv.afterEach(() => {});",
      "import { beforeEach } from 'vitest';\nif (typeof window !== 'undefined') beforeEach(() => {});",
      "import { afterEach } from 'vitest';\n{ afterEach(() => {}); }",
    ]) {
      expect(() => refuseTopLevelHooks(HELPER, code), code).toThrow(`${HELPER} calls`);
    }
  });

  it('allows a hook a function registers, a setup file, and a hook of another module', () => {
    expect(() => refuseTopLevelHooks(HELPER, "import { beforeEach } from 'vitest';\nexport function install() { beforeEach(() => {}); }")).not.toThrow();
    expect(() => refuseTopLevelHooks('src/test/setup.browser.ts', "import { afterAll } from 'vitest';\nafterAll(() => {});")).not.toThrow();
    expect(() => refuseTopLevelHooks(HELPER, "import { beforeEach } from './hooks';\nbeforeEach(() => {});")).not.toThrow();
  });
});

describe('workerOwnedSvelteTimer', () => {
  const EVENTS = 'export function clearSlot(slot) { setTimeout(() => { slot.value = null; }, 0); }';

  /** Runs the rewritten module's one timer call, with `local` as the module's setTimeout. */
  function timerOf(code: string, worker: unknown, local: unknown): void {
    const key = Symbol.for(WORKER_TIMEOUT_KEY);
    const holder = globalThis as { [key: symbol]: unknown };
    const installed = holder[key];
    if (worker === undefined) delete holder[key];
    else holder[key] = worker;
    try {
      new Function('setTimeout', `${code.replace('export ', '')}\nclearSlot({});`)(local);
    } finally {
      if (installed === undefined) delete holder[key];
      else holder[key] = installed;
    }
  }

  it("puts Svelte's one event-slot timer on the worker's own setTimeout, and on the module's without one", () => {
    const code = workerOwnedSvelteTimer(EVENTS);
    const worker: string[] = [];
    const local: string[] = [];
    timerOf(code, () => worker.push('worker'), () => local.push('local'));
    expect([worker, local]).toEqual([['worker'], []]);
    timerOf(code, undefined, () => local.push('local'));
    expect(local).toEqual(['local']);
  });

  it('refuses a module that does not call setTimeout exactly once', () => {
    expect(() => workerOwnedSvelteTimer('export const none = 1;')).toThrow('calls setTimeout 0 times');
    expect(() => workerOwnedSvelteTimer(`${EVENTS}\nsetTimeout(() => {}, 1);`)).toThrow('calls setTimeout 2 times');
  });
});

describe('moduleKey', () => {
  const root = '/repo/frontend';
  it('names source modules from frontend/ and packages from node_modules/', () => {
    expect(moduleKey(root, '/repo/frontend/src/lib/stores/a.svelte.ts')).toBe('src/lib/stores/a.svelte.ts');
    expect(moduleKey(root, '/repo/frontend/node_modules/.pnpm/x@1/node_modules/@scope/x/src/pure.js')).toBe('@scope/x/src/pure.js');
  });

  it('never registers a test file or a file outside src/', () => {
    expect(moduleKey(root, '/repo/frontend/src/lib/a.test.ts')).toBeNull();
    expect(moduleKey(root, '/repo/frontend/src/lib/a.browser.test.ts')).toBeNull();
    expect(moduleKey(root, '/repo/frontend/vitest.config.ts')).toBeNull();
  });
});
