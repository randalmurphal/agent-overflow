// Module state that returns to its initial values on `reset()`. Declare a
// module's state through one store; its cells keep their Svelte signals for
// life, so a reset writes initial values into the signals every reader
// (a component, a module-level `$derived`) already tracks.
//
//   const store = createStore();
//   const query = store.state(() => '');
//   const byId = store.collection(new SvelteMap<string, Row>());
//   export function getQuery(): string { return query.current; }
//
// The test transform (src/test/config/testResetsPlugin.ts) resets every
// top-level `const x = createStore()` after each test, so such a module
// needs no `reset...ForTest` export. A factory taking a store
// (`createX(store)`) lets a unit test build an isolated instance on
// `testStore()` (src/test/helpers/testStore.ts).
//
// A reset releases what `store.lifetime` holds, and module code never runs
// again, so acquire on it on first use or in a startup function, never at
// module load. A registration into another module (a listener, an observer,
// a source) is `store.wiring`, which the app installs at boot
// (stores/wireAppStores.ts) and the test registry installs again after
// every reset. The module that takes registrations holds them in
// `store.registry` / `store.registryCell`: a `restart` (one store reset
// alone, mid-test) keeps them and the wiring, as their owners live on.

import { createLifetime, type Lifetime } from './lifetime';

/** A value the store restores to its `init()` at reset. */
export interface Cell<T> {
  current: T;
}

/** The store's lifetime: everything a `Lifetime` does except dispose,
 * which only `reset()` does. A fresh lifetime replaces it after a reset,
 * so a reference held across resets keeps working. */
export type StoreLifetime = Omit<Lifetime, 'dispose'>;

// A required argument no caller can pass, named for the fix, so the call
// fails to type-check with that name in the message.
type Refuse<Found> = [Found] extends [never] ? [] : [use_store_collection_or_a_readonly_raw_cell: never];
// Distributive, with `infer`, so a nullable union and every key and value
// type match (Map is not assignable to Map<unknown, unknown>).
type AnyCollection<T> = T extends ReadonlyMap<infer _K, infer _V> | ReadonlySet<infer _E> ? T : never;
type MutableCollection<T> = T extends Map<infer _K, infer _V> | Set<infer _E> ? T : never;

export interface Store {
  /** Deep `$state`. A Map or Set is refused: `collection(new SvelteMap())`
   * mutates in place, `raw<ReadonlyMap<...>>` replaces wholesale. */
  state<T>(init: () => T, ...refused: Refuse<AnyCollection<T>>): Cell<T>;
  /** Shallow `$state.raw`. A mutable Map or Set is refused; type it
   * `ReadonlyMap` / `ReadonlySet` and replace it wholesale. */
  raw<T>(init: () => T, ...refused: Refuse<MutableCollection<T>>): Cell<T>;
  /** Not reactive: safe to write inside `$derived`, as a latch. */
  value<T>(init: () => T): Cell<T>;
  /** Returns `collection` itself, cleared at reset. */
  collection<C extends { clear(): void }>(collection: C): C;
  /**
   * Returns `collection` itself, for the registrations other modules make
   * here (listeners, observers, sources), each removed by its owner. A
   * reset clears it; a `restart` keeps it, since its owners live on.
   */
  registry<C extends { clear(): void }>(collection: C): C;
  /** Not reactive: one registration another module makes here (a bridge,
   * a resolver), restored to `init()` at reset and kept by a `restart`. */
  registryCell<T>(init: () => T): Cell<T>;
  /** Runs `fn` at reset, for state another primitive holds. */
  onReset(fn: () => void): void;
  readonly lifetime: StoreLifetime;
  /**
   * The module's registrations into other modules, installed at boot rather
   * than at load. The returned function runs `install` on a lifetime of its
   * own and returns that lifetime's release; called again while installed it
   * installs nothing and returns the same release. A reset or the release
   * uninstalls it, and the next call installs it afresh. A throwing
   * `install` releases what it registered before it threw.
   */
  wiring(install: (life: Lifetime) => void): () => () => void;
  /**
   * Releases the wiring, disposes the lifetime, runs the `onReset` hooks
   * in order, then restores every cell and clears every collection in
   * declaration order, and the registries last. The
   * lifetime stays disposed until the reset returns, so a hook or cleanup
   * that acquires a timer or listener gets nothing. A failing
   * step does not stop the rest; its error is rethrown afterwards (several
   * as an `AggregateError`). A reset from inside a reset does nothing.
   */
  readonly reset: () => void;
  /**
   * A reset of this store alone, while the rest of the app runs on: what
   * `reset` does except that the registries and the wiring stay, as the
   * registrations other modules made here and this module made elsewhere.
   */
  readonly restart: () => void;
}

