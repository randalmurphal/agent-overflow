// Module-level rendered-height caches used by `StreamdownMathHost` and
// `StreamdownMermaidHost` to pin the wrapper at its last observed
// rendered height during a remount transient (see those hosts'
// long-form comments for why).
//
// Lives in a plain .ts module (not a `.svelte` component file)
// because vitest's Svelte test transform re-evaluates `.svelte`
// modules on every fresh mount, which would clear a cache declared
// inside the component script — defeating both the cache's runtime
// purpose (survive remount) and any regression test we might write
// against it. Plain `.ts` modules are imported once per test render
// root, so the cache survives mount → unmount → remount across
// `{#if}` toggles inside a single `render()`.
//
// Encapsulation mirrors `src/lib/utils/payloadDataCache.ts`: caches and
// caps stay file-private, and consumers read/write through narrow
// `read*` / `write*` functions. Tests reset via
// `__resetRenderedHeightCachesForTest()` so the module-level state
// can't leak across cases.
//
// Memory bound. Both caches are capped by entry count and total source-key
// chars (math: 200 entries / 512 KiB; mermaid: 100 entries / 2 MiB).

import { createWeightedLruCache } from '../../../utils/weightedLruCache';

const MATH_RENDERED_HEIGHT_CACHE_MAX = 200;
const MATH_RENDERED_HEIGHT_MAX_KEY_CHARS = 512 * 1024;
const mathRenderedHeightCache = createWeightedLruCache<string, number>({
  maxEntries: MATH_RENDERED_HEIGHT_CACHE_MAX,
  maxWeight: MATH_RENDERED_HEIGHT_MAX_KEY_CHARS,
  weightOf: (key) => key.length,
});

const MERMAID_RENDERED_HEIGHT_CACHE_MAX = 100;
const MERMAID_RENDERED_HEIGHT_MAX_KEY_CHARS = 2 * 1024 * 1024;
const mermaidRenderedHeightCache = createWeightedLruCache<string, number>({
  maxEntries: MERMAID_RENDERED_HEIGHT_CACHE_MAX,
  maxWeight: MERMAID_RENDERED_HEIGHT_MAX_KEY_CHARS,
  weightOf: (key) => key.length,
});

export function readMathRenderedHeight(key: string): number | undefined {
  return mathRenderedHeightCache.peek(key);
}

export function writeMathRenderedHeight(key: string, height: number): void {
  mathRenderedHeightCache.set(key, height);
}

export function readMermaidRenderedHeight(key: string): number | undefined {
  return mermaidRenderedHeightCache.peek(key);
}

export function writeMermaidRenderedHeight(key: string, height: number): void {
  mermaidRenderedHeightCache.set(key, height);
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
