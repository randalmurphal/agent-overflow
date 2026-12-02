// Module-level span cache for markdown code blocks (same precedent as
// the KaTeX HTML / Mermaid SVG caches in the vendor patch): the
// committed-prefix / volatile-tail split in ChatMarkdown remounts each
// settled block once, and the synchronous `getCachedBlockSpans` hit
// makes that migration flash-free: the remounted instance paints
// highlighted on its first render instead of flashing plain.
//
// Keys are content-addressed `(lang, fnv1a(source))`; spans are
// theme-independent, so a theme toggle costs nothing. Success is
// cached, including all-plain results for unknown languages, which
// are the backend's authoritative answer. Rejections and incomplete
// results (transient parse degradation) are never cached, so a
// transient failure retries on the next request.
//
// A block that is still streaming requests spans for each prefix it passes
// through, and nothing reads most of those prefixes again. It passes itself
// as `owner`, and each of its results replaces its previous one, so a long
// open fence holds one entry. The latest stays because the block usually
// completes with that text, and its committed remount renders from it. An
// entry a complete block reads, requests or seeds is never replaced; that
// release is what keeps it, because the streaming tail reuses its code host
// for the next fence.

import { HighlightCode } from '../../../stores/bindings';
import { addToast } from '../../../stores/toast.svelte';
import { appendFNV1a32, contentKey, fnv1a32 } from '../../../utils/fnv1a';
import { ensureSyntaxClassNames, type EncodedLine } from '../../../utils/syntaxSpans';
import { matchesProvenAppend, type ProvenAppend } from '../../../markdown';
import { withHighlightService } from '../../../utils/highlightService';
import { isPassiveConnectionFailure } from '../../../transport/passiveReadFailure';

/** Entry cap. Blocks are small (plain lines carry no runs); 300
 * comfortably covers every visible message's blocks plus the settle
 * remount window. LRU by Map insertion order. */
export const CODE_SPAN_CACHE_MAX_ENTRIES = 300;
/** Estimated byte budget across cached span runs so 300 large code files
 *  cannot pin tens of megabytes in V8 heap. */
export const CODE_SPAN_CACHE_MAX_BYTES = 8 * 1024 * 1024;

interface CacheEntry {
  readonly spans: EncodedLine[];
  readonly bytes: number;
  /** The streaming block whose latest result this is, if no complete block
   * has used it. */
  owner: object | undefined;
}

interface PendingRequest {
  readonly spans: Promise<EncodedLine[] | null>;
  /** Caches the result as complete instead of for its streaming owner. */
  readonly disown: () => void;
  /** True while this request is still attributed to `owner`. */
  readonly isOwnedBy: (owner: object) => boolean;
}

const cache = new Map<string, CacheEntry>();
let totalBytes = 0;
const inFlight = new Map<string, PendingRequest>();
// Key of each streaming block's latest cached result.
const ownedKeys = new WeakMap<object, string>();

// Once-per-language guard for the degraded-highlight toast.
const warnedLanguages = new Set<string>();

/**
 * Immutable source plus its already-computed content key. Streaming code hosts
 * extend this identity from an opaque append proof, so cache lookups and
 * throttled requests hash only the new suffix instead of the whole open fence.
 */
export interface CodeSourceIdentity {
  readonly source: string;
  readonly contentKey: string;
  readonly hash: number;
}

const codeSourceIdentities = new WeakSet<CodeSourceIdentity>();

function mintCodeSourceIdentity(source: string, hash: number): CodeSourceIdentity {
  const identity = Object.freeze({
    source,
    contentKey: `${source.length}:${hash.toString(36)}`,
    hash,
  });
  codeSourceIdentities.add(identity);
  return identity;
}

export function createCodeSourceIdentity(source: string): CodeSourceIdentity {
  return mintCodeSourceIdentity(source, fnv1a32(source));
}

export function appendCodeSourceIdentity(
  identity: CodeSourceIdentity,
  append: ProvenAppend,
): CodeSourceIdentity {
  if (
    !codeSourceIdentities.has(identity) ||
    !matchesProvenAppend(append, identity.source, append.next)
  ) {
    throw new Error('Code source identity append does not match its current source');
  }
  return mintCodeSourceIdentity(append.next, appendFNV1a32(identity.hash, append.delta));
}

