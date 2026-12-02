<script lang="ts" generics="T">
  import { createMeasurementBarrier } from '../../utils/virtual/measurementBarrier';
  import { onDestroy, untrack, type Snippet } from 'svelte';
  import { createEngine, mergeCompensations } from '../../utils/virtual/engine';
  import {
    classifyKeyedSequenceMutation,
    keyedReorderPermutation,
  } from '../../utils/virtual/keys';
  import {
    projectVirtualPlane,
    type GlobalPlaneRow,
    type VirtualPlaneState,
  } from '../../utils/virtual/plane';
  import { createRowEstimate } from '../../utils/virtual/priors';
  import { UNMEASURED } from '../../utils/virtual/sizes';
  import {
    measureReadingAnchorShift,
    readingAnchorContainsOffset,
    sampleReadingAnchor,
    type ReadingAnchor,
  } from '../../utils/virtual/readingAnchor';
  import type {
    ContentGeometrySample,
    EngineCompensation,
    EngineUpdate,
    RowEstimate,
    ScrollToIndexAlign,
  } from '../../utils/virtual/types';
  import { observedScrollTopFromEvent, recordScrollEventObservation } from '../../utils/scroll/eventObservation';
  import { reportFrontendDiagnostic } from '../../utils/frontendErrorCapture';
  import VirtualRow from './VirtualRow.svelte';

  // The bespoke timeline virtualizer adapter: binds the pure engine
  // (utils/virtual/) to the DOM. One lazy ResizeObserver measures every
  // mounted row and, for fixed viewports, the scroller; scroll events feed
  // the engine's range computation; engine updates come back as one window +
  // container height application per input batch. Intrinsically-sized nested
  // viewports use the separate max-height contract below so a row delivery
  // never observes and then resizes its own ancestor.
  //
  // Ownership contract (plan §2): this component NEVER writes scrollTop.
  // Geometry changes that would move content above the viewport surface
  // as `onCompensation` observations for the scroll controller's
  // resolver; imperative scrolls (scrollToIndex) go through the REQUIRED
  // `applyScrollTarget` prop so the controller performs and tags the
  // write — test harnesses pass a direct writer, so the exception lives
  // in test code, not here. The component is also the
  // controller's content-geometry source: the spacer height it writes IS
  // the content height, so chat runs no second ResizeObserver over the
  // content element. The ONLY way out is `subscribeContentGeometry` on
  // the handle: replayable and instance-bound, so a consumer subscribes
  // AFTER its own machinery (the scroll controller's `attach`) is ready
  // and still receives the sample this instance already published. A
  // fire-and-forget geometry prop used to exist beside it and is
  // deliberately gone — it silently lost any sample published before
  // its consumer could take it, and the dedupe never re-offered the
  // tuple (the 2026-08-29 populated-first-mount-at-scrollTop-0 bug).
  //
  // Constructor-once by design: `estimate`, `bufferSize`, and `renderAll`
  // configure the engine at mount. The `{#key pane.threadId}` remount is
  // the per-thread reset boundary — there is deliberately no live
  // snapshot-replay prop to resolve pre-mount (the footgun the old
  // cache-replay dance existed to feed).

  const DEFAULT_ESTIMATE_PX = 56;
  // Extra buffer rendered above + below the viewport so fast scrolls
  // (trackpad fling, scrollbar drag) don't outrun the rendered window,
  // which shows as text disappearing under the composer and reappearing.
  // The window recenters on every scroll event (any landing point mounts
  // same-frame), so the buffer only bridges the compositor-vs-main-thread
  // gap: 1-2 frames of scroll velocity in the steady state, plus
  // main-thread stall bursts (streaming markdown parse, highlight ingest:
  // tens of ms) at fling speed. It also lets row-size estimate
  // corrections and async row content (images, first-visit
  // mermaid/katex/spans) settle offscreen instead of at the visible edge.
  //
  // Not a memory dial: buffered rows cost DOM, not raster, since tiles
  // exist only near each pane's viewport, and a parked-at-bottom pane
  // fills only the buffer above it. Below ~800px the stall and fling
  // blanking above shows, for low-single-digit-MB DOM savings; 1200 is
  // about a viewport of stall insurance.
  const DEFAULT_BUFFER_PX = 1200;
  // Matches upstream virtua's scrollend timing, which the app's snapshot
  // persistence and the browser harness quiet-waits already assume.
  const SCROLL_END_DEBOUNCE_MS = 150;
  // Wheel events landing 50–150ms after the last scroll event mean the
  // gesture is still alive even though scroll events paused (dropped
  // frames); hold the synthetic scrollend until it drains.
  const WHEEL_CONTINUATION_MIN_MS = 50;
  const WHEEL_CONTINUATION_MAX_MS = 150;
  // An imperative index scroll re-converges while destination rows
  // measure; each pass renews a 150ms settle window (upstream timing),
  // which then also waits out INDEX_SCROLL_SETTLE_FRAMES rendered frames.
  const INDEX_SCROLL_SETTLE_MS = 150;
  // The measurement a pass's write causes lands in the first frame rendered
  // after it: the write's scroll event mounts rows, and their
  // ResizeObserver delivery follows that frame's rAF callbacks. The second
  // rAF is the first point where that delivery has run. A main thread too
  // busy to render for 150ms otherwise ended the navigation before the
  // measurement that moved its destination, which then stayed off screen.
  const INDEX_SCROLL_SETTLE_FRAMES = 2;
  const INDEX_SCROLL_MAX_PASSES = 8;
  // How far a write may land from the target this adapter asked for (a
  // pending index scroll's destination, a delivered compensation) and
  // still count as that request. Covers fractional scrollTop
  // quantization.
  const SCROLL_TAKEOVER_TOLERANCE_PX = 2;

  interface Props {
    data: readonly T[];
    getKey: (item: T, index: number) => unknown;
    /** Exact-height content before the first data row. It stays outside
     * keyed row identity so a prepend cannot move the header to a new row
     * and silently change the retained row's geometry. */
    header?: Snippet;
    /** Rendered header height in CSS px. Required when `header` is set. */
    headerSize?: number;
    /** External scroll container. The engine never owns or styles it. */
    scrollRef?: HTMLElement;
    /**
     * Makes the external scroller size to virtual content up to this CSS
     * max-height. The virtualizer applies the same value to the scroller and
     * an isolated measurement probe, then derives viewport height as
     * min(totalSize, measuredLimit). In this mode it never observes the
     * scroller: a row ResizeObserver callback changes the virtual container's
     * height, so observing that auto-height ancestor would defer its
     * notification and emit a ResizeObserver loop error.
     */
    intrinsicViewportMaxHeight?: string;
    /** Per-row size estimate (priors → kind table → default). */
    estimate?: RowEstimate;
    /** Symmetric overscan px on each side of the visible range. */
    bufferSize?: number;
    /** Mount every row (happy-dom unit-test seam). */
    renderAll?: boolean;
    /** The stable mounted-row plane. */
    renderPlane?: HTMLDivElement;
    onscroll?: (offset: number) => void;
    onscrollend?: () => void;
    /** Engine compensation observations → scroll controller resolver. */
    onCompensation?: (compensation: EngineCompensation) => void;
    /** Performs an imperative scroll write (controller chokepoint).
     * Required — the adapter can never write scrollTop itself; test
     * harnesses pass a direct writer. */
    applyScrollTarget: (top: number) => void;
    /** Whether the viewport top is a READING position that must be held
     * stationary. False while the controller holds bottom-follow intent:
     * there the per-beat pin write already absorbs growth anywhere in the
     * content, so tracking a reading anchor would cost a hit-test per
     * scroll event and change nothing. Defaults to always-track. */
    trackReadingAnchor?: (offset?: number) => boolean;
    children: Snippet<[item: T, index: number]>;
  }

  let {
    data,
    getKey,
    header,
    headerSize,
    scrollRef,
    intrinsicViewportMaxHeight,
    estimate,
    bufferSize = DEFAULT_BUFFER_PX,
    renderAll = false,
    renderPlane = $bindable(),
    onscroll,
    onscrollend,
    onCompensation,
    applyScrollTarget,
    trackReadingAnchor,
    children,
  }: Props = $props();

  function validateIntrinsicViewportMaxHeight(value: string | undefined): string | undefined {
    if (value === undefined) return undefined;
    const trimmed = value.trim();
    if (
      trimmed === '' ||
      (typeof CSS !== 'undefined' && !CSS.supports('height', trimmed))
    ) {
      throw new Error('TimelineVirtualizer intrinsicViewportMaxHeight must be a valid CSS height');
    }
    return trimmed;
  }

  // Unlike engine construction options, viewport ownership is a DOM contract
  // and remains transition-safe when a caller changes it. The attachment
  // effect below unobserves the prior owner, restores its inline max-height,
  // and observes the new owner in the same flush.
  const intrinsicViewportLimitCss = $derived(
    validateIntrinsicViewportMaxHeight(intrinsicViewportMaxHeight),
  );

  function validatedHeaderSize(snippet: Snippet | undefined, size: number | undefined): number {
    if (!snippet) {
      if (size !== undefined && size !== 0) {
        throw new Error('TimelineVirtualizer headerSize requires a header snippet');
      }
      return 0;
    }
    if (size === undefined || !Number.isFinite(size) || size < 0) {
      throw new Error('TimelineVirtualizer headerSize must be a finite non-negative number');
    }
    return size;
  }

  const renderHeaderSize = $derived(validatedHeaderSize(header, headerSize));
  let actualScrollOffset = 0;

  function engineOffsetFor(offset: number): number {
    return Math.max(0, offset - renderHeaderSize);
  }

  function publicCompensation(compensation: EngineCompensation): EngineCompensation {
    return {
      ...compensation,
      target: Math.max(0, actualScrollOffset + compensation.delta),
    };
  }

  // untrack: constructor-once by design (see the header block).
  const engineEstimate = untrack(
    () => estimate ?? createRowEstimate({ defaultSize: DEFAULT_ESTIMATE_PX }),
  );
  const engine = untrack(() =>
    createEngine({
      itemCount: data.length,
      estimate: engineEstimate,
      bufferSize,
      renderAll,
    }),
  );

  // Bumped on every engine update so mounted-row offsets re-read even
  // when the window range itself is unchanged (e.g. a mid-window
  // remeasure shifts the rows below it).
  let geometryVersion = $state(0);

  function applyUpdate(update: EngineUpdate | null): void {
    if (!update) return;
    geometryVersion++;
    if (update.compensation) queueCompensation(publicCompensation(update.compensation));
  }

  // ------------------------------------------------------------------
  // Post-flush write timing
  // ------------------------------------------------------------------
  // applyUpdate lands engine geometry in Svelte state; the DOM (spacer
  // height, row offsets) reflects it only after the template flush.
  // Compensation delivery and index-scroll convergence both end in a
  // scrollTop write against live DOM geometry: delivered pre-flush, a
  // target beyond the STALE scrollHeight clamps (the pinned tail visibly
  // shifts by the growth delta, or the spring inherits the whole
  // correction as a multi-frame chase), and the resolver samples a stale
  // bottom target. This effect delivers both after the DOM is
  // consistent, still before paint — the same timing virtua's patched
  // applier seam had, which the resolver tiers were calibrated against.
  let pendingCompensation: EngineCompensation | null = null;
  let deliveredGeometryVersion = -1;
  let deliveredContentGeometryTrigger = -1;
  let deliveredDataSnapshot: object | null = null;
  let appliedIntrinsicViewportLimitCss: string | undefined;

  function queueCompensation(next: EngineCompensation): void {
    const prior = pendingCompensation;
    if (!prior) {
      pendingCompensation = next;
      return;
    }
    // Two engine updates in one flush (e.g. a head splice and a
    // measurement batch). Both targets derive from the same engine scroll
    // offset, so the merge recomputes the exact combined target from the
    // summed deltas (see mergeCompensations).
    pendingCompensation = mergeCompensations(prior, next, actualScrollOffset);
  }

  // The target of the compensation being handed to the consumer, set only
  // while it performs that write. A readback that lands on it continues
  // this adapter's own positioning; any other authored write is the scroll
  // owner taking the viewport over (see noteScrollTopWritten).
  let deliveringCompensationTarget: number | null = null;

  // Synchronize the engine's scrollOffset and `actualScrollOffset` to the live
  // scroller position before anchoring a splice/reorder or classifying row
  // measurements. Fast compositor scrolling whose scroll event has not arrived
  // yet would otherwise cause `applyKeyedReorder` or `applyMeasurements` to
  // anchor or classify rows against the stale pre-scroll position.
  function syncLiveScrollBeforeMutation(checkBottomClamp: boolean): void {
    const scroller = observedScroller;
    if (!scroller) return;
    const liveTop = scroller.scrollTop;
    const travel = liveTop - actualScrollOffset;
    if (Math.abs(travel) <= 0.01) return;
    if (checkBottomClamp && liveTop < actualScrollOffset) {
      // A shrinking row above the viewport can cause the browser to clamp
      // scrollTop down to the new maxScroll before ResizeObserver fires. Do
      // not mistake that clamp for upward user scroll.
      const maxScroll = Math.max(0, scroller.scrollHeight - scroller.clientHeight);
      if (liveTop >= maxScroll - 1) return;
    }
    if (headSpliceAnchor) {
      headSpliceAnchor.relativeTop -= travel;
    }
    if (readingAnchor && Math.abs(liveTop - anchorScrollTop) > 0.01) {
      if (!readingAnchorContainsOffset(readingAnchor, liveTop - anchorScrollTop)) {
        readingAnchor = null;
      }
    }
    actualScrollOffset = liveTop;
    engine.noteScrollOffset(engineOffsetFor(liveTop));
    const liveAnchor = headAnchorAt(liveTop);
    if (liveAnchor) latestViewportAnchor = liveAnchor;
  }

  // Rebase a compensation onto live `scrollTop` if scrolling occurred between
  // queueing a compensation and delivering it post-flush.
  function rebaseCompensationToLiveScroll(compensation: EngineCompensation): EngineCompensation {
    const scroller = observedScroller;
    if (!scroller) return compensation;
    const liveTop = scroller.scrollTop;
    const travel = liveTop - actualScrollOffset;
    if (Math.abs(travel) <= 0.01) return compensation;
    if (compensation.delta < 0) {
      const maxScroll = Math.max(0, scroller.scrollHeight - scroller.clientHeight);
      if (liveTop >= maxScroll - 1 && actualScrollOffset > maxScroll) {
        return compensation;
      }
    }
    if (headSpliceAnchor) {
      headSpliceAnchor.relativeTop -= travel;
    }
    return {
      ...compensation,
      target: Math.max(0, liveTop + compensation.delta),
    };
  }

  function deliverCompensation(compensation: EngineCompensation): void {
    const effective = rebaseCompensationToLiveScroll(compensation);
    deliveringCompensationTarget = effective.target;
    try {
      onCompensation?.(effective);
    } finally {
      deliveringCompensationTarget = null;
    }
  }

  // Header geometry is exact and therefore has no ResizeObserver delivery
  // to tell the engine that data rows moved. Report the move directly when
  // the reader is below the old header. At the top, scrollTop stays zero so
  // the header itself remains the reading anchor.
  let priorHeaderSize = untrack(() => validatedHeaderSize(header, headerSize));
  $effect.pre(() => {
    const next = renderHeaderSize;
    const prior = priorHeaderSize;
    if (next === prior) return;
    priorHeaderSize = next;
    geometryVersion++;
    syncLiveScrollBeforeMutation(false);
    if (actualScrollOffset >= prior) {
      const delta = next - prior;
      queueCompensation({
        kind: 'head-splice',
        delta,
        target: Math.max(0, actualScrollOffset + delta),
      });
    }
  });

  $effect(() => {
    const currentIntrinsicViewportLimitCss = intrinsicViewportLimitCss;
    if (currentIntrinsicViewportLimitCss !== appliedIntrinsicViewportLimitCss) {
      appliedIntrinsicViewportLimitCss = currentIntrinsicViewportLimitCss;
      // A delivery for the old probe cannot size the new mode. Fixed mode
      // receives a mandatory scroller delivery; intrinsic mode receives one
      // from the newly observed probe.
      intrinsicViewportLimitPx = undefined;
    }
    if (currentIntrinsicViewportLimitCss !== undefined) {
      untrack(applyIntrinsicViewportSize);
    }
    const currentGeometryVersion = geometryVersion;
    const currentData = reconciledData;
    const currentContentGeometryTrigger = contentGeometryTrigger;
    const geometryChanged = currentGeometryVersion !== deliveredGeometryVersion;
    const dataChanged = currentData !== deliveredDataSnapshot;
    const contentGeometryTriggerChanged =
      currentContentGeometryTrigger !== deliveredContentGeometryTrigger;
    deliveredGeometryVersion = currentGeometryVersion;
    deliveredDataSnapshot = currentData;
    deliveredContentGeometryTrigger = currentContentGeometryTrigger;
    const compensation = pendingCompensation;
    pendingCompensation = null;
    untrack(() => {
      if (compensation) {
        deliverCompensation(compensation);
        syncEngineToLiveScrollTop();
        // The controller's compensation write moves the position by the
        // content shift it preserves across; a pending index scroll's
        // takeover check must expect the same shift or it would read its
        // own side's write as a takeover and die mid-restore. Only when a
        // consumer is attached: undelivered compensation writes nothing,
        // so the expectation must not move either.
        if (onCompensation) noteCompensationForIndexScroll(compensation.delta);
      }
      convergeIndexScroll();
      const spliceCorrected = correctHeadSpliceAnchor();
      const structuralChange = dataChanged && currentData.mutation.kind !== 'unchanged';
      if (geometryChanged || structuralChange || contentGeometryTriggerChanged) {
        maybeDeliverContentGeometry();
      }
      reportNonFiniteGeometry();
      if (measurementBarrier.active && (engine.getItemCount() === 0 || windowFullyMeasured())) {
        measurementBarrier.commit();
      }
      // Strictly last: row offsets and the container height are flushed
      // and the controller has performed any compensation write, so this
      // is the settled layout the NEXT measurement must be judged against.
      // Sampling before the write would bake the pre-compensation
      // position into the anchor and double-count it next pass.
      // A same-key content update must retain the PRE-update intra-row
      // reading anchor until ResizeObserver attributes the resulting size
      // delta. Refreshing here would sample the already-grown DOM and erase
      // the shift. Geometry updates run this effect again after measurement;
      // structural key changes need a fresh anchor immediately.
      if (geometryChanged || structuralChange) {
        const consumed = straddleShiftConsumed;
        straddleShiftConsumed = false;
        refreshReadingAnchor(
          actualScrollOffset,
          compensation !== null || spliceCorrected || consumed || structuralChange,
        );
      }
    });
  });

  // ------------------------------------------------------------------
  // Engine-sourced content geometry (the controller's contentRO merge)
  // ------------------------------------------------------------------
  // The spacer's explicit height makes the engine's totalSize identical
  // to the content element's height, so this component IS the content-
  // geometry source: one sample per actual change, delivered from the
  // post-flush effect above (DOM consistent, pre-paint — the same timing
  // argument as compensation delivery). Width comes from the scroller's
  // RO entry (the single async content-box width source — never a
  // synchronous layout read, per the width-oscillation contract). The
  // settle fields are warm-gate evidence: window fully measured + how far
  // first measurements landed from their estimates (a priors-hit revisit
  // measures ~0; a cold estimate cascade measures large corrections).
  //
  // Deliveries start only once the scroller RO has reported a width —
  // the same first-delivery timing the contentEl RO had. Samples repeat
  // only when the tuple changes, so scroll-driven effect runs (window
  // shifts at constant geometry) deliver nothing.
  let contentGeometryTrigger = $state(0);
  let scrollerContentWidth: number | undefined;
  let scrollerContentHeight: number | undefined;
  let maxFirstMeasureCorrectionPx = 0;
  let lastGeometrySample: ContentGeometrySample | undefined;
  // Subscribers reach this source through the imperative handle
  // (`subscribeContentGeometry`), so a consumer can attach its own
  // machinery FIRST and then take
  // the sample this instance has already published. A Set rather than an
  // array because the unsubscribe is a delete BY IDENTITY, and because
  // deleting during iteration is defined not to visit the removed entry
  // — a callback that unsubscribes itself mid-delivery is safe. Nothing
  // is allocated to maintain it: entries change only on
  // subscribe/unsubscribe, never per sample.
  const geometrySubscribers = new Set<(sample: ContentGeometrySample) => void>();

  function windowFullyMeasured(): boolean {
    const [start, end] = engine.getWindow();
    const lastIndex = Math.min(end, engine.getItemCount() - 1);
    const firstIndex = Math.max(0, start);
    // An empty window has measured nothing — never report settle
    // evidence for it (the empty-timeline paths use markAtBottom /
    // skipWarmup instead of the warm gate).
    if (lastIndex < firstIndex) return false;
    for (let index = firstIndex; index <= lastIndex; index++) {
      if (!engine.isMeasuredAt(index)) return false;
    }
    return true;
  }

  /**
   * The sample describing the surface RIGHT NOW, or undefined before the
   * scroller RO has reported a width (the first-delivery gate the
   * contentEl RO had). Pure read of already-computed state — no layout.
   */
  function buildContentGeometrySample(): ContentGeometrySample | undefined {
    if (scrollerContentWidth === undefined) return undefined;
    return {
      height: engine.getTotalSize() + renderHeaderSize,
      width: scrollerContentWidth,
      windowMeasured: windowFullyMeasured(),
      maxFirstMeasureCorrectionPx,
      viewportHeight: scrollerContentHeight,
    };
  }

  function maybeDeliverContentGeometry(): void {
    // Nobody is listening: skip the window-measured scan entirely (the
    // review surfaces mount this component with no geometry consumer).
    // A subscriber arriving later does not lose anything — it is handed
    // a freshly built sample at subscribe time.
    if (geometrySubscribers.size === 0) return;
    const sample = buildContentGeometrySample();
    if (!sample) return;
    const prev = lastGeometrySample;
    // Field-by-field on purpose — but TypeScript will NOT flag a field
    // added to ContentGeometrySample and missed here; a missed field
    // silently swallows deliveries that differ only in it. Update this
    // compare alongside the type. The dedupe is per INSTANCE and stays
    // harmless for a late consumer: replay comes from subscription, not
    // from re-delivering a suppressed tuple.
    if (
      prev &&
      prev.height === sample.height &&
      prev.width === sample.width &&
      prev.windowMeasured === sample.windowMeasured &&
      prev.maxFirstMeasureCorrectionPx === sample.maxFirstMeasureCorrectionPx &&
      prev.viewportHeight === sample.viewportHeight
    ) {
      return;
    }
    lastGeometrySample = sample;
    // Deleting during iteration is safe (a removed entry is not
    // visited), so a callback that unsubscribes itself is fine.
    for (const notify of geometrySubscribers) notify(sample);
  }

  // Recomputes on EVERY data identity change (each streaming beat passes
  // a fresh items array), even when the window and offsets held still.
  // That reactivity is load-bearing — a mounted row's item reference must
  // stay live for its content to update mid-stream — so gating this on
  // engine versions alone cannot work. The rebuild is O(window)
  // descriptors with matching keys; the keyed diff writes no DOM when
  // geometry is unchanged.
  interface RenderRow {
    item: T;
    key: unknown;
    index: number;
    offset: number;
    measured: boolean;
    observe: boolean;
  }

  let planeState: VirtualPlaneState<unknown> = {
    anchorKey: null,
    localOffsets: new Map(),
  };
  let planeDataSnapshot: object | null = null;

  // Rows from the previous projection pass, by key, for identity reuse
  // below. Plain Map, replaced wholesale each pass — entries for keys that
  // left the window die with the old Map.
  let rowReuse = new Map<unknown, RenderRow>();

  const projection = $derived.by(() => {
    void geometryVersion;
    const current = reconciledData;
    const currentData = current.items;
    const currentKeys = current.keys;
    const windowRange = engine.getWindow();
    const [start, end] = windowRange;
    const firstIndex = Math.max(0, start);
    const lastIndex = Math.min(end, currentData.length - 1);
    const rowCount = lastIndex >= firstIndex ? lastIndex - firstIndex + 1 : 0;
    const globalRows: GlobalPlaneRow<unknown>[] = [];
    for (let i = 0; i < rowCount; i++) {
      const index = firstIndex + i;
      globalRows.push({
        key: currentKeys[index],
        offset: engine.getItemOffset(index),
        size: engine.sizeAt(index),
      });
    }
    const newDataSnapshot = current !== planeDataSnapshot;
    planeDataSnapshot = current;
    const plane = projectVirtualPlane(
      globalRows,
      planeState,
      newDataSnapshot && (current.mutation.kind === 'head' || current.mutation.kind === 'keyed'),
      engine.getTotalSize(),
    );
    planeState = plane;
    // An unchanged row keeps its previous OBJECT, not just its values. Check
    // against `rowReuse` before allocating a new RenderRow so steady-state
    // streaming ticks allocate zero descriptor objects for unchanged rows.
    const rows: RenderRow[] = [];
    const reused = new Map<unknown, RenderRow>();
    const isExact = engineEstimate.isExact;
    for (let i = 0; i < rowCount; i++) {
      const index = firstIndex + i;
      const key = currentKeys[index];
      const item = currentData[index];
      const offset = plane.localOffsets.get(key) ?? 0;
      const measured = engine.isMeasuredAt(index);
      const observe = !(isExact?.(index) ?? false);
      const previous = rowReuse.get(key);
      let row: RenderRow;
      if (
        previous &&
        previous.item === item &&
        previous.index === index &&
        previous.offset === offset &&
        previous.measured === measured &&
        previous.observe === observe
      ) {
        row = previous;
      } else {
        row = { item, key, index, offset, measured, observe };
      }
      rows.push(row);
      reused.set(key, row);
    }
    rowReuse = reused;
    return { rows, plane: plane.geometry };
  });

  const rows = $derived(projection.rows);

  // ------------------------------------------------------------------
  // Data changes (tail append/trim, load-older head splice, reorders)
  // ------------------------------------------------------------------
  // Keys are compared every beat, not just lengths: a same-length upsert
  // can REORDER rows (e.g. a queued user message repositioned to its
  // turn tail by the interrupt promote), and a moved row keeps its DOM
  // size — no RO delivery follows to correct a position-keyed
  // measurement, so the stale offsets would persist until an unrelated
  // resize (the prose-overlaps-message bug, 2026-07-03). Pure head/tail
  // changes stay on the applyLength path (its head-splice compensation
  // kind is load-bearing for load-older); anything else remaps measured
  // sizes by row identity.
  const UNCHANGED_KEY_MUTATION = { kind: 'unchanged', headSplice: 0 } as const;
  const TAIL_APPEND_KEY_MUTATION = { kind: 'tail', headSplice: 0 } as const;

  function keysFor(items: readonly T[]): { keys: unknown[]; unique: Set<unknown> } {
    const keys: unknown[] = [];
    const unique = new Set<unknown>();
    for (let index = 0; index < items.length; index++) {
      const key = getKey(items[index], index);
      if (unique.has(key)) {
        throw new Error('TimelineVirtualizer requires a unique key for every row');
      }
      unique.add(key);
      keys.push(key);
    }
    return { keys, unique };
  }

  const initialKeys = untrack(() => keysFor(data));
  let prevKeys: readonly unknown[] = initialKeys.keys;
  let prevKeySet: Set<unknown> = initialKeys.unique;

  // This reconciliation is a render dependency, not an effect. An effect.pre
  // still lets Svelte derive one intermediate template from NEW data and the
  // OLD engine range before the effect's state bump schedules its second
  // flush. On a large head prune that transient range is empty, so every
  // visible keyed row unmounts and remounts in one mutation batch. Reading
  // `reconciledData` is now the only door to the render data: it updates the
  // non-reactive engine first and returns that exact keyed snapshot, making an
  // unreconciled data/range pair structurally unavailable to the template.
  // The data the engine last applied. It differs from
  // `deliveredDataSnapshot` while a handle call has applied a change the
  // rows have not rendered yet, when the row elements still sit at the
  // previous data's indices.
  let latestReconciledData: object | null = null;
  const reconciledData = $derived.by(() => {
    const items = data;
    const prev = prevKeys;
    const prevLen = prev.length;
    const nextLen = items.length;

    // Fast path for the two dominant streaming shapes (unchanged key sequence
    // and pure tail append): `prev` is already verified unique, so matching
    // its prefix skips rebuilding a full key array and full uniqueness Set on
    // every reveal beat.
    if (nextLen >= prevLen) {
      let prefixMatches = true;
      for (let i = 0; i < prevLen; i++) {
        if (getKey(items[i], i) !== prev[i]) {
          prefixMatches = false;
          break;
        }
      }
      if (prefixMatches) {
        if (nextLen === prevLen) {
          const next = { items, keys: prev, mutation: UNCHANGED_KEY_MUTATION };
          latestReconciledData = next;
          return next;
        }
        const nextKeys = prev.slice();
        const added = nextLen - prevLen === 1 ? null : new Set<unknown>();
        for (let i = prevLen; i < nextLen; i++) {
          const key = getKey(items[i], i);
          if (prevKeySet.has(key) || added?.has(key)) {
            throw new Error('TimelineVirtualizer requires a unique key for every row');
          }
          added?.add(key);
          nextKeys.push(key);
        }
        for (let i = prevLen; i < nextLen; i++) {
          prevKeySet.add(nextKeys[i]);
        }
        prevKeys = nextKeys;
        queueUpdate(engine.applyLength(nextLen, 0));
        const next = { items, keys: nextKeys, mutation: TAIL_APPEND_KEY_MUTATION };
        latestReconciledData = next;
        return next;
      }
    }

    const built = keysFor(items);
    const nextKeys = built.keys;
    prevKeys = nextKeys;
    prevKeySet = built.unique;
    const mutation = classifyKeyedSequenceMutation(prev, nextKeys);
    switch (mutation.kind) {
      case 'unchanged':
        break;
      case 'head':
        syncLiveScrollBeforeMutation(false);
        armHeadSpliceAnchor();
        queueUpdate(engine.applyLength(nextKeys.length, mutation.headSplice));
        break;
      case 'tail':
        queueUpdate(engine.applyLength(nextKeys.length, mutation.headSplice));
        break;
      case 'keyed':
        syncLiveScrollBeforeMutation(false);
        queueUpdate(engine.applyKeyedReorder(keyedReorderPermutation(prev, nextKeys)));
    }
    const next = { items, keys: nextKeys, mutation };
    latestReconciledData = next;
    return next;
  });

  function queueUpdate(update: EngineUpdate | null): void {
    if (update?.compensation) queueCompensation(publicCompensation(update.compensation));
  }

  // Handle reads in index space answer against the data the caller passed.
  // A caller can read between a data change and the flush that renders it:
  // animation-frame owners share one native frame, so a nav-rail sync runs
  // right after the reveal that grew the rows. Answered from the previous
  // rows, its indices address rows the engine does not hold.
  function reconcile(): void {
    untrack(() => reconciledData);
  }

  // A non-finite total leaves an empty window and a blank viewport with no
  // error anywhere, so report it.
  function reportNonFiniteGeometry(): void {
    const total = engine.getTotalSize();
    if (Number.isFinite(total)) return;
    const [start, end] = engine.getWindow();
    reportFrontendDiagnostic(
      'TimelineVirtualizer: content size is not finite',
      `total=${total} rows=${engine.getItemCount()} window=${start}..${end}`,
    );
  }

  const renderTotalSize = $derived.by(() => {
    void geometryVersion;
    void reconciledData;
    return engine.getTotalSize();
  });

  const renderHeader = $derived.by(() => {
    void geometryVersion;
    void reconciledData;
    return header && (data.length === 0 || engine.getWindow()[0] === 0) ? header : undefined;
  });

  const plane = $derived(projection.plane);

  // ------------------------------------------------------------------
  // Measurement: one lazy ResizeObserver for rows + the viewport owner
  // ------------------------------------------------------------------
  let resizeObserver: ResizeObserver | undefined;
  let intrinsicViewportLimitEl = $state<HTMLDivElement | undefined>();
  let intrinsicViewportLimitPx: number | undefined;
  let deferNewRowObservations = false;
  let deferredRowObservationFrame: number | undefined;
  const deferredRowObservations = new Set<HTMLElement>();
  const rowIndexes = new WeakMap<Element, number>();
  // Reverse lookup for headAnchorAt. `setRowIndex` removes an element's prior
  // index before installing its new one, so a large head prune cannot retain
  // mounted DOM through unreachable high-index entries.
  const rowElementByIndex = new Map<number, HTMLElement>();
  let observedScroller: HTMLElement | undefined;

  // ------------------------------------------------------------------
  // Reading anchor (sub-row attribution for the straddling row)
  // ------------------------------------------------------------------
  // Rationale lives in utils/virtual/readingAnchor.ts. The anchor is
  // sampled whenever the CURRENT layout is the one the next measurement
  // should be judged against — after a scroll, and after each measurement
  // pass has flushed and been compensated — so every batch is measured
  // against the state the previous batch left behind.
  let readingAnchor: ReadingAnchor | null = null;
  let anchorScrollTop = -1;
  // Set when the engine consumed a nonzero straddle shift this batch: the
  // sampled baseline was spent and MUST be re-sampled even when the batch
  // nets to zero compensation (a shift exactly cancelled by growth above
  // would otherwise leave a stale baseline that double-counts next pass).
  let straddleShiftConsumed = false;
  interface HeadSpliceAnchor {
    rowEl: HTMLElement;
    /** Row top relative to the viewport top, in content px:
     *  engine offset + header − scrollTop at sample time. Differences of
     *  two samples equal client-rect deltas (rows are absolutely
     *  positioned from engine offsets), without the forced-layout read. */
    relativeTop: number;
  }
  let latestViewportAnchor: HeadSpliceAnchor | null = null;
  let headSpliceAnchor: HeadSpliceAnchor | null = null;

  function rowFor(element: Element): { el: HTMLElement; index: number } | undefined {
    for (let node: Element | null = element; node; node = node.parentElement) {
      const index = rowIndexes.get(node);
      if (index !== undefined) return { el: node as HTMLElement, index };
      if (node === observedScroller) return undefined;
    }
    return undefined;
  }

  function readingAnchorWanted(offset?: number): boolean {
    return trackReadingAnchor?.(offset) ?? true;
  }

  // Pure engine geometry check: a row can only straddle the viewport top if
  // it is measured, non-exact, and strictly crosses `engineOffset`. Exact-height
  // rows (non-wrapped diff blocks & file headers) never resize via RO, and
  // unmeasured rows render `visibility: hidden`, so neither can yield a usable
  // sub-row reading anchor.
  function canStraddleViewportTop(offset: number): boolean {
    const count = engine.getItemCount();
    if (count <= 0) return false;
    const engineOffset = engineOffsetFor(offset);
    const idx = engine.findItemIndex(engineOffset);
    if (idx < 0 || idx >= count) return false;
    if (estimate?.isExact?.(idx)) return false;
    if (!engine.isMeasuredAt(idx)) return false;
    const top = engine.getItemOffset(idx);
    const size = engine.sizeAt(idx);
    return top < engineOffset && top + size > engineOffset;
  }

  function refreshReadingAnchor(offset: number, forceSample: boolean): void {
    const scroller = observedScroller;
    if (!scroller) {
      readingAnchor = null;
      anchorScrollTop = -1;
      latestViewportAnchor = null;
      return;
    }
    if (!readingAnchorWanted(offset) || !canStraddleViewportTop(offset)) {
      readingAnchor = null;
    } else if (
      forceSample ||
      offset !== anchorScrollTop ||
      !readingAnchor ||
      !readingAnchor.anchorEl.isConnected ||
      !readingAnchor.rowEl.isConnected
    ) {
      readingAnchor = sampleReadingAnchor({ scroller, rowFor });
    }
    anchorScrollTop = offset;
    // A retained-row anchor is only needed near the head, where a prepend
    // can occur, or while a measurement cascade is already being held.
    // Skip the bookkeeping on the bottom-follow streaming hot path.
    if (!headSpliceAnchor && engine.getWindow()[0] !== 0) {
      latestViewportAnchor = null;
      return;
    }
    latestViewportAnchor = headAnchorAt(offset);
  }

  // The mounted row spanning the viewport top, located by engine
  // arithmetic. Unmeasured rows answer null — they render
  // visibility:hidden, so the old hit test also resolved no row there.
  function headAnchorAt(offset: number): HeadSpliceAnchor | null {
    if (engine.getItemCount() === 0) return null;
    const index = engine.findItemIndex(engineOffsetFor(offset));
    if (!engine.isMeasuredAt(index)) return null;
    const rowEl = rowElementByIndex.get(index);
    if (!rowEl || rowIndexes.get(rowEl) !== index || !rowEl.isConnected) return null;
    return {
      rowEl,
      relativeTop: engine.getItemOffset(index) + renderHeaderSize - offset,
    };
  }

  function syncEngineToLiveScrollTop(): void {
    const top = observedScroller?.scrollTop;
    if (top === undefined) return;
    actualScrollOffset = top;
    // Geometry updates select a window at their requested compensation.
    // The controller can redirect that request to an already-pinned bottom,
    // producing no scroll event. Reconcile the window with the readback now
    // or it can keep mounting only rows outside the actual viewport.
    applyUpdate(engine.reconcileScrollOffset(engineOffsetFor(top)));
  }

  // A head page can place the old reading row below one newly inserted,
  // still-unmeasured row. The normal straddling-row rule intentionally
  // leaves that row's below-viewport-top correction visible. During a head
  // splice that would move the retained reading row instead. Hold the live
  // retained DOM row across the inserted window's measurement cascade.
  // Scroll input and authored takeovers refresh `latestViewportAnchor`, so
  // this never restores a position captured before the viewport last moved.
  function armHeadSpliceAnchor(): void {
    const anchor = latestViewportAnchor;
    headSpliceAnchor = anchor?.rowEl.isConnected ? { ...anchor } : null;
  }

  // Returns whether a correction was issued (the caller must then treat
  // the reading-anchor baseline as spent). Delta comes from engine
  // offsets: the retained row's (offset − scrollTop) now versus at sample
  // time. Rows are absolutely positioned from those same offsets, so this
  // equals the old client-rect delta without the forced-layout read — and
  // it deliberately excludes scroll motion actualScrollOffset has not
  // seen yet. Every move it could otherwise misread as content shift ends
  // the hold first: scroll input in handleScroll, authored writes in
  // noteScrollTopWritten.
  function correctHeadSpliceAnchor(): boolean {
    const anchor = headSpliceAnchor;
    if (!anchor) return false;
    const index = anchor.rowEl.isConnected ? rowIndexes.get(anchor.rowEl) : undefined;
    if (index === undefined) {
      headSpliceAnchor = null;
      return false;
    }
    const currentTop = actualScrollOffset;
    const relativeNow = engine.getItemOffset(index) + renderHeaderSize - currentTop;
    const delta = relativeNow - anchor.relativeTop;
    let corrected = false;
    if (Math.abs(delta) > 0.01 && onCompensation) {
      deliverCompensation({
        kind: 'head-splice',
        delta,
        target: Math.max(0, currentTop + delta),
      });
      syncEngineToLiveScrollTop();
      noteCompensationForIndexScroll(delta);
      corrected = true;
    }
    if (windowFullyMeasured()) headSpliceAnchor = null;
    return corrected;
  }

  // Passed to the engine, which calls it ONLY for the row spanning the
  // viewport top and only when that row's size changed. Identity is
  // checked against the live element→index map rather than the index
  // captured at sample time, so a head splice between sample and
  // measurement can't misattribute the shift to a different row.
  //
  // The gate is re-read HERE, not merely at sample time: bottom-follow
  // intent can be regained without a scroll event or a measurement pass
  // (markAtBottom, forceStick, the resolver's own setIsAtBottom), which
  // would otherwise leave a live anchor armed from before the flip and
  // land a sub-row correction on top of the pin write. Checking at use
  // makes the sample-time check a pure optimization.
  function measureStraddleShift(index: number): number {
    const anchor = readingAnchor;
    if (!anchor || !readingAnchorWanted()) return 0;
    if (rowIndexes.get(anchor.rowEl) !== index) return 0;
    const shift = measureReadingAnchorShift(anchor) ?? 0;
    if (shift !== 0) straddleShiftConsumed = true;
    return shift;
  }

  function deferNewRowObservationUntilNextFrame(): void {
    // A measurement correction can expand the virtual window. Svelte mounts
    // those new overscan rows in the microtask after this callback. Calling
    // observe() on same-depth rows before the browser closes the current
    // delivery makes their mandatory first notifications ineligible for this
    // cycle, which Chromium reports as a ResizeObserver loop. They are beyond
    // the already-painted window, so register them at the start of the next
    // frame instead. Existing visible rows stay observed continuously.
    deferNewRowObservations = true;
    deferredRowObservationFrame ??= requestAnimationFrame(() => {
      deferredRowObservationFrame = undefined;
      deferNewRowObservations = false;
      const observer = ensureResizeObserver();
      for (const element of deferredRowObservations) {
        if (element.isConnected && rowIndexes.has(element)) observer.observe(element);
      }
      deferredRowObservations.clear();
    });
  }

  function handleResizeEntries(entries: ResizeObserverEntry[]): void {
    const [windowStartBefore, windowEndBefore] = engine.getWindow();
    let viewportHeight: number | undefined;
    const resizes: [number, number][] = [];
    for (const entry of entries) {
      const target = entry.target as HTMLElement;
      if (target === intrinsicViewportLimitEl) {
        const limit = entry.contentRect.height;
        if (!(limit > 0) || !Number.isFinite(limit)) {
          // display:none collapses the fixed-height probe to a zero RO entry.
          // Keep the last valid limit until the pane is shown again. A visible
          // zero-height probe still has a client rect and remains a hard
          // configuration error.
          if (limit === 0 && target.getClientRects().length === 0) continue;
          throw new Error(
            'TimelineVirtualizer intrinsic viewport max-height resolved to a non-positive size',
          );
        }
        if (limit !== intrinsicViewportLimitPx) {
          intrinsicViewportLimitPx = limit;
          contentGeometryTrigger++;
        }
        continue;
      }
      // ResizeObserver already gives us the box that triggered this delivery.
      // A display:none subtree reports 0x0; recording it would collapse every
      // row to zero. Do not re-query offsetParent here. That synchronous
      // visibility read forced layout once per visible row delivery while four
      // streaming panes were continuously measuring their tails.
      if (entry.contentRect.width === 0 && entry.contentRect.height === 0) continue;
      if (target === observedScroller) {
        viewportHeight = entry.contentRect.height;
        if (viewportHeight !== scrollerContentHeight) {
          scrollerContentHeight = viewportHeight;
          // A content-box viewport move can race a browser scroll clamp.
          // The bumped delivery below carries the new viewportHeight so
          // the controller refreshes cached scrollTop even when virtual
          // content height did not change.
          contentGeometryTrigger++;
        }
        // Sibling width observer: MessageTimeline's
        // observeScrollSurfaceContentWidth watches this same scroller for
        // the size-priors validity key. It must outlive the `{#key}`
        // remount that recreates this component (and report before this
        // component mounts), so the two observations stay separate. Both
        // are async RO content-box reads; neither may become a sync
        // layout read (width-oscillation incident 2026-06-26).
        const width = entry.contentRect.width;
        if (width !== scrollerContentWidth) {
          scrollerContentWidth = width;
          // Bump the post-flush effect: a width-only reflow produces no
          // engine update (rows re-wrap at unchanged heights → all
          // measurement entries filter out), yet the controller needs the
          // width sample to open its width-reflow settle window. The
          // first fire is also what starts geometry deliveries.
          contentGeometryTrigger++;
        }
        continue;
      }
      const index = rowIndexes.get(target);
      if (index !== undefined) {
        if (measurementBarrier.measured(target)) contentGeometryTrigger++;
        if (
          intrinsicViewportLimitCss !== undefined &&
          entry.contentRect.width !== scrollerContentWidth
        ) {
          // A virtual row is width:100% of the scroller content box, so its
          // RO entry is also the exact async width sample. Reusing it avoids
          // a width probe whose size would change when this content crosses
          // the native-scrollbar threshold.
          scrollerContentWidth = entry.contentRect.width;
          contentGeometryTrigger++;
        }
        // Content-box height: trailing row margins stay contained by the
        // [data-row-geometry-content] flow-root contract, so content-box
        // and visual extent agree (settle-flicker analysis).
        const height = entry.contentRect.height;
        if (!engine.isMeasuredAt(index)) {
          // First measurement of this row: how far it landed from its
          // estimate is the warm gate's settle evidence (~0 on a
          // priors-hit revisit, large during a cold estimate cascade).
          // No trigger bump needed — a first measurement always records
          // in the engine (UNMEASURED → size), so the applyMeasurements
          // below bumps geometryVersion in this same flush.
          const correction = Math.abs(height - engine.sizeAt(index));
          if (correction > maxFirstMeasureCorrectionPx) {
            maxFirstMeasureCorrectionPx = correction;
          }
        }
        resizes.push([index, height]);
      }
    }
    if (viewportHeight !== undefined) applyUpdate(engine.applyViewportResize(viewportHeight));
    if (resizes.length) {
      syncLiveScrollBeforeMutation(true);
      applyUpdate(engine.applyMeasurements(resizes, measureStraddleShift));
    }
    if (intrinsicViewportLimitCss !== undefined) applyIntrinsicViewportSize();
    const [windowStartAfter, windowEndAfter] = engine.getWindow();
    if (
      windowStartAfter !== windowStartBefore ||
      windowEndAfter !== windowEndBefore
    ) {
      // Only a range change can mount a row during the flush this callback
      // scheduled. Steady streaming remeasures keep observing their existing
      // rows without paying a second rAF callback on every reveal beat.
      deferNewRowObservationUntilNextFrame();
    }
  }

  function applyIntrinsicViewportSize(): void {
    const limit = intrinsicViewportLimitPx;
    if (limit === undefined) return;
    const viewport = Math.min(engine.getTotalSize() + renderHeaderSize, limit);
    if (viewport !== scrollerContentHeight) {
      scrollerContentHeight = viewport;
      contentGeometryTrigger++;
    }
    applyUpdate(engine.applyViewportResize(viewport));
  }

  function ensureResizeObserver(): ResizeObserver {
    return (resizeObserver ??= new ResizeObserver(handleResizeEntries));
  }

  const measurementBarrier = createMeasurementBarrier<HTMLElement>();

  /** Request fresh row measurements, including unchanged retained rows. */
  export function measureMountedRows(signal: AbortSignal): Promise<void> {
    if (signal.aborted || engine.getItemCount() === 0) return Promise.resolve();
    const rows = [...rowElementByIndex.values()];
    const measured = measurementBarrier.request(rows, signal);
    const observer = ensureResizeObserver();
    for (const row of rows) {
      observer.unobserve(row);
      deferredRowObservations.add(row);
    }
    // A request may follow a geometry commit inside an RO delivery. Observe
    // in the next rendering update, just like newly mounted window rows.
    deferNewRowObservationUntilNextFrame();
    contentGeometryTrigger++;
    return measured;
  }

  // Registration is split from index bookkeeping so a head splice (which
  // re-indexes every mounted row) updates the WeakMap without an
  // unobserve/observe round trip per row — each observe() schedules a
  // fresh RO delivery, so re-registering would cost a spurious
  // O(window) delivery burst on every load-older prepend. Both are
  // stable references by design (see VirtualRow's Props doc).
  function registerRow(element: HTMLElement): () => void {
    measurementBarrier.added(element);
    if (deferNewRowObservations) {
      deferredRowObservations.add(element);
    } else {
      ensureResizeObserver().observe(element);
    }
    return () => {
      const index = rowIndexes.get(element);
      if (index !== undefined && rowElementByIndex.get(index) === element) {
        rowElementByIndex.delete(index);
      }
      rowIndexes.delete(element);
      if (measurementBarrier.removed(element)) contentGeometryTrigger++;
      deferredRowObservations.delete(element);
      resizeObserver?.unobserve(element);
    };
  }

  function setRowIndex(element: HTMLElement, index: number): void {
    const previousIndex = rowIndexes.get(element);
    if (
      previousIndex !== undefined &&
      previousIndex !== index &&
      rowElementByIndex.get(previousIndex) === element
    ) {
      rowElementByIndex.delete(previousIndex);
    }
    rowIndexes.set(element, index);
    rowElementByIndex.set(index, element);
  }

  // ------------------------------------------------------------------
  // Scroll input + scrollend synthesis
  // ------------------------------------------------------------------
  let scrollEndTimer: ReturnType<typeof setTimeout> | undefined;
  let wheeling = false;
  let touching = false;
  let lastScrollTime = 0;

  // Deadline pattern, not clear+set per event: scroll events arrive once
  // per frame per pane while the spring glides (165/s on a 165Hz panel),
  // and re-arming the timeout on each one churned Blink's timer heap with
  // a clearTimeout+setTimeout pair per event (135 installs + 107 removes
  // per second in a 3-pane storm trace, 2026-08-26). One standing timer
  // checks how long ago the last scroll event landed and re-arms only for
  // the remainder, so a glide costs one timer per debounce window while
  // onscrollend still fires the same ~150ms after the last event.
  function armScrollEnd(): void {
    scrollEndTimer ??= setTimeout(fireScrollEnd, SCROLL_END_DEBOUNCE_MS);
  }

  function fireScrollEnd(): void {
    const remaining = SCROLL_END_DEBOUNCE_MS - (performance.now() - lastScrollTime);
    if (remaining > 0) {
      scrollEndTimer = setTimeout(fireScrollEnd, remaining);
      return;
    }
    if (wheeling || touching) {
      wheeling = false;
      scrollEndTimer = setTimeout(fireScrollEnd, SCROLL_END_DEBOUNCE_MS);
      return;
    }
    scrollEndTimer = undefined;
    onscrollend?.();
  }

  // Capture-phase listener performs pure reads only (reading-anchor sample
  // and scrollTop observation) so neither `intent.ts` (capture) nor this
  // sample ever sees DOM writes flushed in the inter-listener microtask
  // checkpoint by OverlayScrollbar or the virtualizer's bubble-phase update.
  function handleScrollCapture(event: Event): void {
    const scroller = observedScroller;
    if (!scroller) return;
    if (event.target !== scroller) {
      const anchor = readingAnchor;
      if (anchor && event.target instanceof Node && anchor.anchorEl && event.target.contains(anchor.anchorEl)) {
        readingAnchor = null;
      }
      return;
    }
    let offset = observedScrollTopFromEvent(event);
    if (offset === undefined) {
      offset = scroller.scrollTop;
      recordScrollEventObservation(event, offset);
    }
    // The viewport top now sits over different content. Re-sample unless
    // the position is unchanged (the controller's own compensation write
    // already re-sampled from the post-flush effect, and its scroll event
    // arrives afterwards with nothing left to move).
    if (offset !== anchorScrollTop) refreshReadingAnchor(offset, true);
  }

  // Bubble-phase listener applies the virtualizer range update after both
  // capture-phase readers (`intent.ts` and `handleScrollCapture`) have
  // finished reading clean layout.
  function handleScroll(event: Event): void {
    const scroller = observedScroller;
    if (!scroller || event.target !== scroller) return;
    lastScrollTime = performance.now();
    const offset = observedScrollTopFromEvent(event) ?? scroller.scrollTop;
    if (headSpliceAnchor && Math.abs(offset - actualScrollOffset) > 0.01) {
      headSpliceAnchor = null;
    }
    actualScrollOffset = offset;
    applyUpdate(engine.applyScroll(engineOffsetFor(offset)));
    onscroll?.(offset);
    armScrollEnd();
  }

  function handleWheel(event: WheelEvent): void {
    // ctrlKey wheel is pinch-to-zoom, not scrolling.
    if (wheeling || event.ctrlKey || !event.deltaY) return;
    const sinceLastScroll = performance.now() - lastScrollTime;
    if (
      sinceLastScroll > WHEEL_CONTINUATION_MIN_MS &&
      sinceLastScroll < WHEEL_CONTINUATION_MAX_MS
    ) {
      wheeling = true;
    }
  }

  function handleTouchStart(): void {
    touching = true;
  }

  // Also handles touchcancel: a system gesture / context menu can end a
  // touch without ever firing touchend, and a stuck `touching` flag would
  // re-arm the scrollend timer forever and never deliver onscrollend.
  function handleTouchEnd(): void {
    touching = false;
  }

  $effect(() => {
    const scroller = scrollRef;
    const intrinsicLimit = intrinsicViewportLimitEl;
    const attachedIntrinsicLimitCss = intrinsicViewportLimitCss;
    if (!scroller) return;
    const priorInlineMaxHeight = scroller.style.maxHeight;
    if (attachedIntrinsicLimitCss === undefined) {
      ensureResizeObserver().observe(scroller);
    } else {
      if (!intrinsicLimit) return;
      scroller.style.maxHeight = attachedIntrinsicLimitCss;
      ensureResizeObserver().observe(intrinsicLimit);
    }
    observedScroller = scroller;
    scroller.addEventListener('scroll', handleScrollCapture, { capture: true, passive: true });
    scroller.addEventListener('scroll', handleScroll, { passive: true });
    scroller.addEventListener('wheel', handleWheel, { passive: true });
    scroller.addEventListener('touchstart', handleTouchStart, { passive: true });
    scroller.addEventListener('touchend', handleTouchEnd, { passive: true });
    scroller.addEventListener('touchcancel', handleTouchEnd, { passive: true });
    return () => {
      scroller.removeEventListener('scroll', handleScrollCapture, { capture: true });
      scroller.removeEventListener('scroll', handleScroll);
      scroller.removeEventListener('wheel', handleWheel);
      scroller.removeEventListener('touchstart', handleTouchStart);
      scroller.removeEventListener('touchend', handleTouchEnd);
      scroller.removeEventListener('touchcancel', handleTouchEnd);
      if (attachedIntrinsicLimitCss === undefined) {
        resizeObserver?.unobserve(scroller);
      } else {
        if (intrinsicLimit) resizeObserver?.unobserve(intrinsicLimit);
        scroller.style.maxHeight = priorInlineMaxHeight;
      }
      observedScroller = undefined;
      clearTimeout(scrollEndTimer);
      scrollEndTimer = undefined;
    };
  });

  onDestroy(() => {
    measurementBarrier.cancel();
    clearIndexScroll();
    clearTimeout(scrollEndTimer);
    scrollEndTimer = undefined;
    if (deferredRowObservationFrame !== undefined) {
      cancelAnimationFrame(deferredRowObservationFrame);
      deferredRowObservationFrame = undefined;
    }
    deferredRowObservations.clear();
    rowElementByIndex.clear();
    resizeObserver?.disconnect();
    resizeObserver = undefined;
  });

  // ------------------------------------------------------------------
  // Imperative scrolls (handle)
  // ------------------------------------------------------------------
  interface PendingIndexScroll {
    /** The destination ROW, by key. A navigation outlives its first write
     * by settle windows of real time, and the data can change under it
     * meanwhile: the viewport fill's load-older prepends a page, a
     * subtree hydrates, a run folds. Its index is re-resolved from the
     * key on every pass, so a head splice moves the navigation with its
     * row instead of redirecting it to whichever row now sits at the old
     * index (the rail's "latest" jump landing a page early,
     * bug-report-20260918T143935Z). */
    key: unknown;
    /** The key's index as of the last pass; a cache, never the truth. */
    index: number;
    align: ScrollToIndexAlign;
    extraOffset: number;
    lastTarget: number;
    /** Where the last pass's write left the viewport, read back from the
     * scroller, shifted by every compensation delivered since. NaN until
     * the first pass writes. */
    expectedPosition: number;
    /** Whether the last write landed on its target. False when the
     * browser clamped it because the DOM had not caught up with the
     * engine's rows yet. */
    reached: boolean;
    /** The destination row's size at the first pass that wrote against a
     * MEASURED destination; NaN until such a pass. Align-end only: it is
     * the baseline that lets convergence exclude the destination's own
     * GROWTH from later targets — see convergeIndexScroll. */
    destinationSizeBaseline: number;
    /** The height from the destination's top to the end of the rows, at
     * the first pass that found the target clamped by that end with every
     * row in between measured; NaN until such a pass. The baseline that
     * lets convergence keep later growth there out of the clamp. See
     * convergeIndexScroll. */
    tailExtentBaseline: number;
    passesLeft: number;
    settleTimer: ReturnType<typeof setTimeout> | undefined;
    settleFrame: number | undefined;
  }
  let pendingIndexScroll: PendingIndexScroll | undefined;

  function cancelIndexScrollSettle(pending: PendingIndexScroll): void {
    if (pending.settleTimer !== undefined) clearTimeout(pending.settleTimer);
    if (pending.settleFrame !== undefined) cancelAnimationFrame(pending.settleFrame);
    pending.settleTimer = undefined;
    pending.settleFrame = undefined;
  }

  function clearIndexScroll(): void {
    if (pendingIndexScroll) cancelIndexScrollSettle(pendingIndexScroll);
    pendingIndexScroll = undefined;
  }

  // The settle window: the floor of real time, then rendered frames. A
  // hidden document renders no frames, so its navigation stays pending until
  // the document is shown; the takeover guard and the pass budget, not this
  // window, keep a pending navigation from fighting other motion.
  function armIndexScrollSettle(pending: PendingIndexScroll): void {
    cancelIndexScrollSettle(pending);
    pending.settleTimer = setTimeout(() => {
      pending.settleTimer = undefined;
      if (pendingIndexScroll !== pending) return;
      let frames = 0;
      const frame = () => {
        if (pendingIndexScroll !== pending) {
          pending.settleFrame = undefined;
          return;
        }
        frames++;
        if (frames < INDEX_SCROLL_SETTLE_FRAMES) {
          pending.settleFrame = requestAnimationFrame(frame);
          return;
        }
        pending.settleFrame = undefined;
        clearIndexScroll();
      };
      pending.settleFrame = requestAnimationFrame(frame);
    }, INDEX_SCROLL_SETTLE_MS);
  }

  function noteCompensationForIndexScroll(delta: number): void {
    const pending = pendingIndexScroll;
    if (pending && Number.isFinite(pending.expectedPosition)) {
      pending.expectedPosition += delta;
    }
  }

  // Destination rows may be unmeasured; each measurement batch can move
  // the target. Re-write until the target is stable, a settle window
  // passes without movement, or the pass budget runs out.
  //
  // A pass may only continue a journey nobody else has redirected. The
  // pending scroll survives across real time (settle windows, up to 8
  // passes), and an engine update inside that window used to re-fire the
  // stale absolute target over whatever motion had taken over — a spring
  // glide yanked back mid-animation by a late row re-measure was the
  // visible form (auto-collapse release restores armed exactly that).
  // So each pass first checks the live position against where its own
  // last write left it — adjusted for compensations the effect above
  // delivered, which move the position on the navigation's behalf. Moved
  // beyond tolerance means a reader gesture or the controller's follow
  // owns the viewport now: the navigation is stale and dies, it never
  // fights.
  function convergeIndexScroll(): void {
    const pending = pendingIndexScroll;
    if (!pending) return;
    // The row, wherever the current data put it. Gone means the data
    // dropped it (a prune, a window replaced under a stale navigation):
    // nothing to land on, and no row that happens to share its old index
    // is a substitute.
    const index = prevKeys.indexOf(pending.key);
    if (index < 0) {
      clearIndexScroll();
      return;
    }
    pending.index = index;
    const clampedTarget =
      engine.targetOffsetFor(pending.index, pending.align, pending.extraOffset) + renderHeaderSize;
    let target = clampedTarget;
    // An align-end target decomposes as offset(index) + size(index) −
    // viewport, so it moves for two reasons with different owners. Rows
    // ABOVE moving (ΔOffset — a fold's RO landing, an estimate
    // correcting) is exactly what the passes exist to hold the anchor
    // across. The destination's OWN size growing past what the first
    // measured write saw (ΔSize > 0 — a streaming tail regrowing under a
    // bottom restore) is live content, and chasing it re-fired the stale
    // navigation as tagged instant writes: the stutter-then-snap when
    // prose resumed inside the settle window of an auto-collapse restore
    // (bug-report-20260731T211929Z). Excluding the growth makes a
    // growth-only pass compute the target it already wrote — the early
    // return below keeps the navigation quiet while the controller's
    // spring glides the growth — without giving up the ΔOffset holds. A
    // destination SHRINK is deliberately not excluded: it is either the
    // measurement correction the passes exist for or the destination
    // itself folding, and both must converge. Estimate-to-measured hops
    // stay live too — the baseline only exists once a write was computed
    // from a measured destination.
    if (pending.align === 'end' && Number.isFinite(pending.destinationSizeBaseline)) {
      const growth = engine.sizeAt(pending.index) - pending.destinationSizeBaseline;
      if (growth > 0) target -= growth;
    }
    // The end of the rows clamps a target that lies past it, so that
    // target also moves when the rows from the destination on grow. While
    // one of them is an estimate, that is the correction the passes exist
    // for. Once all are measured it is live content (a log's next line, a
    // row appended), no more the navigation's to follow than the align-end
    // growth above: a view that had landed at the end moved with it.
    // Growth past the first fully measured extent stays out of the clamp.
    const total = engine.getTotalSize();
    const viewport = engine.getViewportSize();
    const tailExtent = total - engine.getItemOffset(pending.index);
    if (Number.isFinite(pending.tailExtentBaseline)) {
      // Whatever the growth: enough of it brings the target into reach.
      const growth = tailExtent - pending.tailExtentBaseline;
      if (growth > 0) {
        target = Math.min(target, Math.max(0, total - viewport - growth) + renderHeaderSize);
      }
    } else if (
      clampedTarget >= Math.max(0, total - viewport) + renderHeaderSize &&
      measuredFrom(pending.index)
    ) {
      pending.tailExtentBaseline = tailExtent;
    }
    // An unchanged target needs no write once the last one landed. Check
    // before reading scroller layout so no-op convergence passes skip forced
    // scrollHeight/clientHeight/scrollTop reads on dirty frames. One the
    // browser clamped short is written again: a navigation issued in the
    // same flush as a data change writes before the DOM holds the new rows,
    // and the pass after that flush is the one that can reach the target.
    if (target === pending.lastTarget && pending.reached) return;
    const scroller = observedScroller;
    if (scroller && Number.isFinite(pending.expectedPosition)) {
      // Where should the viewport be if nobody but this navigation (and
      // the compensations delivered on its behalf) has moved it? The
      // expectation, re-clamped against the CURRENT layout: when the
      // content under the navigation shrinks (a run collapsing in view),
      // the browser clamps scrollTop with no write from anyone — that is
      // the navigation's own ground shifting, not a takeover, and the
      // restore pass that follows is exactly the one that puts the
      // anchored row back. The browser's range, not the engine's: the
      // scroller can hold content after the rows (chat's "Load newer
      // messages" footer), and the browser clamps against all of it.
      const expected = Math.max(0, Math.min(
        pending.expectedPosition,
        scroller.scrollHeight - scroller.clientHeight,
      ));
      // Live DOM reads, not engine.getScrollOffset(): the engine's offset
      // lags its own write until the scroll event lands, and a stale
      // offset here would read the navigation's own write as a takeover.
      // Cold path — only runs while a navigation actually needs to write.
      if (Math.abs(scroller.scrollTop - expected) > SCROLL_TAKEOVER_TOLERANCE_PX) {
        clearIndexScroll();
        return;
      }
    }
    if (pending.passesLeft <= 0) {
      clearIndexScroll();
      return;
    }
    pending.passesLeft--;
    pending.lastTarget = target;
    armIndexScrollSettle(pending);
    applyScrollTarget(target);
    if (
      pending.align === 'end' &&
      !Number.isFinite(pending.destinationSizeBaseline) &&
      engine.isMeasuredAt(pending.index)
    ) {
      pending.destinationSizeBaseline = engine.sizeAt(pending.index);
    }
    // Where the write actually left the viewport. The browser clamps it to
    // the layout it has, which can differ from the engine's: content after
    // the rows, or rows the DOM does not hold yet. Setting scrollTop already
    // laid out the scroller to clamp the write, so this read forces none.
    const landed = scroller
      ? scroller.scrollTop
      : Math.min(
          Math.max(0, target),
          Math.max(0, engine.getTotalSize() + renderHeaderSize - engine.getViewportSize()),
        );
    pending.expectedPosition = landed;
    // A consumer that does not forward its readback leaves this write
    // invisible until its scroll event, and a hold correction in the same
    // flush would compute from the old offset and undo the navigation.
    if (scroller) noteScrollTopWritten(landed);
    pending.reached = Math.abs(landed - Math.max(0, target)) <= SCROLL_TAKEOVER_TOLERANCE_PX;
  }

  function measuredFrom(index: number): boolean {
    for (let at = index; at < prevKeys.length; at++) {
      if (!engine.isMeasuredAt(at)) return false;
    }
    return true;
  }

  export function scrollToIndex(
    index: number,
    opts: { align?: ScrollToIndexAlign; offset?: number } = {},
  ): void {
    clearIndexScroll();
    reconcile();
    // Same clamp as the engine's target math: a navigation past either
    // end lands on the end row. No rows means nothing to navigate to.
    if (prevKeys.length === 0) return;
    const clamped = Math.min(Math.max(0, index), prevKeys.length - 1);
    pendingIndexScroll = {
      key: prevKeys[clamped],
      index: clamped,
      align: opts.align ?? 'start',
      extraOffset: opts.offset ?? 0,
      lastTarget: Number.NaN,
      expectedPosition: Number.NaN,
      reached: false,
      destinationSizeBaseline: Number.NaN,
      tailExtentBaseline: Number.NaN,
      passesLeft: INDEX_SCROLL_MAX_PASSES,
      settleTimer: undefined,
      settleFrame: undefined,
    };
    convergeIndexScroll();
  }

  // Explicit geometry recheck after a host-layout move (pane reorder /
  // drawer resize can reparent the scroller between RO deliveries).
  // Cold-path DOM reads by design — replaces the scrollTo(getScrollOffset())
  // self-rewrite hack.
  export function revalidate(): void {
    const scroller = scrollRef;
    if (!scroller) return;
    // Content-box height, matching the RO path's contentRect unit.
    // clientHeight is the PADDING box, and chat's scroller carries
    // composer-clearance padding-bottom — feeding it here would inflate
    // the engine's viewport by the padding and land align-end targets
    // (scroll-to-bottom after a pane reorder) short by that amount.
    const style = getComputedStyle(scroller);
    // `|| 0` guards happy-dom's empty computed strings (NaN paddings
    // would poison the engine's viewport).
    const paddingTop = Number.parseFloat(style.paddingTop) || 0;
    const paddingBottom = Number.parseFloat(style.paddingBottom) || 0;
    applyUpdate(engine.applyViewportResize(scroller.clientHeight - paddingTop - paddingBottom));
    actualScrollOffset = scroller.scrollTop;
    applyUpdate(engine.applyScroll(engineOffsetFor(scroller.scrollTop)));
  }

  /**
   * Content-geometry subscription (see TimelineVirtualizerHandle). The
   * subscriber is handed the CURRENT sample synchronously when this
   * instance has one to give — that replay is the whole point: a
   * consumer must be able to wire itself up AFTER its own machinery is
   * ready (the scroll controller's `attach`) without losing the sample
   * this source already published and deduped away.
   *
   * `untrack` because the build reads component state ($derived header
   * size, engine geometry) and a subscribing `$effect` must not become
   * a reader of it — it would re-subscribe on every geometry change.
   */
  export function subscribeContentGeometry(
    onSample: (sample: ContentGeometrySample) => void,
  ): () => void {
    geometrySubscribers.add(onSample);
    const sample = untrack(buildContentGeometrySample);
    if (sample) {
      lastGeometrySample = sample;
      onSample(sample);
    }
    return () => {
      geometrySubscribers.delete(onSample);
    };
  }

  // ------------------------------------------------------------------
  // Read-only handle (see TimelineVirtualizerHandle in utils/virtual/types)
  // ------------------------------------------------------------------
  export function getScrollOffset(): number {
    return actualScrollOffset;
  }
  // An authored write that moves the viewport, other than onto the
  // compensation being delivered, is the scroll owner taking it over: a
  // bottom pin, a restore, a navigation, a redirected compensation. State
  // that describes the position before it would pull the viewport back:
  // the head-splice hold ends, and a compensation queued for the next
  // flush is dropped. Only a write between a data change and its render
  // meets a queued compensation, and every such writer places the viewport
  // against the applied change: a handle call applies a pending change
  // first, and writers that read the DOM run after an await, behind the
  // render. A tracked retained-row sample moves to the written position
  // for a splice that arrives before the scroll event. Outside delivery
  // any motion counts, as in handleScroll: a spring's small frames would
  // otherwise add up under a tolerance.
  export function noteScrollTopWritten(top: number): void {
    const takeover = deliveringCompensationTarget === null
      ? Math.abs(top - actualScrollOffset) > 0.01
      : Math.abs(top - deliveringCompensationTarget) > SCROLL_TAKEOVER_TOLERANCE_PX;
    actualScrollOffset = top;
    engine.noteScrollOffset(engineOffsetFor(top));
    if (!takeover) return;
    headSpliceAnchor = null;
    pendingCompensation = null;
    if (!latestViewportAnchor) return;
    // Sampled before its render, a changed row index would pair one row's
    // element with another's offset; the post-flush refresh samples the
    // written position then.
    latestViewportAnchor = latestReconciledData === deliveredDataSnapshot ? headAnchorAt(top) : null;
  }
  export function getViewportSize(): number {
    return engine.getViewportSize();
  }
  export function getScrollSize(): number {
    reconcile();
    return Math.max(engine.getTotalSize() + renderHeaderSize, engine.getViewportSize());
  }
  export function getTotalSize(): number {
    reconcile();
    return engine.getTotalSize() + renderHeaderSize;
  }
  export function findItemIndex(offset: number): number {
    reconcile();
    return engine.findItemIndex(engineOffsetFor(offset));
  }
  export function getItemOffset(index: number): number {
    reconcile();
    return engine.getItemOffset(index) + renderHeaderSize;
  }
  export function sizeAt(index: number): number {
    reconcile();
    return engine.sizeAt(index);
  }
  export function isMeasuredAt(index: number): boolean {
    reconcile();
    return engine.isMeasuredAt(index);
  }

  // Keyed reads of the rows the engine holds. They never reconcile, so code
  // that computes `data` can call them without reading its own result.
  export function measuredSizes(): Map<unknown, number> {
    const sizes = engine.takeSnapshot();
    const measured = new Map<unknown, number>();
    for (let index = 0; index < sizes.length; index++) {
      if (sizes[index] !== UNMEASURED) measured.set(prevKeys[index], sizes[index]);
    }
    return measured;
  }
  export function keyAt(offset: number): unknown {
    if (engine.getItemCount() === 0) return undefined;
    return prevKeys[engine.findItemIndex(engineOffsetFor(offset))];
  }
