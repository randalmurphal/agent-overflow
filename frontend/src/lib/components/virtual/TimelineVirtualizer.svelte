<script lang="ts" generics="T">
  import { createListPosition } from '../../utils/virtual/listPosition';
  import { createMeasurementBarrier } from '../../utils/virtual/measurementBarrier';
  import { createLifetime } from '../../utils/lifetime';
  import { onDestroy, untrack, type Snippet } from 'svelte';
  import { createEngine } from '../../utils/virtual/engine';
  import { classifyKeyedSequenceMutation } from '../../utils/virtual/keys';
  import {
    projectVirtualPlane,
    type GlobalPlaneRow,
    type VirtualPlaneState,
  } from '../../utils/virtual/plane';
  import { createRowEstimate } from '../../utils/virtual/priors';
  import { createReadingTracker } from '../../utils/virtual/readingAnchor';
  import type { ContentGeometryListener, VirtualizerScrollHost } from '../../utils/scroll/types';
  import type { ContentGeometrySample, RowEstimate, ScrollToIndexAlign } from '../../utils/virtual/types';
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
  // The host owns position writes. Its connection receives both the write
  // listener and a replayable geometry source for this list instance.
  // The spacer already gives the complete content height, even when the
  // render plane only contains a few mounted rows.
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
  interface Props {
    data: readonly T[];
    getKey: (item: T, index: number) => unknown;
    /** Exact-height content before the first data row. It stays outside
     * keyed row identity so a prepend cannot move the header to a new row
     * and silently change the retained row's geometry. */
    header?: Snippet;
    /** Rendered header height in CSS px. Required when `header` is set. */
    headerSize?: number;
    /** Exact-height content after the last data row (e.g. "Load newer" footer)
     * so total content height, cached bottom target, scrollbar, and paging all
     * share one authoritative geometry. */
    footer?: Snippet;
    /** Rendered footer height in CSS px. Required when `footer` is set. */
    footerSize?: number;
    /** External scroll container. The engine never owns or styles it. */
    scrollRef?: HTMLElement;
    /** Optional width source when the scroller box itself is wider than the visible viewport. */
    widthRef?: HTMLElement;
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
    /** One recorder per resize delivery, called with the items the rows rendered. */
    beginMeasurements?: () => (item: T, height: number) => void;
    /** The scroll owner: performs every write and, when controller-backed,
     * supplies ledger reads and the reading-anchor policy. See
     * `VirtualizerScrollHost`. */
    scrollHost: VirtualizerScrollHost;
    children: Snippet<[item: T, index: number]>;
  }

  let {
    data,
    getKey,
    header,
    headerSize,
    footer,
    footerSize,
    scrollRef,
    widthRef,
    intrinsicViewportMaxHeight,
    estimate,
    bufferSize = DEFAULT_BUFFER_PX,
    renderAll = false,
    renderPlane = $bindable(),
    onscroll,
    beginMeasurements,
    scrollHost,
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

  function validatedEdgeSize(
    name: 'header' | 'footer',
    snippet: Snippet | undefined,
    size: number | undefined,
  ): number {
    if (!snippet) {
      if (size !== undefined && size !== 0) {
        throw new Error(`TimelineVirtualizer ${name}Size requires a ${name} snippet`);
      }
      return 0;
    }
    if (size === undefined || !Number.isFinite(size) || size < 0) {
      throw new Error(`TimelineVirtualizer ${name}Size must be a finite non-negative number`);
    }
    return size;
  }

  const renderHeaderSize = $derived(validatedEdgeSize('header', header, headerSize));
  const renderFooterSize = $derived(validatedEdgeSize('footer', footer, footerSize));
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

  const position = createListPosition({
    engine,
    get host() { return scrollHost; },
    get scroller() { return observedScroller; },
    get header() { return renderHeaderSize; },
    get footer() { return renderFooterSize; },
    get keys() { return keyIndex.keys; },
    heldPosition,
    reconcile,
    invalidate() { geometryVersion++; },
    onPlacement: () => reading.clear(),
    onScroll: (offset) => onscroll?.(offset),
  });

  let deliveredGeometryVersion = -1;
  let deliveredContentGeometryTrigger = -1;
  let deliveredIndex: ReturnType<typeof keysFor> | undefined;
  // The footer sits below the engine's rows, so its size moves no row:
  // only the content geometry and reading anchor delivered below read it.
  let deliveredFooterSize = untrack(() => renderFooterSize);
  let appliedIntrinsicViewportLimitCss: string | undefined;

  // A header-only resize can leave the header itself anchored. When
  // rows move in the same flush, keep the retained row instead. Reconcile
  // before pricing the header so both offsets share one pre-layout mark.
  let priorHeaderSize = untrack(() => validatedEdgeSize('header', header, headerSize));
  $effect.pre(() => {
    const next = renderHeaderSize;
    const prior = priorHeaderSize;
    if (next === prior) return;
    priorHeaderSize = next;
    geometryVersion++;
    reconcile();
    position.syncBeforeMutation(false);
    position.headerChanged(prior);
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
    const currentIndex = reconciledIndex;
    const currentContentGeometryTrigger = contentGeometryTrigger;
    const currentFooterSize = renderFooterSize;
    const geometryChanged =
      currentGeometryVersion !== deliveredGeometryVersion || currentFooterSize !== deliveredFooterSize;
    const structuralChange = deliveredIndex !== undefined && currentIndex !== deliveredIndex;
    // Finishing an unchanged remeasurement needs this commit, but it
    // need not build a second sample or scan the window twice.
    const viewportChanged = currentContentGeometryTrigger !== deliveredContentGeometryTrigger &&
      (scrollerContentWidth !== lastGeometrySample?.width || scrollerContentHeight !== lastGeometrySample?.viewportHeight);
    deliveredGeometryVersion = currentGeometryVersion;
    deliveredFooterSize = currentFooterSize;
    deliveredIndex = currentIndex;
    deliveredContentGeometryTrigger = currentContentGeometryTrigger;
    // Write the spacer height and its margin together after the rows
    // move. A position write against the old extent would be clamped.
    // Keep both styles out of the template so neither resets the other.
    untrack(() => {
      if (container && (geometryChanged || structuralChange)) container.style.height = `${position.boxHeight()}px`;
      const shifted = position.commit(container);
      if (engine.getAnchorBoundary() !== null && windowFullyMeasured()) {
        engine.clearAnchorBoundary();
      }
      if (geometryChanged || structuralChange || viewportChanged || shifted) {
        maybeDeliverContentGeometry(shifted);
      }
      reportNonFiniteGeometry();
      if (measurementBarrier.ready && (engine.getItemCount() === 0 || windowFullyMeasured())) {
        measurementBarrier.commit();
      }
      if (geometryChanged || structuralChange) {
        refreshReadingAnchor(position.top, shifted || structuralChange);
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
  let onGeometry: ContentGeometryListener | undefined;

  function windowFullyMeasured(): boolean {
    const [start, end] = engine.getWindow();
    const lastIndex = Math.min(end, engine.getItemCount() - 1);
    const firstIndex = Math.max(0, start);
    // An empty window has measured nothing — never report settle
    // evidence for it (the empty-timeline paths use followReplacement /
    // skipWarmup instead of the warm gate).
    if (lastIndex < firstIndex) return false;
    for (let index = firstIndex; index <= lastIndex; index++) {
      if (!engine.isMeasuredAt(index)) return false;
    }
    return true;
  }

  // The wrap width, viewport and rows can arrive in different deliveries.
  function buildContentGeometrySample(): ContentGeometrySample | undefined {
    if (scrollerContentWidth === undefined || scrollerContentHeight === undefined) return undefined;
    return {
      height: position.contentHeight(),
      width: scrollerContentWidth,
      windowMeasured: windowFullyMeasured(),
      maxFirstMeasureCorrectionPx,
      viewportHeight: scrollerContentHeight,
    };
  }

  function maybeDeliverContentGeometry(shifted: boolean): void {
    // A static list without a scrollbar skips the measured-window scan.
    if (!onGeometry) return;
    const sample = buildContentGeometrySample();
    if (!sample) return;
    const prev = lastGeometrySample;
    if (
      prev &&
      prev.height === sample.height &&
      prev.width === sample.width &&
      prev.windowMeasured === sample.windowMeasured &&
      prev.maxFirstMeasureCorrectionPx === sample.maxFirstMeasureCorrectionPx &&
      prev.viewportHeight === sample.viewportHeight
    ) {
      // A live head cut can exactly offset tail growth. Follow still
      // needs the new position after the correction has landed.
      if (shifted && scrollHost.kind === 'controlled') onGeometry(prev, 'only');
      return;
    }
    lastGeometrySample = sample;
    onGeometry(sample, shifted ? 'also' : undefined);
  }

  interface RowLayout {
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
  let captureSurvivor = false;

  // The mounted window is contiguous. Only a row at the same absolute
  // index with the same key can keep its layout and item bindings.
  let mounted: { row: RowLayout; item: T }[] = [];

  const projection = $derived.by(() => {
    void geometryVersion;
    const currentKeys = reconciledIndex.keys;
    const windowRange = engine.getWindow();
    const [start, end] = windowRange;
    const firstIndex = Math.max(0, start);
    const lastIndex = Math.min(end, currentKeys.length - 1);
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
    const plane = projectVirtualPlane(globalRows, planeState, captureSurvivor, engine.getTotalSize());
    captureSurvivor = false;
    planeState = plane;
    // Reuse unchanged descriptors so scrolling one row into the window
    // leaves the surviving wrappers alone.
    const rows: RowLayout[] = [];
    const priorStart = mounted[0]?.row.index ?? 0;
    const isExact = engineEstimate.isExact;
    for (let i = 0; i < rowCount; i++) {
      const index = firstIndex + i;
      const key = currentKeys[index];
      const offset = plane.localOffsets.get(key) ?? 0;
      const measured = engine.isMeasuredAt(index);
      const observe = !(isExact?.(index) ?? false);
      const previous = mounted[index - priorStart]?.row;
      let row: RowLayout;
      if (
        previous &&
        previous.key === key &&
        previous.offset === offset &&
        previous.measured === measured &&
        previous.observe === observe
      ) {
        row = previous;
      } else {
        row = { key, index, offset, measured, observe };
      }
      rows.push(row);
    }
    return { rows, plane: plane.geometry, totalSize: engine.getTotalSize() };
  });

  // Text edits change only the affected row. Give each keyed block its
  // item as a value so cleanup reads what that row rendered. Reading data
  // there can replay a range plan against the previous list in Svelte.
  const rows = $derived.by(() => {
    const layout = projection.rows;
    const items = data;
    const priorStart = mounted[0]?.row.index ?? 0;
    let next: typeof mounted | undefined;
    for (let i = 0; i < layout.length; i++) {
      const row = layout[i];
      const item = items[row.index];
      const prior = mounted[row.index - priorStart];
      const entry = prior?.row === row && prior.item === item ? prior : { row, item };
      if (!next && entry === mounted[i]) continue;
      (next ??= mounted.slice(0, i)).push(entry);
    }
    if (next) mounted = next;
    else if (mounted.length !== layout.length) mounted = mounted.slice(0, layout.length);
    return mounted;
  });

  // ------------------------------------------------------------------
  // Data changes (tail append/trim, load-older head splice, reorders)
  // ------------------------------------------------------------------
  function keysFor(items: readonly T[], start = 0, existing?: ReadonlyMap<unknown, number>) {
    const keys: unknown[] = [];
    const positions = new Map<unknown, number>();
    for (let index = start; index < items.length; index++) {
      const key = getKey(items[index], index);
      if (positions.has(key) || existing?.has(key)) {
        throw new Error('TimelineVirtualizer requires a unique key for every row');
      }
      positions.set(key, index);
      keys.push(key);
    }
    return { keys, positions };
  }

  // A new index identity publishes a structural change even if a handle
  // reconciles several edits before the render. Only the list owns its
  // arrays, so a verified append can reuse the prefix in place.
  let keyIndex = untrack(() => keysFor(data));

  function appendKeys(items: readonly T[]) {
    const { keys, positions } = keyIndex;
    const start = keys.length;
    if (items.length === start + 1) {
      const key = getKey(items[start], start);
      if (positions.has(key)) throw new Error('TimelineVirtualizer requires a unique key for every row');
      positions.set(key, start);
      keys.push(key);
    } else {
      // Validate the whole suffix before publishing any of it.
      const added = keysFor(items, start, positions);
      for (const key of added.keys) {
        positions.set(key, keys.length);
        keys.push(key);
      }
    }
    return { keys, positions };
  }

  // The template and synchronous handle reads reconcile through one
  // derived so new items can never render against an old engine range.
  // A pre-effect alone can produce an empty intermediate window on prune.
  const reconciledIndex = $derived.by(() => {
    const items = data;
    const prev = keyIndex.keys;
    const prevLen = prev.length;
    const nextLen = items.length;

    // Fast path for the two dominant streaming shapes (unchanged key sequence
    // and pure tail append): `prev` is already verified unique, so matching
    // its prefix skips rebuilding a full key array and position map on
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
        if (nextLen > prevLen) {
          keyIndex = appendKeys(items);
          position.queueUpdate(engine.applyLength(nextLen, 0));
        }
        return keyIndex;
      }
    }

    const previous = keyIndex.positions;
    keyIndex = keysFor(items);
    const nextKeys = keyIndex.keys;
    const mutation = classifyKeyedSequenceMutation(prev, nextKeys);
    if (mutation.kind === 'head' || mutation.kind === 'keyed') {
      position.syncBeforeMutation(false);
      captureSurvivor = true;
    }
    if (mutation.kind !== 'unchanged') {
      position.queueUpdate(mutation.kind === 'keyed'
        ? engine.applyKeyedReorder(nextKeys.map(key => previous.get(key) ?? -1))
        : engine.applyLength(nextKeys.length, mutation.headSplice));
    }
    return keyIndex;
  });

  // Handle reads in index space answer against the data the caller passed.
  // A caller can read between a data change and the flush that renders it:
  // animation-frame owners share one native frame, so a nav-rail sync runs
  // right after the reveal that grew the rows. Answered from the previous
  // rows, its indices address rows the engine does not hold.
  export function reconcile(): void {
    untrack(() => reconciledIndex);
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

  const renderTotalSize = $derived(projection.totalSize);
  const renderHeader = $derived.by(() => {
    void geometryVersion;
    return header && (reconciledIndex.keys.length === 0 || engine.getWindow()[0] === 0) ? header : undefined;
  });

  const plane = $derived(projection.plane);

  // ------------------------------------------------------------------
  // Measurement: one lazy ResizeObserver for rows + the viewport owner
  // ------------------------------------------------------------------
  // Owns the ResizeObserver; disposed in onDestroy.
  const measureLife = createLifetime();
  let resizeObserver: ResizeObserver | undefined;
  // Not reactive: the scroller effect re-runs on `intrinsicViewportLimitCss`,
  // which mounts and unmounts this probe, and the attachment sets it before
  // that effect runs in the same flush.
  let intrinsicViewportLimitEl: HTMLDivElement | undefined;
  function holdIntrinsicViewportLimit(node: HTMLDivElement): () => void {
    intrinsicViewportLimitEl = node;
    return () => {
      intrinsicViewportLimitEl = undefined;
    };
  }
  let intrinsicViewportLimitPx: number | undefined;
  let deferNewRowObservations = false;
  let deferredRowObservationFrame: number | undefined;
  const deferredRowObservations = new Set<HTMLElement>();
  const rowIndexes = new WeakMap<Element, number>();
  // `setRowIndex` removes the previous mapping so a head prune releases old rows.
  const rowElementByIndex = new Map<number, HTMLElement>();
  // The engine can keep a measurement across mounts. Only a delivery
  // for this element can confirm the size of its current mount.
  const mountedHeights = new WeakMap<Element, number>();
  let observedScroller: HTMLElement | undefined;
  let observedWidthRef: HTMLElement | undefined;

  const reading = createReadingTracker(engine, rowElementByIndex, rowIndexes);

  function beginReading(): void {
    untrack(() => refreshReadingAnchor(position.top, true));
  }

  function refreshReadingAnchor(offset: number, layoutChanged: boolean): void {
    if (!observedScroller || !position.readingAnchorWanted(offset)) return reading.clear();
    // The DOM may have moved before the next scroll event. Sample the
    // block and the viewport at the same position in the new layout.
    const top = layoutChanged ? position.liveTop() : offset;
    reading.sample(observedScroller, position.readingEdge(top), layoutChanged);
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
      for (const element of deferredRowObservations) {
        if (element.isConnected && rowIndexes.has(element)) observeResize(element);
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
      if (target === observedWidthRef && observedWidthRef !== observedScroller) {
        const width = entry.contentRect.width;
        if (width !== scrollerContentWidth) {
          scrollerContentWidth = width;
          contentGeometryTrigger++;
        }
        continue;
      }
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
        // observeScrollSurfaceContentWidth watches the clipped viewport
        // (widthRef, defaulting to this scroller) for the size-priors validity
        // key. It must outlive the `{#key}` remount that recreates this
        // component (and report before this component mounts), so the two
        // observations stay separate. Both are async RO content-box reads;
        // neither may become a sync layout read (width-oscillation incident
        // 2026-06-26).
        if (observedWidthRef === observedScroller) {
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
        // The unpadded wrapper contains trailing margins in a flow-root.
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
        mountedHeights.set(target, height);
        resizes.push([index, height]);
      }
    }
    if (viewportHeight !== undefined) applyViewportSize(viewportHeight);
    if (resizes.length) {
      position.syncBeforeMutation(true);
      // A jump can resume follow between a sample and its measurement.
      const reference = position.readingAnchorWanted() ? reading.reference(position.readingEdge()) : undefined;
      position.update(engine.applyMeasurements(resizes, reference));
      if (beginMeasurements) {
        const record = beginMeasurements();
        const first = mounted[0].row.index;
        for (const [index, height] of resizes) record(mounted[index - first].item, height);
      }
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

  function applyViewportSize(height: number): void {
    // Standalone lists have no controller to place the first window.
    // Use the element's actual offset before choosing which rows to mount.
    if (height > 0 && engine.getViewportSize() === 0 && scrollHost.kind === 'standalone' && observedScroller) {
      position.revalidate(observedScroller);
    }
    position.update(engine.applyViewportResize(height));
  }

  function applyIntrinsicViewportSize(): void {
    const limit = intrinsicViewportLimitPx;
    if (limit === undefined) return;
    const viewport = Math.min(position.boxHeight(), limit);
    if (viewport !== scrollerContentHeight) {
      scrollerContentHeight = viewport;
      contentGeometryTrigger++;
    }
    applyViewportSize(viewport);
  }

  function observeResize(target: Element): void {
    if (resizeObserver) resizeObserver.observe(target);
    else resizeObserver = measureLife.observe(new ResizeObserver(handleResizeEntries), target);
  }

  const measurementBarrier = createMeasurementBarrier<HTMLElement>();

  /** Join the first measurement already scheduled for a mounted row.
   * A removal or cancellation also ends the wait. */
  export function waitForRowMeasurement(key: unknown, signal: AbortSignal): Promise<void> {
    // A handle read can move the engine ahead of the DOM. Join the
    // mounted row and its own measurement, even during a reorder.
    const row = mounted.find(entry => entry.row.key === key)?.row;
    if (!row || row.measured) return Promise.resolve();
    const element = rowElementByIndex.get(row.index);
    if (!element) return Promise.resolve();
    return measurementBarrier.request(new Set([element]), signal);
  }

  /** Request fresh row measurements, including unchanged retained rows. */
  export function holdForRowMeasurements(
    signal: AbortSignal,
    select?: (index: number) => boolean,
  ): Promise<void> {
    if (signal.aborted || engine.getItemCount() === 0) return Promise.resolve();
    const rows = new Set<HTMLElement>();
    for (const [index, row] of rowElementByIndex) {
      if (!select || select(index)) rows.add(row);
    }
    if (select && !rows.size) return Promise.resolve();
    const measured = measurementBarrier.request(rows, signal);
    for (const row of rows) {
      resizeObserver?.unobserve(row);
      deferredRowObservations.add(row);
    }
    // A request may follow a geometry commit inside an RO delivery. Observe
    // in the next rendering update, just like newly mounted window rows.
    deferNewRowObservationUntilNextFrame();
    // Nonempty requests schedule a commit when their final row reports
    // or leaves, even if no geometry changed.
    if (!rows.size) contentGeometryTrigger++;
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
      observeResize(element);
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
  // Scroll input
  // ------------------------------------------------------------------
  let container: HTMLElement | undefined;
  function holdContainer(el: HTMLElement): () => void {
    container = el;
    return () => { container = undefined; };
  }

  // Descendant scrolls invalidate the reading reference on every surface.
  // For the target itself the controller owns delivery when present.
  function handleScrollCapture(event: Event): void {
    const scroller = observedScroller;
    if (!scroller) return;
    if (event.target !== scroller) reading.nestedScroll(event.target);
    else if (scrollHost.kind === 'standalone') scrollHost.publishScroll(scroller.scrollTop);
  }

  function handleScroll(offset: number): void {
    refreshReadingAnchor(offset, false);
    position.observe(offset);
  }

  $effect(() => {
    const scroller = scrollRef;
    const widthTarget = widthRef ?? scroller;
    const intrinsicLimit = intrinsicViewportLimitEl;
    const attachedIntrinsicLimitCss = intrinsicViewportLimitCss;
    if (!scroller) return;
    const priorInlineMaxHeight = attachedIntrinsicLimitCss !== undefined ? scroller.style.maxHeight : '';
    if (attachedIntrinsicLimitCss === undefined) {
      observeResize(scroller);
      if (widthTarget && widthTarget !== scroller) observeResize(widthTarget);
    } else {
      if (!intrinsicLimit) return;
      scroller.style.maxHeight = attachedIntrinsicLimitCss;
      observeResize(intrinsicLimit);
    }
    observedScroller = scroller;
    observedWidthRef = widthTarget;
    const life = createLifetime();
    // Registered first so it runs after the listeners detach.
    life.add(() => {
      if (attachedIntrinsicLimitCss === undefined) {
        resizeObserver?.unobserve(scroller);
        if (widthTarget && widthTarget !== scroller) resizeObserver?.unobserve(widthTarget);
      } else {
        if (intrinsicLimit) resizeObserver?.unobserve(intrinsicLimit);
        scroller.style.maxHeight = priorInlineMaxHeight;
      }
      observedScroller = undefined;
      observedWidthRef = undefined;
    });
    life.listen(scroller, 'scroll', handleScrollCapture, { capture: true, passive: true });
    life.add(position.attach(scroller, beginReading));
    if (scrollHost.kind === 'standalone') life.add(scrollHost.watchReaderInput(scroller));
    return life.dispose;
  });

  onDestroy(() => {
    measurementBarrier.cancel();
    position.clearNavigation();
    if (deferredRowObservationFrame !== undefined) {
      cancelAnimationFrame(deferredRowObservationFrame);
      deferredRowObservationFrame = undefined;
    }
    deferredRowObservations.clear();
    reading.clear();
    rowElementByIndex.clear();
    resizeObserver = undefined;
    measureLife.dispose();
  });

  // ------------------------------------------------------------------
  // Imperative scrolls (handle)
  // ------------------------------------------------------------------
  // A keyed replacement renders before its predecessor is destroyed.
  // Connect after commit so the old list has already released the host.
  $effect(() => {
    const host = scrollHost;
    return untrack(() => host.connect({
      handleScroll,
      beginReading,
      restoreRange: position.restoreRange,
      scrollToElement(target: HTMLElement, align: number | 'nearest') {
        const row = target.closest('[data-virtual-row]');
        if (!row) return;
        const index = rowIndexes.get(row);
        if (index === undefined) return;
        // A disclosure opened by the jump may have grown this row. Use
        // the same box for the offset and the range before navigation
        // treats a previously measured end as the limit of this jump.
        const box = target.getBoundingClientRect();
        let inset = align;
        if (inset === 'nearest') {
          const view = scrollRef?.getBoundingClientRect();
          if (!view || (box.top >= view.top && box.bottom <= view.bottom)) return;
          inset = box.top < view.top ? 0 : Math.max(0, view.height - box.height);
        }
        const rect = row.getBoundingClientRect();
        const offset = box.top - rect.top - inset;
        // The immediate placement supersedes any reading compensation.
        position.update(engine.applyMeasurements([[index, rect.height]]));
        position.scrollToIndex(index, { offset });
      },
      preserveScrollAnchor(delta: number) {
        position.preserveScrollAnchor(delta, container);
        beginReading();
      },
      noteScrollTopWritten: position.noteScrollTopWritten,
      subscribeContentGeometry,
    }));
  });

  export function scrollToStart(): void {
    position.clearNavigation();
    scrollHost.applyScrollTarget(0);
  }

  export function scrollToIndex(
    index: number,
    opts: { align?: ScrollToIndexAlign; offset?: number } = {},
  ): void {
    position.scrollToIndex(index, opts);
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
    const height = scroller.clientHeight - paddingTop - paddingBottom;
    position.revalidate(scroller);
    position.update(engine.applyViewportResize(height));
  }

  // Replay outside the subscribing effect's dependency tracking.
  function subscribeContentGeometry(
    onSample: ContentGeometryListener,
  ): () => void {
    onGeometry = onSample;
    const sample = untrack(buildContentGeometrySample);
    if (sample) {
      lastGeometrySample = sample;
      onSample(sample);
    }
    return () => { if (onGeometry === onSample) onGeometry = undefined; };
  }

  // ------------------------------------------------------------------
  // Read-only handle (see TimelineVirtualizerHandle in utils/virtual/types)
  // ------------------------------------------------------------------
  export function getScrollOffset(): number {
    return position.offset();
  }

  export function getViewportSize(): number {
    return engine.getViewportSize();
  }
  export function getScrollSize(): number {
    reconcile();
    return Math.max(position.contentHeight(), engine.getViewportSize());
  }
  export function getTotalSize(): number {
    reconcile();
    return position.contentHeight();
  }
  export function findItemIndex(offset: number): number {
    reconcile();
    return engine.findItemIndex(position.engineOffset(offset));
  }
  export function getItemOffset(index: number): number {
    reconcile();
    return engine.getItemOffset(index) + position.rowStart();
  }
  export function sizeAt(index: number): number {
    reconcile();
    return engine.sizeAt(index);
  }
  export function isMeasuredAt(index: number): boolean {
    reconcile();
    return engine.isMeasuredAt(index);
  }

  // These reads describe the rows the engine holds. They never reconcile,
  // so code that computes the next data can call them during planning.
  export function heldHeight(): number {
    return engine.getTotalSize();
  }
  export function heldPosition(key: unknown): number | undefined {
    return keyIndex.positions.get(key);
  }
  export function measuredSize(key: unknown): number | undefined {
    const index = heldPosition(key);
    return index === undefined ? undefined : engine.measuredSizeAt(index);
  }
  export function mountedSizes(): Map<unknown, number> {
    const measured = new Map<unknown, number>();
    for (const { row } of mounted) {
      const element = rowElementByIndex.get(row.index);
      const height = element && mountedHeights.get(element);
      if (height !== undefined) measured.set(row.key, height);
    }
    return measured;
  }
  export function keyAt(offset: number): unknown {
    if (engine.getItemCount() === 0) return undefined;
    return keyIndex.keys[engine.findItemIndex(position.engineOffset(offset))];
  }
</script>

<!-- Container style contract (ported from virtua, each line a shipped
     upstream fix): `contain: size style` decouples container layout from
     row churn; `overflow-anchor: none` opts out of native scroll anchoring
     (it fights the controller's anchoring); `flex: none` because flex
     sizing breaks the explicit height. No pointer-events toggling — that
     upstream behavior is deliberately dropped (plan §2 DOM contracts). -->
<div
  class="ao-virtual-container"
  {@attach holdContainer}
>
  {#if intrinsicViewportLimitCss !== undefined}
    <!-- Fixed and zero-width so the probe resolves viewport/rem units but can
         neither participate in the virtual content height nor expand the
         scroller's overflow area. -->
    <div
      {@attach holdIntrinsicViewportLimit}
      data-virtual-intrinsic-viewport-limit
      aria-hidden="true"
      class="ao-virtual-probe"
      style={`height:${intrinsicViewportLimitCss}`}
    ></div>
  {/if}
  {#if renderHeader}
    <div
      data-virtual-header
      class="ao-virtual-header"
      style={`height:${renderHeaderSize}px`}
    >
      {@render renderHeader()}
    </div>
  {/if}
  <!-- `isolation: isolate` makes the plane the stacking context its rows
       paint in. Each row is already one (`contain: layout`), so paint order
       is unchanged. Without it WebKit composites the rows after a row whose
       block scrolls horizontally (a wide table) into one pane-sized backing
       store: 24 MB at a 1280x800 window, measured in WKWebView. -->
  <div
    bind:this={renderPlane}
    data-virtual-row-plane
    class="ao-virtual-plane"
    style={`top:${plane.origin + renderHeaderSize}px;height:${plane.size}px`}
  >
    {#each rows as { row, item } (row.key)}
      <VirtualRow
        {item}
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
  {#if footer && renderFooterSize > 0}
    <div
      data-virtual-footer
      class="ao-virtual-footer"
      style={`top:${renderTotalSize + renderHeaderSize}px;height:${renderFooterSize}px`}
    >
      {@render footer()}
    </div>
  {/if}
</div>