function requireCodeSourceIdentity(identity: CodeSourceIdentity): CodeSourceIdentity {
  if (!codeSourceIdentities.has(identity)) {
    throw new Error('Code span cache requires an identity minted by codeSpanCache');
  }
  return identity;
}

// NUL separator: fence languages are arbitrary info-string text, so a
// visible separator could collide (`a b` + key vs `a` + `b <key>`).
function keyFor(lang: string, sourceContentKey: string): string {
  return `${lang}\0${sourceContentKey}`;
}

function keyOf(lang: string, source: string): string {
  return keyFor(lang, contentKey(source));
}

function estimateSpansBytes(key: string, spans: EncodedLine[]): number {
  let bytes = 64 + key.length * 2;
  for (let i = 0; i < spans.length; i++) {
    bytes += 40 + (spans[i].r?.length ?? 0) * 8;
  }
  return bytes;
}

function touch(key: string, entry: CacheEntry): void {
  cache.delete(key);
  cache.set(key, entry);
}

function deleteKey(key: string): void {
  const existing = cache.get(key);
  if (!existing) return;
  cache.delete(key);
  totalBytes -= existing.bytes;
}

function insert(key: string, spans: EncodedLine[], owner: object | undefined): void {
  const existing = cache.get(key);
  if (existing && !existing.owner) owner = undefined;
  const bytes = estimateSpansBytes(key, spans);
  if (existing) totalBytes -= existing.bytes;
  touch(key, { spans, bytes, owner });
  totalBytes += bytes;
  if (owner) {
    const previous = ownedKeys.get(owner);
    ownedKeys.set(owner, key);
    if (previous !== undefined && previous !== key && cache.get(previous)?.owner === owner) {
      deleteKey(previous);
    }
  }
  while (cache.size > CODE_SPAN_CACHE_MAX_ENTRIES || (totalBytes > CODE_SPAN_CACHE_MAX_BYTES && cache.size > 1)) {
    const oldest = cache.keys().next().value;
    if (oldest === undefined) break;
    deleteKey(oldest);
  }
}

/**
 * Ingests a fence's final spans from a `highlight:live` push, keyed by
 * the `contentKey(source)` the backend computed with frontend hash
 * parity. A later mount of the exact content is a synchronous hit —
 * no RPC. The ingest (eventsHighlight) has already awaited the class-
 * name table, and the backend pushes only complete results.
 */
export function seedFinalBlockSpans(
  lang: string,
  sourceContentKey: string,
  spans: EncodedLine[],
): void {
  if (!lang || !sourceContentKey) return;
  insert(keyFor(lang, sourceContentKey), spans, undefined);
}

/**
 * Synchronous cache read. The settle-remount path depends on this:
 * a block whose exact content was highlighted before renders correct
 * spans on its first paint, no async gap.
 */
export function getCachedBlockSpans(lang: string, source: string): EncodedLine[] | null {
  return getCachedByKey(keyOf(lang, source), undefined);
}

/** Synchronous cache read when the caller already computed `contentKey(source)`. */
export function getCachedBlockSpansByContentKey(
  lang: string,
  sourceContentKey: string,
): EncodedLine[] | null {
  return getCachedByKey(keyFor(lang, sourceContentKey), undefined);
}

/** `owner` identifies a block that is still streaming; omit it for a
 * complete block. */
export function getCachedBlockSpansByIdentity(
  lang: string,
  identity: CodeSourceIdentity,
  owner?: object,
): EncodedLine[] | null {
  const source = requireCodeSourceIdentity(identity);
  return getCachedByKey(keyFor(lang, source.contentKey), owner);
}

function getCachedByKey(key: string, owner: object | undefined): EncodedLine[] | null {
  const hit = cache.get(key);
  if (!hit) return null;
  if (!owner) hit.owner = undefined;
  touch(key, hit);
  return hit.spans;
}

