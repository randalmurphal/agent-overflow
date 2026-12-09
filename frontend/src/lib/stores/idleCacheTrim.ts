// Coordinated release of cold, unretained renderer caches.
//
// Invoked right before a desktop idle memory trim (idleMemoryTrim.ts, so
// Blink's HeapProfiler.collectGarbage immediately decommits released Oilpan
// and V8 pages) and when the page hides (App.svelte visibilitychange, so
// macOS, Linux, Android and connected browsers drop high-water-mark memory
// before native background GC runs).
//
// Every trimmer here leaves mounted/retained surfaces untouched so returning
// to a visible pane never flashes or refetches.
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
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';

const extraTrimmers = new Set<() => void>();

/** Register a lazily loaded module's cold-cache trimmer without pulling that
 *  module into the startup graph (e.g. Mermaid.svelte, Math.svelte). */
export function registerIdleCacheTrimmer(trimmer: () => void): () => void {
  extraTrimmers.add(trimmer);
  return () => {
    extraTrimmers.delete(trimmer);
  };
}

/** Release cold/unretained entries across renderer caches so the next GC can
 *  decommit pooled Oilpan and V8 pages instead of parking at high-water mark. */
export function trimColdCaches(): void {
  if (typeof document !== 'undefined') {
    clearHtmlFragmentCache(document);
  }
  trimUnretainedMediaBlobs();
  trimPayloadCache();
  trimParseJsonObjectCache();
  trimParsePatchCache();
  trimColdDiffSpanCache();
  trimCodeSpanCache();
  clearPathLinkExtensionCache();
  clearPathRefsMemo();
  clearAnsiClassCache();
  trimSizePriors();
  trimItemProjectionSources();
  for (const trimmer of extraTrimmers) {
    try {
      trimmer();
    } catch (err) {
      reportFrontendDiagnostic(
        '[idleCacheTrim] cache trimmer failed',
        err instanceof Error ? (err.stack ?? err.message) : String(err),
      );
    }
  }
}
