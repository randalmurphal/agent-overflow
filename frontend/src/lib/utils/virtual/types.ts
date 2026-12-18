// Geometry, list queries and samples. The connection to the scroller
// belongs to utils/scroll/types.ts.

/** Inclusive mounted-row range. `[0, -1]` means "mount nothing". */
export type ItemsRange = readonly [startIndex: number, endIndex: number];

// Only the binding knows the current scroll position when a batch commits.
export interface EngineCompensation {
  kind: 'remeasure-above' | 'head-splice';
  delta: number;
}

/**
 * The adapter applies the window and total size before delivering the
 * correction. An unchanged window needs no update on scroll.
 */
export interface EngineUpdate {
  window: ItemsRange;
  totalSize: number;
  compensation?: EngineCompensation;
}

/**
 * The size store caches offsets using estimates for unmeasured rows.
 * Keep `at` stable per index between structural changes. When a row
 * moves, its content signature can still resolve a prior in priors.ts.
 */
export interface RowEstimate {
  at(index: number): number;
  /**
   * True when `at(index)` is the row's real rendered height, not a guess —
   * e.g. a diff line-block of N unwrapped lines at a fixed line height.
   * Exact rows count as measured (engine `isMeasuredAt`) and the adapter
   * skips observing them entirely. Exactness is a per-engine-instance
   * contract: if a mode switch changes row heights (word wrap), the
   * adapter rebuilds the engine rather than flipping this per row.
   */
  isExact?(index: number): boolean;
}

/**
 * One engine-sourced content-geometry sample, delivered by
 * TimelineVirtualizer after the template flush (DOM consistent, still
 * pre-paint). This replaces the scroll controller's contentEl
 * ResizeObserver in chat. `height` is the engine's total size plus its
 * optional leading header, which the outer wrapper's explicit height
 * makes identical to the virtualizer's scroll-content height. `width` is
 * the scroller's content-box width from the adapter's
 * own ResizeObserver (the single async width source — never a
 * synchronous layout read). The two settle fields are per-row settle
 * evidence for the controller's warm-up gate: everything mounted has
 * measured, and how far those first measurements landed from their
 * estimates (a priors-hit revisit measures ~0 correction; a cold
 * estimate cascade measures large ones).
 */
export interface ContentGeometrySample {
  /** Total scroll-content height, including the virtualizer's leading header. */
  height: number;
  /** Scroller content-box width (the wrap point; width-reflow classification). */
  width: number;
  /** Every row in the current mount window has received its first measurement. */
  windowMeasured: boolean;
  /** Max |measured − estimated| px over all first measurements since mount. */
  maxFirstMeasureCorrectionPx: number;
  /** Content-box height measured by the list, including any cap on an intrinsic viewport. */
  viewportHeight: number;
}

export type ScrollToIndexAlign = 'start' | 'center' | 'end' | 'nearest';

/**
 * Imperative surface of components/virtual/TimelineVirtualizer.svelte
 * (structurally satisfied by its component instance). `scrollToIndex`
 * aligns an engine row within the whole list and writes through the
 * scroll host's `applyScrollTarget` (`scrollHost` prop); `revalidate`
 * is the explicit host-layout geometry recheck; the rest are read-only
 * geometry queries.
 *
 * Indices are indices of the current `data`: a call first applies a data
 * change the virtualizer has not rendered yet. `measuredSize` and `keyAt`
 * describe the rows the virtualizer holds by key and apply nothing, so a
 * derivation that produces `data` can call them.
 */
export interface TimelineVirtualizerHandle {
  scrollToIndex(index: number, opts?: { align?: ScrollToIndexAlign; offset?: number }): void;
  revalidate(): void;
  getScrollOffset(): number;
  getViewportSize(): number;
  getScrollSize(): number;
  getTotalSize(): number;
  findItemIndex(offset: number): number;
  getItemOffset(index: number): number;
  sizeAt(index: number): number;
  isMeasuredAt(index: number): boolean;
  /** Actual heights by key, including earlier mounts still held by the engine. */
  measuredSize(key: unknown): number | undefined;
  /** Only reports from the currently mounted elements. */
  mountedSizes(): Map<unknown, number>;
  /** Key of the held row at a scroll offset; undefined with no rows. */
  keyAt(offset: number): unknown;
}
