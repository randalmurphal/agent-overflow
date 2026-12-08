// Deep read into upstream svelte's batch module for
// svelte-patch-batch-throw-cleanup.svelte.test.ts. Kept separate from
// svelteInternalRuntime.js so this suite runs against unpatched Svelte
// releases too (svelteInternalRuntime.js imports patch-only flush-caps.js).
import * as batch from '../../../../node_modules/svelte/src/internal/client/reactivity/batch.js';

export function hasPendingEagerBlockEffects() {
  return batch.eager_block_effects !== null;
}

export function hasLinkedBatch() {
  return batch.first_batch !== null;
}
