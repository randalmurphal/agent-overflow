// Coordinated release of cold, unretained renderer caches.
//
// Invoked in `idle` mode on the first quiet window after new input or
// streamed frames on every page (idleMemoryTrim.ts), ahead of the forced GC where the desktop webview has
// one (Windows WebView2: HeapProfiler.collectGarbage then decommits the
// released Oilpan and V8 pages; elsewhere the engine's own GC collects
// them), and in `hidden` mode both when the page hides (App.svelte
// visibilitychange) and when hidden streaming caches exceed
// `LOCAL_TRIM_MAX_WAIT_MS` (idleMemoryTrim.ts).
//
// Every trimmer here leaves mounted/retained surfaces untouched so returning
// to a visible pane never flashes or refetches. The two modes
// (`CacheTrimMode`) differ only in how much cold state goes.
import { clearHtmlFragmentCache } from '../markdown/render/htmlFragmentCache';
import { trimUnretainedMediaBlobs } from '../utils/mediaBlobCache';
import { trimPayloadCache } from '../utils/payloadDataCache';
import { trimParseJsonObjectCache } from '../utils/parseJsonObject';
import { trimParsePatchCache } from '../utils/patchFiles';
import { trimColdDiffSpanCache } from './diffSpanCache.svelte';
import { trimCodeSpanCache } from './codeSpanCache';
import { clearPathLinkExtensionCache } from '../utils/pathLinkExtension';
import { clearPathRefsMemo } from '../utils/pathLinkify';
import { clearAnsiClassCache } from '../utils/ansiText';
import { trimSizePriors } from '../utils/virtual/priors';
import { trimItemProjectionSources } from './itemProjectionSource.svelte';
import { trimPatchText } from '../utils/patchMemory.svelte';
import {
  registerIdleCacheTrimmer,
  runRegisteredIdleCacheTrimmers,
  type CacheTrimMode,
} from './idleCacheTrimRegistry';

export { registerIdleCacheTrimmer, type CacheTrimMode };

/** Release cold/unretained entries across renderer caches so the next GC can
 *  decommit pooled Oilpan and V8 pages instead of parking at high-water mark. */
export function trimColdCaches(mode: CacheTrimMode = 'idle'): void {
  const hidden = mode === 'hidden';
  if (typeof document !== 'undefined') {
    clearHtmlFragmentCache(document);
  }
  trimUnretainedMediaBlobs();
  trimPayloadCache();
  trimColdDiffSpanCache();
  trimCodeSpanCache();
  trimItemProjectionSources();
  if (hidden) {
    trimParseJsonObjectCache(0, 0);
    trimParsePatchCache(0);
    // Priors reload synchronously from storage; keep the MRU thread's.
    trimSizePriors(1);
    // Not on idle: a reader holding still over a large diff would scroll
    // into rows that read their text back.
    trimPatchText();
  } else {
    trimParseJsonObjectCache();
    trimParsePatchCache();
    trimSizePriors();
  }
  clearPathLinkExtensionCache();
  clearPathRefsMemo();
  clearAnsiClassCache();
  runRegisteredIdleCacheTrimmers(mode);
}
