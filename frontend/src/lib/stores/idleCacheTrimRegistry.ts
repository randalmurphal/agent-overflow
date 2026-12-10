// Leaf registry for cold-cache trimmers registered by lazy or markdown-layer
// modules (Mermaid.svelte, Math.svelte, lazy stores). Kept free of imports into
// `markdown/` or other `stores/` so callers in `markdown-vendor` never form a
// circular chunk dependency with `stores/idleCacheTrim.ts`.

import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { createStore } from '../utils/store.svelte';

export type CacheTrimMode = 'idle' | 'hidden';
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
