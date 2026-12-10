import { render } from '@testing-library/svelte';
import { flushSync } from 'svelte';
import { SvelteMap, SvelteSet } from 'svelte/reactivity';
import { afterEach, describe, expect, it, vi } from 'vitest';
import StoreCells from '../../test/fixtures/StoreCells.svelte';
import { trackLiveListeners } from '../../test/helpers/liveListeners';
import { testStore } from '../../test/helpers/testStore';
import { createStore } from './store.svelte';
import source from './store.svelte.ts?raw';

afterEach(() => {
  vi.useRealTimers();
});

/** Runs `read` in an effect and returns what each run saw. */
function track<T>(read: () => T): { seen: T[]; stop: () => void } {
  const seen: T[] = [];
  const stop = $effect.root(() => {
    $effect(() => {
      seen.push(read());
    });
  });
  flushSync();
  return { seen, stop };
}

describe('cells', () => {
  it('restores a state cell into the signal its readers already track', () => {
    const store = testStore();
    const count = store.state(() => 1);
    const doubled = $derived(count.current * 2);
    const readDoubled = () => doubled;
    const { seen, stop } = track(() => count.current);
    try {
      count.current = 5;
      flushSync();
      expect(readDoubled()).toBe(10);
      store.reset();
      flushSync();
      expect(count.current).toBe(1);
      // A derived made before the reset, read outside any effect, and an
      // effect made before it both follow the restored value.
      expect(readDoubled()).toBe(2);
      expect(seen).toEqual([1, 5, 1]);
    } finally {
      stop();
    }
  });

  it('makes state deep and raw shallow, and re-runs init at each reset', () => {
    const store = testStore();
    const init = vi.fn(() => ({ items: [1] }));
    const deep = store.state(init);
    const raw = store.raw(() => ({ items: [1] }));
    const { seen, stop } = track(() => [deep.current.items.length, raw.current.items.length].join());
    try {
      raw.current.items.push(2);
      flushSync();
      // Mutating inside a raw cell does not wake readers.
      expect(seen).toEqual(['1,1']);
      deep.current.items.push(2);
      flushSync();
      // Mutating inside a deep state cell wakes readers.
      expect(seen).toEqual(['1,1', '2,2']);
      // Replacing a raw cell wholesale wakes readers.
      raw.current = { items: [1, 2, 3] };
      flushSync();
      expect(seen).toEqual(['1,1', '2,2', '2,3']);
      const before = deep.current;
      store.reset();
      flushSync();
      expect(init).toHaveBeenCalledTimes(2);
      expect(deep.current).not.toBe(before);
      expect(seen.at(-1)).toBe('1,1');
    } finally {
      stop();
    }
  });

  it('wakes only the readers of the written cell, and none for an unchanged primitive at reset', () => {
    const store = testStore();
    const a = store.state(() => 'a');
    const b = store.state(() => 0);
    const readsA = track(() => a.current);
    const readsB = track(() => b.current);
    try {
      b.current = 1;
      flushSync();
      expect(readsA.seen).toEqual(['a']);
      expect(readsB.seen).toEqual([0, 1]);
      store.reset();
      flushSync();
      expect(readsA.seen).toEqual(['a']);
      expect(readsB.seen).toEqual([0, 1, 0]);
    } finally {
      readsA.stop();
      readsB.stop();
    }
  });

  it('keeps a value cell out of reactivity, so a derived may write it', () => {
    const store = testStore();
    const armed = store.value(() => false);
    const tick = store.state(() => 0);
    const reads = $derived.by(() => {
      armed.current = true;
      return tick.current;
    });
    const { seen, stop } = track(() => reads);
    try {
      expect(armed.current).toBe(true);
      expect(seen).toEqual([0]);
      store.reset();
      flushSync();
      expect(armed.current).toBe(false);
      // Restoring the value woke nothing.
      expect(seen).toEqual([0]);
    } finally {
      stop();
    }
  });

  it('clears each collection in place at reset', () => {
    const store = testStore();
    const map = new SvelteMap<string, number>();
    expect(store.collection(map)).toBe(map);
    const set = store.collection(new SvelteSet<string>());
    const plain = store.collection(new Map<string, number>());
    map.set('a', 1);
    set.add('a');
    plain.set('a', 1);
    const { seen, stop } = track(() => map.size + set.size);
    try {
      store.reset();
      flushSync();
      expect([map.size, set.size, plain.size]).toEqual([0, 0, 0]);
      expect(seen).toEqual([2, 0]);
    } finally {
      stop();
    }
  });

  it('refuses a Map or Set in a state cell and a mutable one in a raw cell', () => {
    const store = createStore();
    // @ts-expect-error a Map in deep state: use store.collection(new SvelteMap())
    store.state(() => new Map<string, number>());
    // @ts-expect-error a nullable Set in deep state
    store.state<Set<string> | null>(() => null);
    // @ts-expect-error a ReadonlyMap is still a collection in deep state
    store.state<ReadonlyMap<string, number>>(() => new Map());
    // @ts-expect-error a SvelteSet in deep state
    store.state(() => new SvelteSet<string>());
    // @ts-expect-error a mutable Map in a raw cell
    store.raw(() => new Map<string, number>());
    // @ts-expect-error a nullable mutable Set in a raw cell
    store.raw<Set<string> | null>(() => null);
    // @ts-expect-error a SvelteMap in a raw cell
    store.raw(() => new SvelteMap<string, number>());
    store.raw<ReadonlySet<string>>(() => new Set());
    store.raw<ReadonlyMap<string, number> | null>(() => null);
    store.state<string | null>(() => null);
  });
});

