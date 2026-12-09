// Defensive JSON.parse for backend-supplied "JSON-string-or-undefined"
// fields like `Item.payloadMeta` and `Item.meta`. Garbage strings,
// non-object roots (numbers, arrays, "null"), and parse errors all
// fall through to `null` so callers don't have to reason about them.
//
// Results are cached by source string so repeated calls with the same
// input return the same object reference. The transcript hot path
// (SubagentGroup, TimelineLeaf, ToolCallCard) reads `parseJsonObject`
// off the same item.meta / item.payloadMeta many times per render
// cycle; without caching, every read produced a fresh object that
// flowed through every $derived chain and forced needless DOM update
// passes downstream. Returned objects are intentionally treated as
// read-only — callers do not (and must not) mutate them.
//
// Cache is bounded so a long session can't accumulate every meta
// string ever seen — by entry count AND by retained source bytes.
// Most meta strings are short, but persisted highlight span blobs
// (items.meta `codeSpans`, Item.payloadPreviewSpans) run up to
// ~256 KB each; a count-only cap would let scroll-through of many
// diff rows retain hundreds of megabytes of strings + parsed arrays
// long after their rows unmounted. Eviction is least-recently-read;
// an entry evicted early simply reinserts on its next read (one fresh
// object identity, then stable).

import { createWeightedLruCache } from './weightedLruCache';

const PARSE_CACHE_CAP = 1024;
// Retained heap per source char: the key string itself plus the parsed
// graph. Measured on V8 at ~1.3 heap bytes per char for flat tool meta and
// ~6 for highlight span arrays (numbers boxed in small objects), on top of
// the key's 1-2 bytes per char; 4 sits between them.
const PARSE_CACHE_BYTES_PER_CHAR = 4;
const PARSE_CACHE_BYTE_BUDGET = 16 << 20;
const cache = createWeightedLruCache<string, Record<string, unknown> | null>({
  maxEntries: PARSE_CACHE_CAP,
  maxWeight: PARSE_CACHE_BYTE_BUDGET,
  weightOf: (raw) => raw.length * PARSE_CACHE_BYTES_PER_CHAR,
});

export function parseJsonObject(raw: string | undefined | null): Record<string, unknown> | null {
  if (!raw) return null;
  const cached = cache.get(raw);
  if (cached !== undefined) return cached;

  let parsedResult: Record<string, unknown> | null = null;
  try {
    const parsed = JSON.parse(raw) as unknown;
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      parsedResult = parsed as Record<string, unknown>;
    }
  } catch {
    parsedResult = null;
  }

  cache.set(raw, parsedResult);
  return parsedResult;
}

/** Trim oldest entries down to bounded hot limits during idle/background
 *  trim. `maxBytes` is in estimated retained bytes. */
export function trimParseJsonObjectCache(maxEntries = 128, maxBytes = 2 << 20): void {
  cache.trimTo({ maxEntries, maxWeight: maxBytes });
}

export function parseJsonObjectCacheStats(): { entries: number; bytes: number } {
  return { entries: cache.size, bytes: cache.weight };
}

/**
 * Test-only hook to drop the cache between cases. Production code
 * never calls this — the cache lives for the page lifetime.
 */
export function __resetParseJsonObjectCacheForTest(): void {
  cache.clear();
}
