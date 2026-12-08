import { describe, expect, it } from 'vitest';
import { createDraftSourceCache } from './draftSourceCache.svelte';
import type { DiffReviewComment } from '../types/models';

function comment(id: string): DiffReviewComment {
  return { id, filePath: 'a.ts', newLine: 1, oldLine: 0, createdAt: 1, status: 'draft' } as DiffReviewComment;
}

describe('draftSourceCache', () => {
  it('evicts past the max on put', () => {
    const evicted: string[] = [];
    const cache = createDraftSourceCache(2, (key) => evicted.push(key));
    cache.put('a', [comment('1')]);
    cache.put('b', [comment('2')]);
    cache.put('c', [comment('3')]);
    expect(cache.has('a')).toBe(false);
    expect(cache.has('b')).toBe(true);
    expect(cache.has('c')).toBe(true);
    expect(evicted).toEqual(['a']);
  });

  it('does not evict held entries on put', () => {
    const evicted: string[] = [];
    const cache = createDraftSourceCache(2, (key) => evicted.push(key));
    const release = cache.hold('a');
    cache.put('a', [comment('1')]);
    cache.put('b', [comment('2')]);
    cache.put('c', [comment('3')]);
    expect(cache.has('a')).toBe(true);
    expect(cache.has('b')).toBe(false);
    expect(cache.has('c')).toBe(true);
    expect(evicted).toEqual(['b']);
    release();
  });

  it('trim evicts all unheld entries', () => {
    const evicted: string[] = [];
    const cache = createDraftSourceCache(16, (key) => evicted.push(key));
    cache.put('a', [comment('1')]);
    cache.put('b', [comment('2')]);
    cache.put('c', [comment('3')]);
    expect(cache.has('a')).toBe(true);
    cache.trim();
    expect(cache.has('a')).toBe(false);
    expect(cache.has('b')).toBe(false);
    expect(cache.has('c')).toBe(false);
    expect(evicted).toEqual(['a', 'b', 'c']);
  });

  it('trim keeps held entries', () => {
    const evicted: string[] = [];
    const cache = createDraftSourceCache(16, (key) => evicted.push(key));
    cache.put('a', [comment('1')]);
    const release = cache.hold('b');
    cache.put('b', [comment('2')]);
    cache.put('c', [comment('3')]);
    cache.trim();
    expect(cache.has('a')).toBe(false);
    expect(cache.has('b')).toBe(true);
    expect(cache.has('c')).toBe(false);
    expect(evicted).toEqual(['a', 'c']);
    release();
  });

  it('trim on empty cache is a no-op', () => {
    const evicted: string[] = [];
    const cache = createDraftSourceCache(16, (key) => evicted.push(key));
    cache.trim();
    expect(evicted).toEqual([]);
  });
});