describe('lifetime', () => {
  it('releases listeners and timers at reset and keeps a held reference working after it', () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const listeners = trackLiveListeners(window);
    try {
      const store = testStore();
      const life = store.lifetime;
      const ticks = vi.fn();
      life.listen(window, 'resize', () => {});
      life.interval(ticks, 10);
      expect(life.size).toBe(2);
      expect(listeners.live()).toBe(1);
      store.reset();
      expect(listeners.live()).toBe(0);
      expect(life.size).toBe(0);
      expect(life.disposed).toBe(false);
      vi.advanceTimersByTime(50);
      expect(ticks).not.toHaveBeenCalled();
      // The same facade acquires on a fresh lifetime.
      life.listen(window, 'resize', () => {});
      expect(listeners.live()).toBe(1);
      store.reset();
      expect(listeners.live()).toBe(0);
    } finally {
      listeners.restore();
    }
  });

  it('aborts a signal read before the reset', () => {
    const store = testStore();
    const signal = store.lifetime.signal;
    store.reset();
    expect(signal.aborted).toBe(true);
    expect(store.lifetime.signal.aborted).toBe(false);
  });

  it('acquires nothing from a cleanup that runs during the reset', () => {
    const listeners = trackLiveListeners(window);
    try {
      const store = testStore();
      const late = vi.fn();
      const during: boolean[] = [];
      store.lifetime.add(() => {
        during.push(store.lifetime.disposed);
        store.lifetime.listen(window, 'resize', () => {});
        store.lifetime.add(late);
      });
      store.reset();
      expect(during).toEqual([true]);
      expect(listeners.live()).toBe(0);
      expect(late).toHaveBeenCalledTimes(1);
      expect(store.lifetime.size).toBe(0);
    } finally {
      listeners.restore();
    }
  });
  it('acquires nothing from an onReset hook, whether or not the lifetime was used', () => {
    const listeners = trackLiveListeners(window);
    try {
      for (const usedBefore of [true, false]) {
        const store = testStore();
        if (usedBefore) store.lifetime.add(() => {});
        const late = vi.fn();
        store.onReset(() => {
          store.lifetime.listen(window, 'resize', () => {});
          store.lifetime.add(late);
        });
        store.reset();
        expect(listeners.live()).toBe(0);
        expect(late).toHaveBeenCalledTimes(1);
        expect(store.lifetime.size).toBe(0);
        expect(store.lifetime.disposed).toBe(false);
      }
    } finally {
      listeners.restore();
    }
  });
});

