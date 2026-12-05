// Shared types for the bespoke timeline virtualizer engine
// (utils/virtual/). Pure data shapes and their constructors: no DOM, no
// Svelte imports.
// Design: docs/architecture/virtualizer-replacement-plan.md §2.

/** Inclusive mounted-row range. `[0, -1]` means "mount nothing". */
export type ItemsRange = readonly [startIndex: number, endIndex: number];

/**
 * A geometry change that moved content above the viewport top, reported by
 * the engine as an observation. The engine NEVER writes scrollTop — the
 * scroll controller's resolver decides what write `target` becomes
 * (verbatim, or redirected to the controller's own bottom target while
 * pinned at the bottom).
 */
export interface EngineCompensation {
  kind: 'remeasure-above' | 'head-splice';
  /** px the content above the viewport grew (+) or shrank (−). */
  delta: number;
  /** Absolute scrollTop that keeps the reading position stationary. */
  target: number;
}

/**
 * One engine output batch: the adapter applies `window`/`totalSize` to the
 * DOM and forwards `compensation` to the scroll controller. `null` from a
 * reducer entry point means nothing changed — the range-equality early-out
 * that keeps per-scroll-event work near-free.
 */
export interface EngineUpdate {
  window: ItemsRange;
  totalSize: number;
  compensation?: EngineCompensation;
}

/**
 * Per-row size estimate used for rows that have no measurement yet.
 * Backed by priors (utils/virtual/priors.ts): a per-row signature prior →
 * kind-based table → flat default. `at` MUST be stable per index between
 * structural changes — the size store's offsets memo bakes estimates in,
 * and the engine only invalidates that memo on structural events.
 *
 * Resolution is index-free: a prior is looked up by the row's own content
 * signature, not by its position, so a head splice (load-older prepend,
 * prune) needs no remap step here. An earlier design cached one
 * positional snapshot per thread and remapped it across splices via a
 * `shiftBase(count)` method — deleted along with the snapshot it
 * remapped (utils/virtual/priors.ts header).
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
  /**
   * Scroller content-box height from the adapter's own ResizeObserver —
   * async RO data, never a synchronous layout read. The controller's
   * read-free delta path (scroll/observers.ts) keys on it. While the
   * viewport holds still, the post-delta bottom target is pure
   * arithmetic. A change here signals that the content-box viewport
   * moved and cached scrollTop must be refreshed. Optional because RO-sourced
   * pipelines (the controller's own contentEl RO) have no scroller entry —
   * absent means "unknown", which disables the arithmetic path, never
   * misclassifies.
   */
  viewportHeight?: number;
}

import type { ScrollShiftMark, ScrollWriteKind } from '../scroll/types';

export type ScrollToIndexAlign = 'start' | 'center' | 'end' | 'nearest';

/**
 * The scroll owner a TimelineVirtualizer (or LongListVirtualizer) talks to.
 * The adapter never writes scrollTop: every imperative write goes through
 * `applyScrollTarget`, and every geometry change above the viewport goes
 * through `onCompensation`. The remaining members let a scroll controller
 * keep the adapter's offset mirror, shift accounting, navigation
 * cancellation and reading anchor consistent with the position ledger.
 */
// Function-valued properties, not method signatures: TypeScript checks
// property parameters contravariantly, so a handler that accepts only part
// of a parameter type (one compensation kind) is rejected.
export interface VirtualizerScrollHostMethods {
  /** Performs an imperative scroll write (scrollToIndex convergence). */
  readonly applyScrollTarget: (top: number) => void;
  /** Engine compensation observation, delivered post-flush and pre-paint.
   * `preTop` is the adapter's offset when the shift was queued;
   * `clampMark` is the shrink-clamp mark captured at that moment. */
  readonly onCompensation: (
    compensation: EngineCompensation,
    preTop?: number | null,
    clampMark?: ScrollShiftMark | null,
  ) => void;
  /** Authoritative bounded scroll position from the position ledger, so a
   * pre-commit scroll event never recenters the window to a stale offset. */
  readonly knownScrollTop: () => number | null;
  /** Live position resolved against any pending unacked `scrollBy` shift,
   * for pre-mutation anchoring and measurement classification. */
  readonly liveScrollTopForMutation: () => number | null;
  /** Monotonic shrink-clamp mark captured when compensation is queued, so
   * the controller deducts only clamps witnessed after it. */
  readonly captureShiftMark: () => ScrollShiftMark;
  /** Monotonic reader-input revision; a change cancels an in-flight
   * `scrollToIndex` convergence. */
  readonly readerInputRevision: () => number;
  /** Whether the viewport top is a reading position to hold stationary.
   * False while the owner holds bottom-follow intent, where its pin write
   * already absorbs growth. */
  readonly trackReadingAnchor: (offset?: number) => boolean;
}

