// Shared types for the bespoke timeline virtualizer engine
// (utils/virtual/). Pure data shapes and their constructors: no DOM, no
// Svelte imports.
// Design: docs/architecture/virtualizer-replacement-plan.md §2.

/** Inclusive mounted-row range. `[0, -1]` means "mount nothing". */
export type ItemsRange = readonly [startIndex: number, endIndex: number];

// Only the binding knows the current scroll position when a batch commits.
export interface EngineCompensation {
  kind: 'remeasure-above' | 'head-splice';
  delta: number;
}

export interface ScrollCorrection extends EngineCompensation {
  /** Current scrollTop destination, including header and intervening travel. */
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
  /** Content-box height measured by the list, including any cap on an intrinsic viewport. */
  viewportHeight: number;
}

import type { ScrollDestination, ScrollShiftMark, ScrollWriteKind, ScrollWriteOutcome } from '../scroll/types';

export type ScrollWriteListener = (top: number, kind: ScrollWriteKind) => void;

export type ScrollToIndexAlign = 'start' | 'center' | 'end' | 'nearest';

/** A correction can move the viewport with or without a change in measured geometry. */
export type ContentGeometryListener = (sample: ContentGeometrySample, shift?: 'only' | 'also') => void;

export interface VirtualizerConnection {
  /** Current viewport in the frame the host accepted for this event. */
  readonly handleScroll: (top: number) => void;
  /** Sample the reading line before a resize can precede the first scroll. */
  readonly beginReading: () => void;
  /** Restore the full range before computing a navigation target. */
  readonly restoreRange: () => void;
  readonly noteScrollTopWritten: ScrollWriteListener;
  /** Replay the current complete sample, then report changes after flush. */
  readonly subscribeContentGeometry: (onSample: ContentGeometryListener) => () => void;
}

// Function properties keep compensation parameters contravariant. The
// controller must accept every kind of geometry change from the adapter.
export interface ControlledVirtualizerScrollHost {
  readonly kind: 'controlled';
  /** One list lifetime. Register the write listener before replaying geometry. */
  readonly connect: (list: VirtualizerConnection) => () => void;
  /** Resolve a range-dependent target after releasing any held correction. */
  readonly applyScrollTarget: (to: ScrollDestination) => void;
  /** Use the first pre-layout sample for all changes in the same flush. */
  readonly captureShiftMark: (preTop: number) => ScrollShiftMark;
  readonly onCompensation: (change: ScrollCorrection, mark: ScrollShiftMark) => ScrollWriteOutcome;
  /** Authoritative bounded scroll position from the position ledger, so a
   * pre-commit scroll event never recenters the window to a stale offset. */
  readonly knownScrollTop: () => number | null;
  /** Changes when the controller accepts a sample, even at the same offset. */
  readonly positionRevision: () => number;
  /** Live position resolved against any pending unacked `scrollBy` shift,
   * for pre-mutation anchoring and measurement classification. */
  readonly liveScrollTopForMutation: () => number | null;
  /** Monotonic reader-input revision; a change cancels an in-flight
   * `scrollToIndex` convergence. */
  readonly readerInputRevision: () => number;
  /** The owner pins the bottom and handles growth there. */
  readonly followsBottom: () => boolean;
}

export interface StandaloneListConnection extends VirtualizerConnection {
  /** Align a mounted descendant as its row finishes measuring. */
  scrollToElement(target: HTMLElement, align: number | 'nearest'): void;
  /** Residual movement of a more specific reading point after row layout. */
  preserveScrollAnchor(delta: number): void;
}

// Standalone documents use DOM offsets. Only the controller has a ledger,
// with a pre-layout clamp mark and a separate live position.
export interface StandaloneVirtualizerScrollHost {
  readonly kind: 'standalone';
  readonly applyScrollTarget: ControlledVirtualizerScrollHost['applyScrollTarget'];
  readonly connect: (list: StandaloneListConnection) => () => void;
  readonly trackReadingAnchor?: (offset?: number) => boolean;
  readonly readerInputRevision: ControlledVirtualizerScrollHost['readerInputRevision'];
  readonly watchReaderInput: (scroller: HTMLElement) => () => void;
  readonly publishScroll: (top: number) => void;
  /** Move from the live DOM offset. The browser may have absorbed part of a shrink. */
  readonly onCompensation?: (change: ScrollCorrection, liveTop: number) => 'place' | 'shift';
}

export type VirtualizerScrollHost =
  | ControlledVirtualizerScrollHost
  | StandaloneVirtualizerScrollHost;

/**
 * Imperative surface of components/virtual/TimelineVirtualizer.svelte
 * (structurally satisfied by its component instance). `scrollToIndex`
 * computes the target in the engine and performs the write through the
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

/** Activity disclosures and history installs hold a scroll policy through
 * fresh measurement, including unchanged heights. The wait ends at commit,
 * abort or list destruction. Its end only authorizes releasing the hold. */
export interface MeasuredTimeline extends TimelineVirtualizerHandle {
  holdForRowMeasurements(signal: AbortSignal, select?: (index: number) => boolean): Promise<void>;
}
