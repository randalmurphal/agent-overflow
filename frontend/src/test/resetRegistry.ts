// Runs the between-test steps of config/testResets.ts for the modules a
// worker loaded. Each module registers itself as it loads (the registration
// config/testResetsPlugin.ts appends to its test transform), so the setup
// file imports no app module. Import this first in a setup file: a module
// that loads before it fails its registration.
//
// The registry is one per realm (a worker of `unit`, the page of
// `browser`, a file of the isolated projects), as the modules it resets
// are: a worker that runs many files evaluates each module once, so a
// module's resets run after every test of every later file too. Vitest
// evaluates each setup file afresh for each test file, and its hooks
// belong to that file: every setup file calls `installFileHooks()`.
//
// It also fails the test that called a binding with no mock installed
// (mocks/bindings-app.ts records each such call here). A call is charged to
// the test running when it was made, or, made between tests, to the test
// that ended last. The check at the end of each test and of each file fails
// on every call recorded since the last check: a call made between tests
// fails the next test, and one a file's modules make after the file ended
// fails the next file run in the same worker. A call made after the last
// file of a worker, or after a file with a context of its own
// (unit-isolated) ended, has no later check to fail.
import { afterAll, afterEach, beforeEach } from 'vitest';
import { FIRST, POSTURE, RESET_REGISTRY_KEY, RESTART_SUFFIX, STORAGE, type Exports, type Step } from './config/testResets';

// A module instance, held weakly: through its exported functions, which
// stay reachable while anything references the instance. An instance
// something still references is reset after every test; one nothing
// references is dropped once it is collected. A store's reset is not
// exported, so the module's own exports (its owners) keep it alive: each
// owner maps to the registered functions in a WeakMap, which holds them
// only while the owner lives.
type Loaded = {
  readonly key: string;
  readonly exports: ReadonlyMap<string, WeakRef<WeakKey>>;
  readonly auto: readonly string[];
  /** The wiring exports, run as it loads and before every test. */
  readonly wires: readonly string[];
};

/** The instance's exports, or null once it has been collected. */
function exportsOf(loaded: Loaded): Exports | null {
  const out: Exports = {};
  for (const [name, ref] of loaded.exports) {
    const value = ref.deref();
    if (value === undefined) return null;
    out[name] = value;
  }
  return out;
}

function weakly(exports: Exports): Map<string, WeakRef<WeakKey>> {
  const held = new Map<string, WeakRef<WeakKey>>();
  for (const [name, value] of Object.entries(exports)) {
    if (typeof value !== 'function') throw new Error(`a registered export must be a function: ${name} is ${typeof value}`);
    held.set(name, new WeakRef(value));
  }
  return held;
}

export type ResetRegistry = {
  /** `owners`: values the module exports, which keep `exports` alive.
   * `wires`: the exports that install its wiring (testResets.ts). */
  loaded(key: string, exports: Exports, auto: readonly string[], owners?: readonly unknown[], wires?: readonly string[]): void;
  /** A source module with nothing to register finished loading. */
  settled(): void;
  /** Keys of the modules loaded in this realm, in load order. */
  keys(): string[];
  /** A binding was called with no mock installed. */
  unansweredBinding(name: string): void;
  /** The unanswered calls recorded since the last check, each with the
   * test it is charged to, and clears them. */
  takeUnansweredBindings(): string[];
  /** Runs the registered FIRST and auto module resets, then installs every
   * loaded module's wiring again, and returns any errors. */
  reset(): Promise<Error[]>;
  /** Restarts the named loaded modules only, in load order, and returns
   * any errors: a mid-test restart of part of the client, which keeps every
   * registration between modules and every wiring. */
  resetModules(keys: readonly string[]): Promise<Error[]>;
  /** Registers the between-test hooks of the test file being collected. */
  installFileHooks(): void;
  /** Whether `installFileHooks` ran since the last call, which clears it. */
  takeFileHooksInstalled(): boolean;
};

type UnansweredCall = { readonly binding: string; readonly during: string };

function unansweredError(calls: readonly string[]): Error | null {
  if (calls.length === 0) return null;
  return new Error(
    `${calls.length} binding call${calls.length === 1 ? '' : 's'} had no mock installed:\n  ${calls.join('\n  ')}\n` +
    'Install an answer with setBindingMock in the test. A test that needs a binding absent installs a mock that rejects with the error the backend gives.',
  );
}

function call(entry: Step, exports: Exports): unknown {
  const fn = exports[entry.name];
  if (typeof fn !== 'function') throw new Error(`${entry.module} exports ${entry.name}, which is not a function`);
  return entry.run === undefined ? fn() : (entry.run as (fn: unknown) => unknown)(fn);
}

function wipeStorage(): void {
  localStorage.clear();
  sessionStorage.clear();
}

function fail(errors: unknown[]): void {
  if (errors.length === 1) throw errors[0];
  if (errors.length > 1) throw new AggregateError(errors, `${errors.length} between-test steps failed`);
}

