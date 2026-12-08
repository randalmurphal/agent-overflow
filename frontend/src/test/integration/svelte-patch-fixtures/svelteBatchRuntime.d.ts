// Types for svelteBatchRuntime.js.

/** Whether Svelte's module-level `eager_block_effects` collector is currently non-null. */
export declare function hasPendingEagerBlockEffects(): boolean;

/** Whether Svelte's global batch list (`first_batch`) currently holds any linked batch. */
export declare function hasLinkedBatch(): boolean;
