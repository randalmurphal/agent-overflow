import { boundedPayloadVersionString } from './payloadVersion';
import { createWeightedLruCache } from './weightedLruCache';

// Module-level LRU cache for fetched payload chunks. Survives both
// windowing row remount AND switchThread, so re-entering a thread that
// already loaded a payload renders synchronously from cache instead of
// replaying the empty-then-loaded paint cycle that whipsaws the
// engine's measured row sizes and triggers visible scroll-anchoring jumps.
//
// Keyed by JSON-encoded (threadId, payloadId, version) tuples so item
// updates that bump `updatedAt` invalidate cleanly without delimiter
// collision risk from provider-derived ids. Version fragments are
// bounded before key construction so large provider metadata cannot
// hide uncounted megabytes in Map keys.
//
// Cache is bytes-aware rather than entry-count: 16 MB ≈ 50 typical
// preview-loaded diffs, comfortably bigger than any realistic
// per-thread visible-row working set, while still bounding worst-case
// heap if the user opens a long string of large threads in sequence.
const PAYLOAD_CACHE_MAX_BYTES = 16 * 1024 * 1024;
const PAYLOAD_CACHE_MAX_ENTRIES = 512;

export interface PayloadCacheEntry {
  chunks: string[];
  hasFullChunks: boolean;
  totalSize: number;
  isComplete: boolean;
  loadedBytes: number;
  bytes: number;
}

const payloadCache = createWeightedLruCache<string, PayloadCacheEntry>({
  maxEntries: PAYLOAD_CACHE_MAX_ENTRIES,
  maxWeight: PAYLOAD_CACHE_MAX_BYTES,
  weightOf: (_key, entry) => entry.bytes,
});

function payloadCacheKey(threadId: string, payloadId: string, version: unknown): string {
  return JSON.stringify([threadId, payloadId, payloadVersionKey(version)]);
}

function payloadCacheThreadPrefix(threadId: string): string {
  const encodedThreadTuple = JSON.stringify([threadId]);
  return `${encodedThreadTuple.slice(0, -1)},`;
}

// Type-tag so `null`, `undefined`, `''`, `0`, `false`, `'null'` all
// map to distinct keys. The plain stringification path that v1 used
// folded `null`/`undefined`/`''` together — fine for `item.updatedAt`
// (always a number) but a foot-gun for any future caller.
export function payloadVersionKey(version: unknown): string {
  if (version === undefined) return 'u';
  if (version === null) return 'n';
  if (typeof version === 'string') return `s:${boundedPayloadVersionString(version)}`;
  if (typeof version === 'number') return `n:${version}`;
  if (typeof version === 'boolean') return `b:${version}`;
  try {
    return `j:${boundedPayloadVersionString(JSON.stringify(version))}`;
  } catch {
    return `r:${boundedPayloadVersionString(String(version))}`;
  }
}

export function readPayloadCache(
  threadId: string,
  payloadId: string,
  version: unknown,
): PayloadCacheEntry | undefined {
  return payloadCache.get(payloadCacheKey(threadId, payloadId, version));
}

export function writePayloadCache(
  threadId: string,
  payloadId: string,
  version: unknown,
  entry: Omit<PayloadCacheEntry, 'bytes'>,
): void {
  const key = payloadCacheKey(threadId, payloadId, version);
  // String length is UTF-16 code units; the actual heap footprint is
  // ~2× this value because V8 stores strings as UTF-16 internally.
  // The cap name reflects "char budget" — see PAYLOAD_CACHE_MAX_BYTES.
  let bytes = 0;
  for (const c of entry.chunks) bytes += c.length;
  payloadCache.set(key, { ...entry, bytes });
}

/** Drop every cached payload owned by `threadId`. Called from
 *  `removeThread` so a deleted thread can't wedge cached bytes. */
export function clearPayloadCacheForThread(threadId: string): void {
  const prefix = payloadCacheThreadPrefix(threadId);
  payloadCache.deleteWhere((key) => key.startsWith(prefix));
}

/** Trim oldest entries down to `maxBytes` and `maxEntries` during
 *  idle/background memory trim, keeping the most recently accessed thread
 *  previews warm. */
export function trimPayloadCache(maxBytes = 2 * 1024 * 1024, maxEntries = 128): void {
  payloadCache.trimTo({ maxEntries, maxWeight: maxBytes });
}

export function payloadCacheStats(): { entries: number; bytes: number } {
  return { entries: payloadCache.size, bytes: payloadCache.weight };
}

/** Test-only reset. */
export function __resetPayloadCacheForTest(): void {
  payloadCache.clear();
}
