// One fetch per key, shared by every mount that paints the same bytes.
//
// A body is rendered in more than one place at once (a PR description in
// its collapsed and expanded headers, a thread and the side chat forked
// from it, two panes on one PR), and each mount would otherwise spend its
// own RPC and its own copy of the bytes. So the promise is the cache entry:
// the second mount awaits the first one's, and a mount that arrives after
// the fetch settled reads `settled` and paints in the same frame. That is
// the bridge the scroll contract asks of async-short content
// (docs/architecture/frontend-scroll.md, "Async-short remount content"):
// a row that shrank to a loading placeholder and grew back by an image's
// height would clamp the viewport and glide it.
//
// Bytes, not entries, are the real bound: one 40 MiB screen recording
// outweighs two hundred avatars. A raster image a host displays counts its
// decoded pixels too (four bytes each), which a compressed screenshot
// outweighs its file by several times. Once no host holds it, the engine
// drops the bitmap and only the file stays, so a released image weighs its
// file alone. The cache evicts on both, and an evicted
// entry's object URL is revoked, because a blob URL pins its data for as
// long as it lives. An entry a mounted host is still displaying is
// RETAINED and skipped by eviction: revoking underneath a playing <video>
// stops it mid-frame. Its last release runs eviction again when the cache
// is over either limit.
//
// A failure is not a memoized answer: the next mount, or the retry the
// user triggers by reopening the thread, fetches again.

import { ignoreRejection } from './ignoreFailure';

export interface MediaBytes {
  /** An object URL, or a `data:` URL for SVG (see objectOrDataUrl). */
  url: string;
  mimeType: string;
  /**
   * The bytes `url` was made from. A copy reads them here: the page's CSP
   * (connect-src 'self') refuses a fetch of a blob: or data: URL. For an
   * object URL this is the same data the URL pins, not a second copy.
   */
  blob: Blob;
}

export interface ImageSize {
  /**
   * Pixel size an <img> renders at before its bytes decode (its `width`
   * and `height` attributes), so a remount reserves the box in the same
   * frame it mounts. From the file header when the backend could read it,
   * else, for a raster image, what the first <img> to decode it measured
   * (rememberDecodedSize); 0 until either, and always for an svg the
   * backend did not size.
   */
  width: number;
  height: number;
  /**
   * The image has no pixel size, only a ratio (an svg with only a
   * viewBox): `width` and `height` are the ratio's terms, never pixels,
   * and the browser sizes the image from its container. Absent from a
   * computer that predates it, whose answer for such an image is 0x0.
   */
  fluid?: boolean;
  /**
   * Pixels of the variant served, which a downscaled tier makes fewer
   * than `width` x `height`: what the decoded bitmap holds, counted
   * against the cache budget. Absent when the load knows only the
   * painted size.
   */
  pixels?: number;
}

export interface MediaHandle<V extends MediaBytes> {
  /**
   * The value once the fetch has settled, readable synchronously at acquire
   * so a remount paints without a loading frame; undefined while the fetch
   * is in flight.
   */
  readonly settled: V | undefined;
  value: Promise<V>;
  /**
   * The pixel size the image will paint at, once the load knows it: from
   * the answer that mints the byte transfer, before any byte arrives, so
   * a host reserves the box while the bytes cross. Undefined when the load
   * never learns one (not an image, a size the header does not give, a
   * failure).
   */
  sized: Promise<ImageSize | undefined>;
  /** Releases this holder's retention; safe to call more than once. */
  release: () => void;
}

/** What a load reports before it settles: the size it will paint at. */
export type MediaSizeSink = (size: ImageSize) => void;

/** The size an image's `<img>` box takes from a mint answer: the
 * original's when known, else the served variant's (MarkdownImage.svelte);
 * a fluid answer's ratio (it is served as itself) marked fluid. */