describe('wiring', () => {
  it('installs once while installed and returns the same release', () => {
    const store = testStore();
    const installs = vi.fn();
    const wire = store.wiring(installs);
    const release = wire();
    expect(wire()).toBe(release);
    expect(installs).toHaveBeenCalledTimes(1);
  });

  it('uninstalls at reset and installs afresh on the next call', () => {
    const store = testStore();
    const registered = new Set<string>();
    const wire = store.wiring((life) => {
      registered.add('listener');
      life.add(() => registered.delete('listener'));
    });
    const first = wire();
    expect([...registered]).toEqual(['listener']);
    store.reset();
    expect([...registered]).toEqual([]);
    const second = wire();
    expect(second).not.toBe(first);
    expect([...registered]).toEqual(['listener']);
    // The release of a wiring a reset already uninstalled leaves the new one.
    first();
    expect([...registered]).toEqual(['listener']);
  });

  it('uninstalls on its release and installs afresh on the next call', () => {
    const store = testStore();
    const installs = vi.fn((life: { add(cleanup: () => void): unknown }) => { life.add(cleanup); });
    const cleanup = vi.fn();
    const wire = store.wiring(installs);
    const release = wire();
    release();
    expect(cleanup).toHaveBeenCalledTimes(1);
    release();
    expect(cleanup).toHaveBeenCalledTimes(1);
    wire();
    expect(installs).toHaveBeenCalledTimes(2);
  });

  it('releases what a throwing install registered, and installs again on the next call', () => {
    const store = testStore();
    const cleanup = vi.fn();
    const failure = new Error('install failed');
    let fail = true;
    const wire = store.wiring((life) => {
      life.add(cleanup);
      if (fail) throw failure;
    });
    expect(() => wire()).toThrow(failure);
    expect(cleanup).toHaveBeenCalledTimes(1);
    fail = false;
    wire();
    expect(cleanup).toHaveBeenCalledTimes(1);
    store.reset();
    expect(cleanup).toHaveBeenCalledTimes(2);
  });

  it('keeps the wiring off the store lifetime, so a module-load install trips no lifetime check', () => {
    const store = testStore();
    store.wiring((life) => { life.add(() => {}); })();
    expect(store.lifetime.size).toBe(0);
  });
});

describe('restart', () => {
  it('restarts the module state and keeps the registries, the registry cells and the wiring', () => {
    const store = testStore();
    const cell = store.state(() => 0);
    const owned = store.collection(new Set<string>());
    const registry = store.registry(new Set<string>());
    const bridge = store.registryCell<string | null>(() => null);
    const hook = vi.fn();
    store.onReset(hook);
    const disposed = vi.fn();
    store.lifetime.add(disposed);
    const unwired = vi.fn();
    const wire = store.wiring((life) => { life.add(unwired); });
    const release = wire();
    cell.current = 3;
    owned.add('own');
    registry.add('observer');
    bridge.current = 'bridge';

    store.restart();
    expect([cell.current, owned.size, hook.mock.calls.length, disposed.mock.calls.length]).toEqual([0, 0, 1, 1]);
    expect([...registry]).toEqual(['observer']);
    expect(bridge.current).toBe('bridge');
    expect(unwired).not.toHaveBeenCalled();
    expect(wire()).toBe(release);

    store.reset();
    expect(registry.size).toBe(0);
    expect(bridge.current).toBeNull();
    expect(unwired).toHaveBeenCalledTimes(1);
  });
});

