import { flushSync } from 'svelte';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { createTrackerHolds, type HeldEntry } from './trackerHolds.svelte';
import { REMOTE_BACKEND_UUID, stageBackend } from '../../test/helpers/backends';
import { __resetBackendsForTest } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';

class Entry implements HeldEntry {
  reads = 0;
  drops = 0;

  constructor(readonly computer: BackendKey = HOME_BACKEND) {}

  read(): Promise<void> {
    this.reads += 1;
    return Promise.resolve();
  }

  drop(): void {
    this.drops += 1;
  }
}

let touched = $state(0);

/** An entry whose read reads reactive state, as a scope check does. */
class Touching extends Entry {
  override read(): Promise<void> {
    void touched;
    return super.read();
  }
}

let starts = 0;
let stops = 0;

// One instance for the file: `computerOf` registers a backends listener
// for the module's life, as the stores' own instances do.
const held = createTrackerHolds<string, Entry>({
  computerOf: (entry) => entry.computer,
  whileAnyHeld: () => {
    starts += 1;
    return () => {
      stops += 1;
    };
  },
});

const computers = (): string[] => [...held.values()].map((entry) => entry.computer);

describe('createTrackerHolds', () => {
  beforeEach(() => {
    starts = 0;
    stops = 0;
  });
  afterEach(() => {
    held.clear();
    __resetBackendsForTest();
  });

  it('makes and reads one entry for two holders, and keeps it until both release', () => {
    const first = held.hold('a', () => new Entry());
    const second = held.hold('a', () => new Entry());
    expect(second.entry).toBe(first.entry);
    expect(first.entry.reads).toBe(1);
    expect(held.get('a')).toBe(first.entry);

    first.release();
    first.release();
    expect(held.get('a')).toBe(first.entry);
    expect(first.entry.drops).toBe(0);

    second.release();
    expect(held.get('a')).toBeUndefined();
    expect([...held.values()]).toEqual([]);
    expect(first.entry.drops).toBe(1);
    second.release();
    expect(first.entry.drops).toBe(1);
  });

  it('makes a new entry for a hold after the last release, which the old release cannot touch', () => {
    const old = held.hold('a', () => new Entry());
    old.release();
    const next = held.hold('a', () => new Entry());
    expect(next.entry).not.toBe(old.entry);
    expect(next.entry.reads).toBe(1);
    old.release();
    expect(held.get('a')).toBe(next.entry);
    expect([old.entry.drops, next.entry.drops]).toEqual([1, 0]);
    next.release();
  });

  it('drops the entries of a detached computer, never HOME’s, and a later hold of the key is a new entry', () => {
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID });
    const home = held.hold('home', () => new Entry(HOME_BACKEND));
    const old = held.hold('remote', () => new Entry('laptop'));
    const second = held.hold('remote', () => new Entry('laptop'));

    __resetBackendsForTest();
    expect(held.get('remote')).toBeUndefined();
    expect(old.entry.drops).toBe(1);
    expect(held.get('home')).toBe(home.entry);
    expect(computers()).toEqual([HOME_BACKEND]);

    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID });
    const next = held.hold('remote', () => new Entry('laptop'));
    expect(next.entry).not.toBe(old.entry);
    old.release();
    second.release();
    expect(held.get('remote')).toBe(next.entry);
    expect(old.entry.drops).toBe(1);
    next.release();
    home.release();
  });

  it('runs `whileAnyHeld` once from the first hold to the last leave, however the last leaves', () => {
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID });
    const a = held.hold('a', () => new Entry());
    const b = held.hold('b', () => new Entry('laptop'));
    expect([starts, stops]).toEqual([1, 0]);

    // By release.
    a.release();
    expect(stops).toBe(0);
    b.release();
    expect([starts, stops]).toEqual([1, 1]);

    // By detach.
    held.hold('c', () => new Entry('laptop'));
    expect([starts, stops]).toEqual([2, 1]);
    __resetBackendsForTest();
    expect([starts, stops]).toEqual([2, 2]);

    // By clear.
    held.hold('d', () => new Entry());
    held.hold('e', () => new Entry());
    expect([starts, stops]).toEqual([3, 2]);
    held.clear();
    expect([starts, stops]).toEqual([3, 3]);
    expect([...held.values()]).toEqual([]);
  });

  it('holds from an effect without making it depend on the entries or on what a read touches', () => {
    let runs = 0;
    const dispose = $effect.root(() => {
      $effect(() => {
        runs += 1;
        return held.hold('a', () => new Touching()).release;
      });
    });
    flushSync();
    touched += 1;
    held.hold('b', () => new Entry()).release();
    flushSync();
    expect(runs).toBe(1);
    expect(held.get('a')?.reads).toBe(1);
    dispose();
    expect(held.get('a')).toBeUndefined();
  });
});
