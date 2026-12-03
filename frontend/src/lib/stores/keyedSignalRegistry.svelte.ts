// Per-key reactive boxes for global keyed live state.
//
// The fan-out class this exists for: a store-level Map/Set that is
// either replaced wholesale on any key's change, or is a SvelteMap/Set
// read on mostly-MISSING keys. Either way every reader of every key
// subscribes to one shared version signal, so one thread's transition
// (status flip, queue change, hydration toggle) invalidates every
// sidebar row and collapsed-project rollup at event cadence. The fix,
// pioneered by threadStatuses' active-turn registry: one `$state.raw`
// box per key, so a reader re-evaluates only when ITS key's value
// changes (plus one re-run per box CREATION, via `creationVersion`).
//
// The two pitfalls that pattern solved carry over here:
//
//  - Writer-side box creation. Svelte does not register state created
//    inside the currently-running reaction as a dependency of that
//    reaction, so a reader that lazily created its own box could never
//    track it. `set` is the only box creator, and writers run from
//    event handlers, outside any reaction, where creation is safe.
//  - Creation-version tracking. A reader of a key with no box yet
//    tracks `creationVersion` instead (bumped when a box is CREATED —
//    not on every write); after the key's first-ever write creates the
//    box, that reader re-runs once and tracks the box directly.
//
// NOT the primitive for every keyed store. This one is a per-key SIGNAL and
// nothing else: no refcount, no source, no transport edge. A key backed by a
// backend resource that must be acquired, released, and re-acquired across a
// reconnect belongs in `entityStore.svelte.ts` instead — building that on a
// registry means hand-rolling the acquire/release/retry/reconnect machinery
// per store, which is the drift the entity primitive exists to end.
//
// Boxes persist until `drop(key)` or `reset()`. Stores keyed on entities
// that can be created and permanently deleted (threads, tickets, requests)
// must call `drop(key)` when an entity leaves or becomes empty so boxes do
// not accumulate across a long session. Registry writes replace
// values held in `$state.raw`, so writing the value a box already holds
// (`===`) does not invalidate its readers. A domain owner that deliberately
// mutates a boxed object without waking readers must validate that its other
// canonical reference is this exact object first. ThreadPane's direct
// assistant reveal is the only such path; its router updates every mounted
// representation before allowing the mutation.

// What a released box holds. It is never a registry value, so writing it
// always changes the box and wakes its readers.
const RELEASED = Symbol('released');

interface ValueBox<V> {
  get current(): V;
  set current(value: V);
  /** Wake every reader, whatever the box holds. The box is discarded after. */
  release(): void;
}

function newValueBox<V>(empty: V): ValueBox<V> {
  let current: V | typeof RELEASED = $state.raw(empty);
  return {
    get current() {
      return current === RELEASED ? empty : current;
    },
    set current(value: V) {
      current = value;
    },
    release() {
      current = RELEASED;
    },
  };
}

export interface KeyedSignalRegistry<V> {
  /**
   * Tracked read. Subscribes the running reaction to this key only —
   * or to `creationVersion` while the key has no box yet. Returns the
   * registry's empty value for boxless keys.
   */
  get(key: string): V;
  /**
   * Writer-side upsert. Writing the empty value to a key with no box
   * is a no-op (no box created, nothing invalidated) — the equivalent
   * of deleting an absent Map/Set entry.
   */
  set(key: string, value: V): void;
  /** Release the key's box. Its readers re-run and read the empty value. */
  drop(key: string): void;
  /** Untracked. Every key with a box, including one that holds the empty value. */
  keys(): IterableIterator<string>;
  /** Wipe every box. Test isolation only. */
  reset(): void;
}

export function createKeyedSignalRegistry<V>(emptyValue: V): KeyedSignalRegistry<V> {
  const boxes = new Map<string, ValueBox<V>>();
  let creationVersion = $state(0);

  return {
    get(key: string): V {
      const box = boxes.get(key);
      if (!box) {
        // Track creations so this key's first-ever write re-runs the
        // reader; on that re-run the box exists and is tracked directly.
        void creationVersion;
        return emptyValue;
      }
      return box.current;
    },

    set(key: string, value: V): void {
      let box = boxes.get(key);
      if (!box) {
        if (value === emptyValue) return;
        box = newValueBox(emptyValue);
        boxes.set(key, box);
        creationVersion += 1;
      }
      box.current = value;
    },

    drop(key: string): void {
      const box = boxes.get(key);
      if (!box) return;
      // Wake the readers BEFORE dropping the box: a still-mounted
      // reader re-runs, re-reads through `get` (which tracks
      // `creationVersion` while box-less and re-attaches when the key's
      // next write creates a fresh box); the orphan is GC'd with the
      // reader. Writing the empty value would not do it: a box that
      // already holds it wakes nobody, and its readers would stay on the
      // orphan and miss every later write to the key.
      box.release();
      boxes.delete(key);
    },

    keys(): IterableIterator<string> {
      return boxes.keys();
    },

    reset(): void {
      for (const box of boxes.values()) box.release();
      boxes.clear();
      creationVersion = 0;
    },
  };
}