describe('reset', () => {
  it('releases the wiring before it disposes the lifetime', () => {
    const store = testStore();
    const order: string[] = [];
    store.lifetime.add(() => order.push('lifetime'));
    store.wiring((life) => { life.add(() => order.push('wiring')); })();
    store.reset();
    expect(order).toEqual(['wiring', 'lifetime']);
  });

  it('disposes the lifetime, then runs hooks in order, then restores cells', () => {
    const store = testStore();
    const order: string[] = [];
    const cell = store.state(() => 'initial');
    store.lifetime.add(() => order.push(`dispose sees ${cell.current}`));
    store.onReset(() => order.push(`first hook sees ${cell.current}`));
    store.onReset(() => order.push('second hook'));
    cell.current = 'changed';
    store.reset();
    expect(order).toEqual(['dispose sees changed', 'first hook sees changed', 'second hook']);
    expect(cell.current).toBe('initial');
  });

  it('ignores a reset started from inside a reset', () => {
    const store = testStore();
    const hook = vi.fn(() => store.reset());
    store.onReset(hook);
    store.lifetime.add(() => store.reset());
    store.reset();
    expect(hook).toHaveBeenCalledTimes(1);
  });

  it('finishes every step when one throws, rethrows, and resets again afterwards', () => {
    const store = createStore();
    const cell = store.state(() => 0);
    const map = store.collection(new Map([['a', 1]]));
    const failure = new Error('hook failed');
    let fail = true;
    store.onReset(() => {
      if (fail) throw failure;
    });
    cell.current = 3;
    expect(() => store.reset()).toThrow(failure);
    expect(cell.current).toBe(0);
    expect(map.size).toBe(0);
    fail = false;
    cell.current = 4;
    store.reset();
    expect(cell.current).toBe(0);
  });

  it('reports several failures together', () => {
    const store = createStore();
    const cell = store.state(() => 'initial');
    store.lifetime.add(() => {
      throw new Error('cleanup failed');
    });
    store.onReset(() => {
      throw new Error('hook failed');
    });
    cell.current = 'changed';
    let caught: unknown;
    try {
      store.reset();
    } catch (error) {
      caught = error;
    }
    expect(caught).toBeInstanceOf(AggregateError);
    expect((caught as AggregateError).errors.map((error: Error) => error.message)).toEqual(['cleanup failed', 'hook failed']);
    expect(cell.current).toBe('initial');
    expect(store.lifetime.disposed).toBe(false);
  });
});

describe('module', () => {
  it('imports only the lifetime and reads no test hook from the runtime', () => {
    const imports = [...source.matchAll(/^import\s[^;]*?from\s+'([^']+)'/gm)].map((match) => match[1]);
    expect(imports).toEqual(['./lifetime']);
    expect(source).not.toMatch(/globalThis|import\.meta\.env/);
  });
});

// A reset paints the initial state through the signals a mounted component
// already reads, and releases the listeners the store's lifetime holds.
describe('a mounted component', () => {
  it('repaints the initial state after a reset', () => {
    const store = testStore();
    const label = store.state(() => 'initial');
    const rows = store.collection(new SvelteMap<string, string>());
    const view = render(StoreCells, { props: { label, rows } });
    const text = (id: string) => view.getByTestId(id).textContent?.trim();

    label.current = 'changed';
    rows.set('a', 'row a');
    rows.set('b', 'row b');
    flushSync();
    expect(text('store-label')).toBe('changed');
    expect(view.getByTestId('store-rows').children).toHaveLength(2);

    store.reset();
    flushSync();
    expect(text('store-label')).toBe('initial');
    expect(view.getByTestId('store-rows').children).toHaveLength(0);

    // The component still reads the same signals after the reset.
    label.current = 'again';
    rows.set('c', 'row c');
    flushSync();
    expect(text('store-label')).toBe('again');
    expect(view.getByTestId('store-rows').textContent).toBe('row c');
  });

  it('detaches the listeners its lifetime holds', () => {
    const listeners = trackLiveListeners(window, document);
    try {
      const store = testStore();
      let resizes = 0;
      store.lifetime.listen(window, 'resize', () => {
        resizes += 1;
      });
      store.lifetime.listen(document, 'visibilitychange', () => {});
      window.dispatchEvent(new Event('resize'));
      expect(listeners.live()).toBe(2);
      store.reset();
      expect(listeners.live()).toBe(0);
      window.dispatchEvent(new Event('resize'));
      expect(resizes).toBe(1);
    } finally {
      listeners.restore();
    }
  });
});