export function paintedSize(answer: { width: number; height: number; originalWidth: number; originalHeight: number; fluid?: boolean }): ImageSize {
  const size: ImageSize = answer.originalWidth > 0 && answer.originalHeight > 0
    ? { width: answer.originalWidth, height: answer.originalHeight }
    : { width: answer.width, height: answer.height };
  if (answer.fluid === true) return { ...size, fluid: true };
  if (answer.width > 0 && answer.height > 0) size.pixels = answer.width * answer.height;
  return size;
}

/** Total bytes the cache may pin at once: file bytes plus the decoded
 * pixels of the images hosts display (`reweigh`). */
export const MEDIA_CACHE_MAX_BYTES = 64 * 1024 * 1024;
/** Entries the cache may hold at once, whatever they weigh. */
export const MEDIA_CACHE_MAX_ENTRIES = 256;

let maxBytes = MEDIA_CACHE_MAX_BYTES;
let maxEntries = MEDIA_CACHE_MAX_ENTRIES;

interface CacheEntry {
  value: Promise<MediaBytes>;
  sized: Promise<ImageSize | undefined>;
  settled: MediaBytes | undefined;
  /** Object URL to revoke on eviction; '' for a data URL or before settle. */
  objectURL: string;
  /** The decoded pixels the load answered, if it knew a raster size. */
  pixels: number | undefined;
  /** What the settled value holds whatever its holders: the file and a
   * data URL's base64 copy. */
  fileBytes: number;
  /** A raster image's decoded RGBA bitmap, counted while a host holds it. */
  decodedBytes: number;
  /** Whether `bytes` is in `cachedBytes`: settled and still in the cache. */
  counted: boolean;
  /** What the entry counts against the budget now. */
  bytes: number;
  retained: number;
  /** Dropped by discardMediaBlobs while held: no longer in the cache, so
   * no acquire reaches it; its URL is revoked at its last release. */
  discarded: boolean;
}

const entries = new Map<string, CacheEntry>();
let cachedBytes = 0;

/**
 * The shared resolution for `key`, retained until `release()`. `load` runs
 * only for the first acquire of a key still in the cache.
 *
 * Every caller must release: a host in its effect cleanup, a download or
 * copy action in a `finally`. A retained entry is never evicted, so a
 * leaked retention is a leaked blob URL.
 */
export function acquireMediaBlob<V extends MediaBytes>(
  key: string,
  load: (sized: MediaSizeSink) => Promise<V>,
): MediaHandle<V> {
  let entry = entries.get(key);
  if (entry) {
    // Re-insert so the Map's iteration order stays least-recently-used first.
    entries.delete(key);
    entries.set(key, entry);
  } else {
    let size: ((size: ImageSize | undefined) => void) | null = null;
    const created: CacheEntry = {
      value: undefined as unknown as Promise<MediaBytes>,
      sized: new Promise((resolve) => {
        size = resolve;
      }),
      settled: undefined,
      objectURL: '',
      pixels: undefined,
      fileBytes: 0,
      decodedBytes: 0,
      counted: false,
      bytes: 0,
      retained: 0,
      discarded: false,
    };
    const answerSize = (known: ImageSize | undefined) => {
      if (size === null) return;
      const answer = known && known.width > 0 && known.height > 0 ? (known.fluid ? { width: known.width, height: known.height, fluid: true } : { width: known.width, height: known.height }) : undefined;
      created.pixels = answer && !answer.fluid ? (known?.pixels ?? answer.width * answer.height) : undefined;
      size(answer);
      size = null;
    };
    created.value = load(answerSize).then(
      (resolved) => {
        answerSize(undefined);
        // The entry may already have been dropped by a reset between the
        // request and its reply; only account for one still in the map.
        if (created.discarded) {
          // Its source went while it loaded: its holders show it, and its
          // URL goes with the last of them.
          created.settled = resolved;
          created.objectURL = resolved.url.startsWith('blob:') ? resolved.url : '';
          if (created.retained === 0 && created.objectURL) revoke(created.objectURL);
        } else if (entries.get(key) === created) {
          created.settled = resolved;
          created.objectURL = resolved.url.startsWith('blob:') ? resolved.url : '';
          created.fileBytes = resolved.blob.size + (resolved.url.startsWith('data:') ? resolved.url.length : 0);
          created.decodedBytes = decodedBytes(resolved, created.pixels);
          created.counted = true;
          reweigh(created);
          evict();
        } else if (resolved.url.startsWith('blob:')) {
          revoke(resolved.url);
        }
        return resolved;
      },
      (err: unknown) => {
        answerSize(undefined);
        if (entries.get(key) === created) entries.delete(key);
        throw err;
      },
    );
    entries.set(key, created);
    entry = created;
  }
  const held = entry;
  held.retained += 1;
  if (held.retained === 1 && held.counted) {
    // Displayed again: its bitmap is decoded again.
    reweigh(held);
    if (overBudget()) evict();
  }
  let released = false;
  return {
    get settled() {
      return held.settled as V | undefined;
    },
    value: held.value as Promise<V>,
    sized: held.sized,
    release() {
      if (released) return;
      released = true;
      held.retained = Math.max(0, held.retained - 1);
      if (held.retained > 0) return;
      reweigh(held);
      if (held.discarded) {
        if (held.objectURL) revoke(held.objectURL);
      } else if (overBudget()) {
        // The last holder of an entry eviction skipped while it was held:
        // it is evictable now, and nothing else may settle to evict it.
        evict();
      }
    },
  };
}