/** A surface backed by the scroll controller (`virtualizerHost` on
 * `UseStickToBottomController`). Every member is required so a
 * controller-backed surface cannot be half-wired. */
export interface ControlledVirtualizerScrollHost extends VirtualizerScrollHostMethods {
  readonly kind: 'controlled';
}

/** Optional members of a standalone host. Absent members keep the adapter's
 * own defaults: no compensation consumer, the DOM offset as truth, no
 * reader-input cancellation, and an always-tracked reading anchor. */
export type StandaloneScrollHostOverrides = Partial<
  Omit<VirtualizerScrollHostMethods, 'applyScrollTarget'>
>;

/** A surface that owns its scroller without the scroll controller (static
 * lists, diff views, test harnesses). */
export interface StandaloneVirtualizerScrollHost extends StandaloneScrollHostOverrides {
  readonly kind: 'standalone';
  readonly applyScrollTarget: (top: number) => void;
}

export type VirtualizerScrollHost =
  | ControlledVirtualizerScrollHost
  | StandaloneVirtualizerScrollHost;

export function standaloneScrollHost(
  applyScrollTarget: (top: number) => void,
  overrides: StandaloneScrollHostOverrides = {},
): StandaloneVirtualizerScrollHost {
  return { ...overrides, kind: 'standalone', applyScrollTarget };
}

/**
 * Imperative surface of components/virtual/TimelineVirtualizer.svelte
 * (structurally satisfied by its component instance). `scrollToIndex`
 * computes the target in the engine and performs the write through the
 * scroll host's `applyScrollTarget` (`scrollHost` prop); `revalidate`
 * is the explicit host-layout geometry recheck; the rest are read-only
 * geometry queries.
 *
 * Indices are indices of the current `data`: a call first applies a data
 * change the virtualizer has not rendered yet. `measuredSizes` and `keyAt`
 * describe the rows the virtualizer holds by key and apply nothing, so a
 * derivation that produces `data` can call them.
 */
export interface TimelineVirtualizerHandle {
  scrollToIndex(index: number, opts?: { align?: ScrollToIndexAlign; offset?: number }): void;
  revalidate(): void;
  /** Resolves after mounted rows have remeasured and their geometry has committed. */
  measureMountedRows(signal: AbortSignal): Promise<void>;
  /**
   * Subscribe to this INSTANCE's content-geometry samples — the ONLY
   * way geometry leaves the virtualizer. The new subscriber
   * synchronously receives the current sample when the scroller has
   * already reported a width (the gate that starts deliveries); later
   * samples arrive as they are produced. The returned function
   * unsubscribes, and an unsubscribed source delivers nothing.
   *
   * Replayable and instance-bound on purpose. The fire-and-forget
   * geometry prop this replaced lost any sample published before its
   * consumer could take it — the scroll controller not yet attached —
   * dropped by the controller AND then suppressed forever by the
   * adapter's field-by-field dedupe, because the tuple never changed
   * again. That
   * left a populated first mount rendered at scrollTop=0 under a
   * sticky-bottom claim. Subscribing after attach, with the replay,
   * closes that window with no second observer and no polling; instance
   * identity is what makes an identical tuple from a NEW virtualizer
   * (the `{#key pane.threadId}` remount) replay rather than dedupe.
   */
  subscribeContentGeometry(onSample: (sample: ContentGeometrySample) => void): () => void;
  /**
   * The scroll controller wrote scrollTop (browser-rounded readback).
   * Wired from the controller's `onScrollTopWritten` option so the
   * engine's offset never lags an authored write — see
   * `VirtualEngine.noteScrollOffset`.
   */
  noteScrollTopWritten(top: number, kind?: ScrollWriteKind): void;
  getScrollOffset(): number;
  getViewportSize(): number;
  getScrollSize(): number;
  getTotalSize(): number;
  findItemIndex(offset: number): number;
  getItemOffset(index: number): number;
  sizeAt(index: number): number;
  isMeasuredAt(index: number): boolean;
  /** Measured heights of the held rows by key; unmeasured rows are absent. */
  measuredSizes(): Map<unknown, number>;
  /** Key of the held row at a scroll offset; undefined with no rows. */
  keyAt(offset: number): unknown;
}