// The store's lifetime, allocated on first use. From `dispose()` until
// `release()` it is a disposed lifetime, so whatever runs during a reset
// (a cleanup, an onReset hook, a restore) acquires nothing; after `release()`
// the next use allocates a fresh one.
class LazyLifetime implements StoreLifetime {
  #life: Lifetime | null = null;

  #live(): Lifetime {
    return (this.#life ??= createLifetime());
  }

  get disposed(): boolean {
    return this.#life?.disposed ?? false;
  }

  get size(): number {
    return this.#life?.size ?? 0;
  }

  get signal(): AbortSignal {
    return this.#live().signal;
  }

  readonly add = (cleanup: () => void) => this.#live().add(cleanup);
  readonly listen = ((...args: Parameters<Lifetime['listen']>) => this.#live().listen(...args)) as Lifetime['listen'];
  readonly timeout = (fn: () => void, ms: number) => this.#live().timeout(fn, ms);
  readonly interval = (fn: () => void, ms: number) => this.#live().interval(fn, ms);
  readonly observe = ((observer, ...args) => this.#live().observe(observer, ...args)) as Lifetime['observe'];
  readonly child = () => this.#live().child();

  dispose(): void {
    (this.#life ??= createLifetime()).dispose();
  }

  release(): void {
    this.#life = null;
  }
}

class StoreImpl implements Store {
  // Restorers in declaration order, one per cell or collection.
  readonly #restore: Array<() => void> = [];
  // Restorers of the registries, which only a full reset runs.
  readonly #registries: Array<() => void> = [];
  readonly #hooks: Array<() => void> = [];
  // One release per wiring, run at reset.
  readonly #wirings: Array<() => void> = [];
  readonly #lifetime = new LazyLifetime();
  #resetting = false;

  get lifetime(): StoreLifetime {
    return this.#lifetime;
  }

  state<T>(init: () => T, ..._refused: never[]): Cell<T> {
    let current = $state(init());
    const cell: Cell<T> = {
      get current() {
        return current;
      },
      set current(next) {
        current = next;
      },
    };
    this.#restore.push(() => {
      cell.current = init();
    });
    return cell;
  }

  raw<T>(init: () => T, ..._refused: never[]): Cell<T> {
    let current = $state.raw(init());
    const cell: Cell<T> = {
      get current() {
        return current;
      },
      set current(next) {
        current = next;
      },
    };
    this.#restore.push(() => {
      cell.current = init();
    });
    return cell;
  }

  value<T>(init: () => T): Cell<T> {
    const cell = { current: init() };
    this.#restore.push(() => {
      cell.current = init();
    });
    return cell;
  }

  collection<C extends { clear(): void }>(collection: C): C {
    this.#restore.push(() => collection.clear());
    return collection;
  }

  registry<C extends { clear(): void }>(collection: C): C {
    this.#registries.push(() => collection.clear());
    return collection;
  }

  registryCell<T>(init: () => T): Cell<T> {
    const cell = { current: init() };
    this.#registries.push(() => {
      cell.current = init();
    });
    return cell;
  }

  onReset(fn: () => void): void {
    this.#hooks.push(fn);
  }

  wiring(install: (life: Lifetime) => void): () => () => void {
    let installed: Lifetime | null = null;
    this.#wirings.push(() => installed?.dispose());
    return () => {
      if (installed !== null && !installed.disposed) return installed.dispose;
      const life = createLifetime();
      installed = life;
      try {
        install(life);
      } catch (error) {
        try {
          life.dispose();
        } catch (cleanup) {
          throw new AggregateError([error, cleanup], 'store wiring failed to install and to release', { cause: cleanup });
        }
        throw error;
      }
      return life.dispose;
    };
  }

  readonly reset = (): void => {
    this.#run(true);
  };

  readonly restart = (): void => {
    this.#run(false);
  };

  #run(full: boolean): void {
    if (this.#resetting) return;
    this.#resetting = true;
    const errors: unknown[] = [];
    const attempt = (step: () => void): void => {
      try {
        step();
      } catch (error) {
        errors.push(error);
      }
    };
    try {
      if (full) for (const release of this.#wirings) attempt(release);
      attempt(() => this.#lifetime.dispose());
      for (const hook of this.#hooks) attempt(hook);
      for (const restore of this.#restore) attempt(restore);
      if (full) for (const restore of this.#registries) attempt(restore);
    } finally {
      this.#lifetime.release();
      this.#resetting = false;
    }
    if (errors.length === 1) throw errors[0];
    if (errors.length > 1) throw new AggregateError(errors, 'store reset failed');
  }
}

export function createStore(): Store {
  return new StoreImpl();
}