/**
 * Drops every entry whose key starts with `prefix` at once: its bytes can
 * no longer be asked for by that key (the source that minted them is
 * gone), and a later acquire of the key loads afresh. An entry still held
 * keeps its URL for its holders until the last releases it; it no longer
 * counts against the budget, which its holders (mounted rows) bound.
 */
export function discardMediaBlobs(prefix: string): void {
  // Deleting the entry being visited is safe in a Map iteration.
  for (const [key, entry] of entries) {
    if (!key.startsWith(prefix)) continue;
    if (entry.retained > 0) {
      entry.discarded = true;
      entries.delete(key);
      uncount(entry);
      void ignoreRejection(entry.value, 'observed-elsewhere');
    } else {
      drop(key, entry);
    }
  }
}

/** Drops every settled entry not currently retained by a mounted host,
 *  revoking its object URL. Mounted images/videos and in-flight loads are
 *  never touched. Returns the number of entries dropped. */
export function trimUnretainedMediaBlobs(): number {
  let dropped = 0;
  for (const [key, entry] of entries) {
    if (entry.retained > 0 || entry.settled === undefined) continue;
    drop(key, entry);
    dropped += 1;
  }
  return dropped;
}

/** What the cache holds now: entries, the bytes they count against the
 * budget, the holders retaining them, entries still loading, and the
 * object URLs it owns. */
export function mediaBlobCacheStats(): { entries: number; bytes: number; retained: number; loading: number; objectURLs: number } {
  let retained = 0;
  let loading = 0;
  let objectURLs = 0;
  for (const entry of entries.values()) {
    retained += entry.retained;
    if (entry.settled === undefined) loading++;
    if (entry.objectURL) objectURLs++;
  }
  return { entries: entries.size, bytes: cachedBytes, retained, loading, objectURLs };
}

/** The keys the cache holds, least recently used first. */
export function __mediaBlobCacheKeysForTest(): string[] {
  return [...entries.keys()];
}

/**
 * Records the size an <img> decoded for a raster value whose header the
 * backend could not read, so the next mount of the same bytes reserves the
 * box. An svg's is never recorded: one with no pixel size decodes at the
 * browser's default object size (300x150, or 150 high at its viewBox's
 * ratio), not a size of its own, so an unknown svg stays unknown and
 * every mount lays it out as the first did.
 */
export function rememberDecodedSize(size: ImageSize & { mimeType: string }, img: HTMLImageElement): void {
  if (size.width > 0 && size.height > 0) return;
  if (SVG_MIME.test(size.mimeType)) return;
  if (img.naturalWidth > 0 && img.naturalHeight > 0) {
    size.width = img.naturalWidth;
    size.height = img.naturalHeight;
  }
}

