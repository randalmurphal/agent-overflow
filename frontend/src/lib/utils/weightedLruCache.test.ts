import { describe, expect, it } from 'vitest';
import { createWeightedLruCache } from './weightedLruCache';

describe('createWeightedLruCache', () => {
  it('evicts least-recently-used entries by entry cap and bumps on get but not peek', () => {
    const cache = createWeightedLruCache<string, number>({
      maxEntries: 2,
      maxWeight: 100,
      weightOf: () => 10,
    });

    cache.set('a', 1);
    cache.set('b', 2);
    // peek must not refresh recency
    expect(cache.peek('a')).toBe(1);
    // get refreshes 'a', making 'b' the oldest
    expect(cache.get('a')).toBe(1);
    cache.set('c', 3);

    expect(cache.has('b')).toBe(false);
    expect(cache.peek('a')).toBe(1);
    expect(cache.peek('c')).toBe(3);
    expect(cache.size).toBe(2);
    expect(cache.weight).toBe(20);
  });

  it('evicts by weight budget and updates weight on overwrite and delete', () => {
    const cache = createWeightedLruCache<string, string>({
      maxEntries: 10,
      maxWeight: 10,
      weightOf: (_key, value) => value.length,
    });

    cache.set('a', '1234'); // 4
    cache.set('b', '12345'); // 9
    cache.set('a', '12'); // replace a: 2 + 5 = 7, a is now MRU
    expect(cache.weight).toBe(7);

    cache.set('c', '12345'); // 7 + 5 = 12 -> evicts oldest ('b', 5) -> 7
    expect(cache.has('b')).toBe(false);
    expect(cache.peek('a')).toBe('12');
    expect(cache.peek('c')).toBe('12345');
    expect(cache.weight).toBe(7);

    expect(cache.delete('a')).toBe(true);
    expect(cache.delete('a')).toBe(false);
    expect(cache.weight).toBe(5);
  });

  it('skips entries exceeding maxEntryWeight without flushing resident entries, while removing stale values for the same key', () => {
    const cache = createWeightedLruCache<string, string>({
      maxEntries: 10,
      maxWeight: 20,
      maxEntryWeight: 8,
      weightOf: (_key, value) => value.length,
    });

    expect(cache.set('keep', '1234')).toBe(true);
    expect(cache.set('replace', '1234')).toBe(true);
    expect(cache.set('huge', '123456789')).toBe(false);
    expect(cache.peek('keep')).toBe('1234');
    expect(cache.has('huge')).toBe(false);

    // Rewriting an existing key with an oversized value drops the stale entry.
    expect(cache.set('replace', '123456789')).toBe(false);
    expect(cache.has('replace')).toBe(false);
    expect(cache.size).toBe(1);
    expect(cache.weight).toBe(4);
  });

  it('supports keepAtLeastOne for entries larger than maxWeight', () => {
    const cache = createWeightedLruCache<string, string>({
      maxEntries: 5,
      maxWeight: 5,
      keepAtLeastOne: true,
      weightOf: (_key, value) => value.length,
    });

    cache.set('small', '123');
    expect(cache.set('giant', '123456789')).toBe(true);
    expect(cache.has('small')).toBe(false);
    expect(cache.peek('giant')).toBe('123456789');
    expect(cache.size).toBe(1);
    expect(cache.weight).toBe(9);
  });

  it('stores null values distinctly from cache misses', () => {
    const cache = createWeightedLruCache<string, Record<string, unknown> | null>({
      maxEntries: 4,
      maxWeight: 100,
      weightOf: (key) => key.length,
    });

    cache.set('bad', null);
    expect(cache.has('bad')).toBe(true);
    expect(cache.get('bad')).toBeNull();
    expect(cache.get('missing')).toBeUndefined();
  });

  it('supports deleteWhere and trimTo with optional keep predicate', () => {
    const cache = createWeightedLruCache<string, { pinned: boolean; size: number }>({
      maxEntries: 10,
      maxWeight: 100,
      weightOf: (_key, value) => value.size,
    });

    cache.set('t1:a', { pinned: false, size: 10 });
    cache.set('t1:b', { pinned: true, size: 10 });
    cache.set('t2:a', { pinned: false, size: 10 });
    cache.set('t2:b', { pinned: false, size: 10 });

    cache.deleteWhere((key) => key.startsWith('t2:'));
    expect(cache.size).toBe(2);
    expect(cache.weight).toBe(20);

    cache.set('t3:a', { pinned: false, size: 10 });
    cache.trimTo({ maxEntries: 1, maxWeight: 15, keep: (_key, value) => value.pinned });
    // 't1:a' dropped first; 't1:b' skipped because pinned; 't3:a' dropped to reach entry/weight limits.
    expect([...cache.keys()]).toEqual(['t1:b']);
    expect(cache.weight).toBe(10);

    cache.clear();
    expect(cache.size).toBe(0);
    expect(cache.weight).toBe(0);
  });
});