/**
 * Fetches spans for one code block, deduping concurrent requests for
 * identical content (the tail instance's final request and the
 * committed instance's remount request are usually the same content).
 * Resolves null on failure — logged plus a one-shot toast per
 * language — and never caches it.
 */
export function requestBlockSpans(lang: string, source: string): Promise<EncodedLine[] | null> {
  return requestBlockSpansByKey(lang, source, keyOf(lang, source), undefined);
}

/** `owner` identifies a block that is still streaming; omit it for a
 * complete block. */
export function requestBlockSpansByIdentity(
  lang: string,
  identity: CodeSourceIdentity,
  owner?: object,
): Promise<EncodedLine[] | null> {
  const source = requireCodeSourceIdentity(identity);
  return requestBlockSpansByKey(lang, source.source, keyFor(lang, source.contentKey), owner);
}

function requestBlockSpansByKey(
  lang: string,
  source: string,
  key: string,
  owner: object | undefined,
): Promise<EncodedLine[] | null> {
  const hit = getCachedByKey(key, owner);
  if (hit) return Promise.resolve(hit);
  const pending = inFlight.get(key);
  if (pending) {
    if (!owner) pending.disown();
    return pending.spans;
  }

  let resultOwner = owner;
  const request = (async (): Promise<EncodedLine[] | null> => {
    try {
      const result = await withHighlightService(() => HighlightCode({ lang, source }));
      // Never resolve spans against an empty class-name table; the
      // id → class map loads once per page load.
      await ensureSyntaxClassNames();
      const spans = result.lines ?? [];
      // Incomplete results (parse timeout under load) are transient:
      // the backend declines to memoize them so a retry can succeed,
      // and so does this cache. The host still adopts the returned
      // spans into its local state, so display is unaffected; the next
      // mount of this content re-requests instead of pinning the
      // partial result for the page lifetime.
      if (!result.incomplete) {
        insert(key, spans, resultOwner);
      }
      return spans;
    } catch (err) {
      if (isPassiveConnectionFailure(err)) return null;
      console.warn(`Code-block highlight failed for lang=${lang}:`, err);
      if (!warnedLanguages.has(lang)) {
        warnedLanguages.add(lang);
        addToast('warning', `Syntax highlighting unavailable for ${lang}`);
      }
      return null;
    } finally {
      inFlight.delete(key);
    }
  })();
  inFlight.set(key, {
    spans: request,
    disown: () => {
      resultOwner = undefined;
    },
    isOwnedBy: (candidate: object) => resultOwner === candidate,
  });
  return request;
}

/**
 * Release streaming ownership for a code host that unmounted or finished
 * streaming so its cached spans and any in-flight reply become eligible for
 * idle cache trimming.
 */
export function releaseBlockSpanOwner(owner: object): void {
  const ownedKey = ownedKeys.get(owner);
  if (ownedKey !== undefined) {
    ownedKeys.delete(owner);
    const entry = cache.get(ownedKey);
    if (entry && entry.owner === owner) {
      entry.owner = undefined;
    }
  }
  for (const pending of inFlight.values()) {
    if (pending.isOwnedBy(owner)) {
      pending.disown();
    }
  }
}

/** Trim non-streaming entries down to bounded hot limits during idle/background trim. */
export function trimCodeSpanCache(maxEntries = 64, maxBytes = 2 * 1024 * 1024): void {
  const entryLimit = Math.max(0, maxEntries);
  const byteLimit = Math.max(0, maxBytes);
  for (const [key, entry] of cache) {
    if (cache.size <= entryLimit && totalBytes <= byteLimit) break;
    if (entry.owner !== undefined) continue;
    deleteKey(key);
  }
}

export function resetCodeSpanCacheForTest(): void {
  cache.clear();
  totalBytes = 0;
  inFlight.clear();
  warnedLanguages.clear();
}

/** Diagnostic accounting (memoryReport). */
export function codeSpanCacheStats(): { entries: number; approxKeyChars: number; bytes: number } {
  let approxKeyChars = 0;
  for (const key of cache.keys()) approxKeyChars += key.length;
  return { entries: cache.size, approxKeyChars, bytes: totalBytes };
}