/**
 * Drop everything, revoking every object URL the cache still owns, and
 * restore the production limits.
 */
export function __resetMediaBlobCacheForTest(): void {
  for (const entry of entries.values()) {
    if (entry.objectURL) revoke(entry.objectURL);
    // Swallow a rejection nobody is awaiting any more.
    void ignoreRejection(entry.value, 'observed-elsewhere');
  }
  entries.clear();
  cachedBytes = 0;
  maxBytes = MEDIA_CACHE_MAX_BYTES;
  maxEntries = MEDIA_CACHE_MAX_ENTRIES;
}

/** Shrink the limits so eviction is reachable with small fixtures. */
export function __setMediaBlobCacheLimitsForTest(limits: { maxBytes?: number; maxEntries?: number }): void {
  maxBytes = limits.maxBytes ?? MEDIA_CACHE_MAX_BYTES;
  maxEntries = limits.maxEntries ?? MEDIA_CACHE_MAX_ENTRIES;
}

/** A raster image's decoded RGBA bitmap, from its known pixel count or,
 * unknown, four times its file; nothing for anything else. */
function decodedBytes(value: MediaBytes, pixels: number | undefined): number {
  if (!RASTER_IMAGE_MIME.test(value.mimeType)) return 0;
  return pixels !== undefined ? pixels * 4 : value.blob.size * 4;
}

/** Brings a counted entry's weight in line with whether a host holds it. */
function reweigh(entry: CacheEntry): void {
  if (!entry.counted) return;
  const bytes = entry.fileBytes + (entry.retained > 0 ? entry.decodedBytes : 0);
  cachedBytes += bytes - entry.bytes;
  entry.bytes = bytes;
}

function uncount(entry: CacheEntry): void {
  if (entry.counted) cachedBytes -= entry.bytes;
  entry.counted = false;
  entry.bytes = 0;
}

function overBudget(): boolean {
  return cachedBytes > maxBytes || entries.size > maxEntries;
}

/** Drops unretained entries, least recently used first, until the cache
 * is within both limits or only retained entries remain. Runs when an
 * entry settles and when an entry's last holder releases it. */
function evict(): void {
  for (const [key, entry] of entries) {
    if (!overBudget()) return;
    if (entry.retained > 0) continue;
    drop(key, entry);
  }
}

function drop(key: string, entry: CacheEntry): void {
  entries.delete(key);
  uncount(entry);
  if (entry.objectURL) revoke(entry.objectURL);
  // Swallow a rejection nobody is awaiting any more.
  void ignoreRejection(entry.value, 'observed-elsewhere');
}

function revoke(url: string): void {
  if (typeof URL.revokeObjectURL === 'function') URL.revokeObjectURL(url);
}

const SVG_MIME = /^image\/svg\+xml\b/i;
const RASTER_IMAGE_MIME = /^image\/(?!svg\+xml\b)/i;

/**
 * SVG becomes a `data:` URL; everything else an object URL.
 *
 * A blob URL inherits the APP's origin, so an SVG navigated to (a
 * middle-click, a "view image") would execute its script against this page.
 * A data URL is an opaque origin, which is the whole difference. Raster
 * images, video and audio have no script surface and keep the object URL,
 * which is what lets a 40 MiB recording stream instead of being inlined as
 * a base64 string a third larger than the file.
 */
export async function objectOrDataUrl(blob: Blob, mimeType: string): Promise<string> {
  const svg = SVG_MIME.test(mimeType);
  if (!svg && typeof URL.createObjectURL === 'function') {
    return URL.createObjectURL(blob);
  }
  const bytes = new Uint8Array(await blob.arrayBuffer());
  return `data:${mimeType};base64,${bytesToBase64(bytes)}`;
}

function bytesToBase64(bytes: Uint8Array): string {
  // Chunked so a large buffer cannot blow the argument limit of `apply`.
  let binary = '';
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(binary);
}