</script>

<!-- Container style contract (ported from virtua, each line a shipped
     upstream fix): `contain: size style` decouples container layout from
     row churn; `overflow-anchor: none` opts out of native scroll anchoring
     (it fights the controller's anchoring); `flex: none` because flex
     sizing breaks the explicit height. No pointer-events toggling — that
     upstream behavior is deliberately dropped (plan §2 DOM contracts). -->
<div
  style="contain: size style; overflow-anchor: none; flex: none; position: relative; width: 100%;"
  style:height="{renderTotalSize + renderHeaderSize}px"
>
  {#if intrinsicViewportLimitCss !== undefined}
    <!-- Fixed and zero-width so the probe resolves viewport/rem units but can
         neither participate in the virtual content height nor expand the
         scroller's overflow area. -->
    <div
      bind:this={intrinsicViewportLimitEl}
      data-virtual-intrinsic-viewport-limit
      aria-hidden="true"
      style="position: fixed; left: -10000px; top: 0px; width: 0px; visibility: hidden; pointer-events: none; contain: strict;"
      style:height={intrinsicViewportLimitCss}
    ></div>
  {/if}
  {#if renderHeader}
    <div
      data-virtual-header
      style="position: absolute; left: 0px; top: 0px; width: 100%;"
      style:height="{renderHeaderSize}px"
    >
      {@render renderHeader()}
    </div>
  {/if}
  <div
    bind:this={renderPlane}
    data-virtual-row-plane
    style="contain: style; position: absolute; left: 0px; width: 100%;"
    style:top="{plane.origin + renderHeaderSize}px"
    style:height="{plane.size}px"
  >
    {#each rows as row (row.key)}
      <VirtualRow
        item={row.item}
        index={row.index}
        offset={row.offset}
        measured={row.measured}
        observe={row.observe}
        register={registerRow}
        {setRowIndex}
        {children}
      />
    {/each}
  </div>
</div>
