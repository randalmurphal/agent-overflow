// Coordinated release of cold, unretained renderer caches.
//
// Invoked in `idle` mode on the first quiet window after new input or
// streamed frames on every page (idleMemoryTrim.ts), ahead of the forced GC where the desktop webview has
// one (Windows WebView2: HeapProfiler.collectGarbage then decommits the
// released Oilpan and V8 pages; elsewhere the engine's own GC collects
// them), and in `hidden` mode when the page hides (App.svelte
// visibilitychange).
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
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { createStore } from '../utils/store.svelte';

/** How far a trim goes.
 *
 * - `idle`: the page is visible and the reader is not interacting. Caches
 *   keep a warm floor so what the reader returns to repaints from memory.
 * - `hidden`: the page is not shown (minimized window, background tab).
 *   Caches a remount rebuilds synchronously drop to zero, and so do the
 *   heavy pools (review text past its budget, parked terminals). Caches
 *   whose miss paints a placeholder first (payload bodies, highlight
 *   spans, thread snapshots, projection sources) keep their idle floor,
 *   so a row remounted after the page shows again paints as before. What
 *   a mounted surface holds or pins stays in both modes. */
export type CacheTrimMode = 'idle' | 'hidden';

type CacheTrimmer = (mode: CacheTrimMode) => void;

// Filled by other modules' wiring, and by a lazy chunk's as it loads.
const store = createStore();
const extraTrimmers = store.collection(new Set<CacheTrimmer>());

/** Register a module's cold-cache trimmer without pulling that module into
 *  the startup graph (e.g. Mermaid.svelte, Math.svelte). */
export function registerIdleCacheTrimmer(trimmer: CacheTrimmer): () => void {
  extraTrimmers.add(trimmer);
  return () => {
    extraTrimmers.delete(trimmer);
  };
}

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
  for (const trimmer of extraTrimmers) {
    try {
      trimmer(mode);
    } catch (err) {
      reportFrontendDiagnostic(
        '[idleCacheTrim] cache trimmer failed',
        err instanceof Error ? (err.stack ?? err.message) : String(err),
      );
    }
  }
}
