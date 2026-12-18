// Reserve the last rendered height during a cold remount. As soon as the
// block draws or shows its rejected source, its own box takes over.
// Memory bound. Both caches are capped by entry count (math: 200, mermaid:
// 100) and keyed by the source's length and 64-bit FNV-1a hash, never the
// source itself: a key string would keep a diagram's whole source alive
// after its message unmounts. A collision needs equal length and hash, and
// would only pin one remount transient at another block's height.

import { fnv1a64, formatFnv1a64 } from '../../../utils/fnv1a';
import { createWeightedLruCache } from '../../../utils/weightedLruCache';

const MATH_RENDERED_HEIGHT_CACHE_MAX = 200;
const mathRenderedHeightCache = createWeightedLruCache<string, number>({
  maxEntries: MATH_RENDERED_HEIGHT_CACHE_MAX,
  maxWeight: MATH_RENDERED_HEIGHT_CACHE_MAX,
  weightOf: () => 1,
});

const MERMAID_RENDERED_HEIGHT_CACHE_MAX = 100;
const mermaidRenderedHeightCache = createWeightedLruCache<string, number>({
  maxEntries: MERMAID_RENDERED_HEIGHT_CACHE_MAX,
  maxWeight: MERMAID_RENDERED_HEIGHT_CACHE_MAX,
  weightOf: () => 1,
});

function sourceKey(source: string): string {
  return `${source.length}:${formatFnv1a64(fnv1a64(source))}`;
}

export function readMathRenderedHeight(source: string): number | undefined {
  return mathRenderedHeightCache.peek(sourceKey(source));
}

export function writeMathRenderedHeight(source: string, height: number): void {
  mathRenderedHeightCache.set(sourceKey(source), height);
}

export function readMermaidRenderedHeight(source: string): number | undefined {
  return mermaidRenderedHeightCache.peek(sourceKey(source));
}

export function writeMermaidRenderedHeight(source: string, height: number): void {
  mermaidRenderedHeightCache.set(sourceKey(source), height);
}

/** Test-only reset. */
export function __resetRenderedHeightCachesForTest(): void {
  mathRenderedHeightCache.clear();
  mermaidRenderedHeightCache.clear();
}

/** Test-only inspection. */
export function __renderedHeightCacheSizesForTest(): { math: number; mermaid: number } {
  return {
    math: mathRenderedHeightCache.size,
    mermaid: mermaidRenderedHeightCache.size,
  };
}

/** Test-only inspection: the keys held, least recently written first. */
export function __renderedHeightCacheKeysForTest(): string[] {
  return [...mathRenderedHeightCache.keys(), ...mermaidRenderedHeightCache.keys()];
}