function createRegistry(): ResetRegistry {
  // In load order. A module evaluated again (after vi.resetModules) is a
  // second instance.
  let modules: Loaded[] = [];
  // POSTURE steps of modules that loaded, in load order, that have not run:
  // a step that reads a module still loading (an import cycle) waits for
  // the next module to load. Steps waiting when a test starts run with the
  // test's own POSTURE.
  let pending: { readonly loaded: Loaded; readonly step: Step }[] = [];
  // Whom an unanswered binding call made now is charged to.
  let during = 'while the test file loaded';
  let file = 'its test file';
  let hooked = false;
  const unanswered: UnansweredCall[] = [];
  const owned = new WeakMap<WeakKey, Exports>();

  function takeUnanswered(): string[] {
    return unanswered.splice(0).map(({ binding, during: at }) => `${binding}, ${at}`);
  }

  async function runSteps(steps: readonly (Step | typeof STORAGE)[], errors: unknown[]): Promise<void> {
    for (const entry of steps) {
      if (entry === STORAGE) {
        wipeStorage();
        continue;
      }
      for (const loaded of modules) {
        if (loaded.key !== entry.module) continue;
        const exports = exportsOf(loaded);
        if (exports === null) continue;
        try {
          await call(entry, exports);
        } catch (error) {
          errors.push(error);
        }
      }
    }
  }

  function runPending(): void {
    while (pending.length > 0) {
      const { loaded, step } = pending[0];
      const exports = exportsOf(loaded);
      try {
        if (exports !== null) call(step, exports);
      } catch (error) {
        if (error instanceof ReferenceError) return;
        throw error;
      }
      pending.shift();
    }
  }

  /** Runs the auto resets, or for `only` the named modules' restarts: a
   * store's `restart` where it has one (RESTART_SUFFIX), which keeps the
   * registrations other modules made into it and its own wiring. */
  async function runAuto(errors: unknown[], only?: ReadonlySet<string>): Promise<void> {
    const ran = new Set<unknown>();
    // A copy: a reset may load a module.
    for (const loaded of modules.slice()) {
      if (only !== undefined && !only.has(loaded.key)) continue;
      const exports = exportsOf(loaded);
      if (exports === null) continue;
      for (const name of loaded.auto) {
        const fn = ((only === undefined ? undefined : exports[`${name}${RESTART_SUFFIX}`]) ?? exports[name]) as () => unknown;
        if (ran.has(fn)) continue;
        ran.add(fn);
        try {
          await fn();
        } catch (error) {
          errors.push(error);
        }
      }
    }
  }

  /** Installs the wiring of every loaded module, in load order. */
  function runWires(errors: unknown[]): void {
    for (const loaded of modules) {
      if (loaded.wires.length === 0) continue;
      const exports = exportsOf(loaded);
      if (exports === null) continue;
      for (const name of loaded.wires) {
        try {
          (exports[name] as () => unknown)();
        } catch (error) {
          errors.push(error);
        }
      }
    }
  }

  function asErrors(errors: unknown[]): Error[] {
    return errors.map((error) => (error instanceof Error ? error : new Error(String(error))));
  }

  async function runResets(): Promise<Error[]> {
    const errors: unknown[] = pending.map(({ loaded, step }) => new Error(
      `${loaded.key} loaded during the test, and its posture step ${step.name} could not run before the test ended: it read a module that was still loading`,
    ));
    pending = [];
    await runSteps(FIRST, errors);
    await runAuto(errors);
    modules = modules.filter((loaded) => exportsOf(loaded) !== null);
    runWires(errors);
    return asErrors(errors);
  }

  async function resetModules(keys: readonly string[]): Promise<Error[]> {
    const loadedKeys = new Set(modules.map((loaded) => loaded.key));
    const errors: unknown[] = keys.filter((key) => !loadedKeys.has(key)).map((key) => new Error(`${key} is not loaded: nothing to reset`));
    await runAuto(errors, new Set(keys));
    return asErrors(errors);
  }

  function installFileHooks(): void {
    hooked = true;
    beforeEach(async ({ task }) => {
      file = task.file.name;
      during = `in "${task.fullTestName}" (${file})`;
      pending = [];
      const errors: unknown[] = [];
      await runSteps(POSTURE, errors);
      fail(errors);
    });

    afterEach(async ({ task }) => {
      const errors: unknown[] = await runResets();
      const calls = unansweredError(takeUnanswered());
      if (calls) errors.push(calls);
      during = `after "${task.fullTestName}" (${task.file.name}) ended`;
      fail(errors);
    });

    afterAll(() => {
      const calls = unansweredError(takeUnanswered());
      during = `after ${file} ended`;
      if (calls) throw calls;
    });
  }

  return {
    loaded(key, exports, auto, owners = [], wires = []) {
      for (const owner of owners) {
        if ((typeof owner === 'object' && owner !== null) || typeof owner === 'function') owned.set(owner, exports);
      }
      const loaded = { key, exports: weakly(exports), auto, wires };
      modules.push(loaded);
      for (const name of wires) pending.push({ loaded, step: { module: key, name } });
      for (const step of POSTURE) if (step.module === key) pending.push({ loaded, step });
      runPending();
    },
    settled() {
      runPending();
    },
    keys: () => [...new Set(modules.filter((loaded) => exportsOf(loaded) !== null).map((loaded) => loaded.key))],
    unansweredBinding(name) {
      unanswered.push({ binding: name, during });
    },
    takeUnansweredBindings: takeUnanswered,
    reset: runResets,
    resetModules,
    installFileHooks,
    takeFileHooksInstalled() {
      const installed = hooked;
      hooked = false;
      return installed;
    },
  };
}

// On the realm's global, where each module's registration line finds it;
// a second evaluation of this module (vi.resetModules) keeps the first.
const realm = globalThis as { [key: symbol]: ResetRegistry | undefined };
export const resetRegistry: ResetRegistry = (realm[Symbol.for(RESET_REGISTRY_KEY)] ??= createRegistry());

/** Registers the between-test hooks for the test file being collected.
 * Every setup file of a project that uses the registry calls it. */
export function installFileHooks(): void {
  resetRegistry.installFileHooks();
}
