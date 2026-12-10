// Leaf registry for cold-cache trimmers registered by lazy or markdown-layer
// modules (Mermaid.svelte, Math.svelte, lazy stores). Kept free of imports into
// `markdown/` or other `stores/` so callers in `markdown-vendor` never form a
// circular chunk dependency with `stores/idleCacheTrim.ts`.

import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { createStore } from '../utils/store.svelte';

/** How far a trim goes.
 *
 * - `idle`: the page is visible, input is quiet, and no pane is draining a
 *   reveal. Caches keep a warm floor so what the reader returns to repaints
 *   from memory.
 * - `busy`: the page has been continuously streaming past the max-wait ceiling
 *   (`LOCAL_TRIM_MAX_WAIT_MS`) while a pane is still draining its reveal. Cold
 *   unretained caches trim to their warm floor as in `idle`, while trimmers
 *   that serve an in-progress reveal (such as `liveCodeSpans`) keep their
 *   entries until the drain finishes.
 * - `hidden`: the page is not shown (minimized window, background tab).
 *   Caches a remount rebuilds synchronously drop to zero, and so do the
 *   heavy pools (review text past its budget, parked terminals). Caches
 *   whose miss paints a placeholder first (payload bodies, highlight
 *   spans, thread snapshots, projection sources) keep their idle floor,
 *   so a row remounted after the page shows again paints as before. What
 *   a mounted surface holds or pins stays in all modes. */
export type CacheTrimMode = 'idle' | 'busy' | 'hidden';
export type CacheTrimmer = (mode: CacheTrimMode) => void;

const store = createStore();
const extraTrimmers = store.registry(new Set<CacheTrimmer>());

/** Register a module's cold-cache trimmer without pulling that module into
 *  the startup graph (e.g. Mermaid.svelte, Math.svelte). */
export function registerIdleCacheTrimmer(trimmer: CacheTrimmer): () => void {
  extraTrimmers.add(trimmer);
  return () => {
    extraTrimmers.delete(trimmer);
  };
}

/** Run every registered cold-cache trimmer, isolating per-trimmer errors. */
export function runRegisteredIdleCacheTrimmers(mode: CacheTrimMode): void {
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
