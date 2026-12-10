<script lang="ts">
  // A scrollbar that consumes zero layout width, in every state.
  //
  // Absolutely positioned, so it cannot shift content when the surface
  // starts or stops overflowing (see utils/scroll/overlayScrollbar.ts for why
  // the native bar cannot do this here). While scrollable and shown, the track
  // is the interactive control in the strip padding; when faded out it drops
  // to `visibility: hidden` so it never creates an Overlap composited layer,
  // and a passive hover-reveal listener on the enclosing ancestor brings it
  // back as soon as the pointer enters the strip's bounds.
  //
  // Intent is stated, not inferred. A zero-width native bar makes
  // `offsetWidth - clientWidth === 0`, so the scroll package's geometric
  // scrollbar-gutter hit test can never fire for this surface. That is the
  // correct outcome — there is no bar there to hit — but it means a drag
  // has to announce itself through `onUserScrollStart` / `onUserScrollEnd`, which
  // matches the package's own rule that intent is event-sourced, never
  // geometry-inferred.

  import { onDestroy } from 'svelte';
  import { canConsumeDelta } from '../../utils/scroll/wheelAttribution';
  import { observedScrollTopFromEvent } from '../../utils/scroll/eventObservation';
  import {
    readScrollMetrics,
    scrollTopForDrag,
    scrollTopForTrackClick,
    scrollTopForWheel,
    thumbMetrics,
    type DragOrigin,
    type ScrollMetrics,
  } from '../../utils/scroll/overlayScrollbar';
  import type { ContentGeometrySource } from '../../utils/scroll/contentGeometryNotifier';
  import type { OverlayScrollbarControl } from '../../utils/scroll/types';
  import { reportFrontendDiagnostic } from '../../utils/frontendErrorCapture';
  import { createLifetime } from '../../utils/lifetime';
  import { nowMs } from '../../utils/clock';

  let {
    target,
    contentGeometry,
    ariaLabel,
    placement = 'inset-y-0 -right-3 w-1.5',
    ownerDrivenPosition,
    control,
    onUserScrollStart,
    onUserScrollEnd,
  }: {
    /** The scrolling element this bar drives. */
    target: HTMLElement | undefined;
    /**
     * The surface owner's content-geometry deliveries. The owner already
     * measures streaming growth for scroll control or virtualization, so the
     * bar subscribes to that source instead of observing an ancestor of the
     * measured rows. A second ancestor ResizeObserver can be deferred by the
     * browser when a row observer changes the virtual plane's height in the
     * same delivery, producing a loop error and one-frame-stale geometry.
     */
    contentGeometry: ContentGeometrySource;
    ariaLabel: string;
    /**
     * Positioning utilities for the track within its `relative` host. The
     * default hangs the strip in the activity-run column's padding; a
     * full-pane scroller keeps it inside its own right edge instead.
     */
    placement?: string;
    /**
     * True while the position is the OWNER's to move rather than the reader's
     * — a bottom-following controller pinning to content as it streams in.
     * Geometry still samples (the thumb has to stay honest); only the
     * activity fade is suppressed, so a surface that auto-scrolls for a whole
     * turn does not hold a permanent bar beside content nobody touched.
     * Omit for surfaces only the reader ever scrolls.
     */
    ownerDrivenPosition?: () => boolean;
    /**
     * Controller-backed write & intent port (`stick.overlayScrollbarControl`).
     * When supplied, every thumb drag, track click, and strip wheel routes
     * through the controller's ledger and intent machine instead of mutating
     * `target.scrollTop` directly.
     */
    control?: OverlayScrollbarControl;
    /**
     * Fired when the user takes manual control of the position and when they
     * give it back, with where it landed. Every gesture this control offers
     * reports through the pair — a thumb drag, a track-click page, a wheel
     * notch — because the owner cares that the position is now the user's,
     * not which gesture said so.
     */
    onUserScrollStart?: () => void;
    onUserScrollEnd?: (atBottom: boolean) => void;
  } = $props();

  const IDLE_HIDE_MS = 900;
  const EMPTY_METRICS: ScrollMetrics = { scrollTop: 0, scrollHeight: 0, clientHeight: 0 };

  interface ActiveDrag {
    pointerId: number;
    origin: DragOrigin;
    target: HTMLElement;
    captureOwner: HTMLElement;
    control: OverlayScrollbarControl | undefined;
    onEnd: ((atBottom: boolean) => void) | undefined;
    notifyEnd: boolean;
  }

  let trackEl = $state<HTMLElement | undefined>();
  // Replaced as one sample and never mutated by field. A deep proxy here
  // allocates wrapper state on every visible scroll frame for no benefit.
  let metrics = $state.raw<ScrollMetrics>(EMPTY_METRICS);
  let trackPx = $state(0);
  let recentlyActive = $state(false);
  let hovered = $state(false);

  // The drag in progress, or null. Its owner and its origin are ONE value
  // because a touch surface can put a second finger on the thumb while the
  // first still holds it: separate fields let that press overwrite the origin
  // and announce a second start, after which the first pointer's moves drive —
  // and its release ends — a gesture that belongs to the second, leaving it
  // captured with no end callback and the owner free to re-stick mid-gesture.
  let drag = $state.raw<ActiveDrag | null>(null);

  let dragging = $derived(drag !== null);
  let thumb = $derived(thumbMetrics(metrics, trackPx));
  let thumbShown = $derived(thumb.visible && (recentlyActive || dragging || hovered));

  // When the track is faded out (`visibility: hidden`), pointer events pass
  // through it so neither Blink nor WebKit allocates an Overlap composited
  // layer over the scroller while idle or streaming. To preserve hover
  // discoverability for BOTH inside-host (`right-0.5`) and outside-host
  // (`-right-3`, e.g. ActivityRun / SubagentBodyClip) placements, attach a
  // passive pointermove listener to the nearest ancestor whose box actually
  // contains the track's right edge (falling back to the parent or document
  // element) only while scrollable and hidden. Cache the track rect and
  // refresh it on pointerenter, host resize, or at most every 250ms during
  // pointer movement so sidebar toggles or layout shifts never strand stale
  // coordinates while keeping steady pointermove free of layout thrash.
  const HOVER_REVEAL_PAD_LEFT_PX = 8;
  const HOVER_REVEAL_PAD_RIGHT_PX = 2;
  const HOVER_RECT_REFRESH_MS = 250;

  function findHoverRevealHost(el: HTMLElement): HTMLElement | null {
    const parent = el.parentElement;
    if (!parent) return null;
    const trackRect = el.getBoundingClientRect();
    // Under happy-dom (zero-sized rects), stay on the immediate parent.
    if (trackRect.width === 0 && trackRect.height === 0) return parent;
    let candidate: HTMLElement | null = parent;
    while (candidate) {
      const box = candidate.getBoundingClientRect();
      if (box.right >= trackRect.right - 0.5 && box.left <= trackRect.left + 0.5) {
        return candidate;
      }
      candidate = candidate.parentElement;
    }
    return el.ownerDocument?.documentElement ?? parent;
  }

  function watchHoverReveal(el: HTMLElement): (() => void) | undefined {
    if (!thumb.visible || thumbShown) return;
    const host = findHoverRevealHost(el);
    if (!host) return;
    let cachedRect: DOMRect | null = null;
    let cachedAt = 0;
    const refreshRect = (now: number): DOMRect => {
      cachedRect = el.getBoundingClientRect();
      cachedAt = now;
      return cachedRect;
    };
    const life = createLifetime();
    life.listen(host, 'pointerenter', () => {
      refreshRect(nowMs());
    }, { passive: true });
    life.listen(host, 'pointermove', (event: PointerEvent) => {
      if (event.pointerType === 'touch') return;
      const now = nowMs();
      const rect = cachedRect && now - cachedAt < HOVER_RECT_REFRESH_MS
        ? cachedRect
        : refreshRect(now);
      if (rect.width === 0 && rect.height === 0) {
        // Synthetic pointermove in happy-dom where getBoundingClientRect is 0:
        // preserve compatibility with unit tests dispatching near clientX=0.
        if (event.clientX >= rect.right - HOVER_REVEAL_PAD_LEFT_PX && event.clientX <= rect.right + HOVER_REVEAL_PAD_RIGHT_PX) {
          markActive();
        }
        return;
      }
      if (
        event.clientX >= rect.left - HOVER_REVEAL_PAD_LEFT_PX
        && event.clientX <= rect.right + HOVER_REVEAL_PAD_RIGHT_PX
        && event.clientY >= rect.top
        && event.clientY <= rect.bottom
      ) {
        markActive();
      }
    }, { passive: true });
    life.listen(host, 'pointerleave', () => {
      cachedRect = null;
    }, { passive: true });
    return life.dispose;
  }

  // Attach the non-passive wheel interceptor only while the bar is active or
  // hovered (`thumbShown`). A permanent non-passive wheel listener on an
  // overlay emits a Blink non-fast-scrollable HitTestData paint chunk on every
  // frame, promoting an Overlap layer across panes. Hovering the strip via
  // `watchHoverReveal` reveals the track (`thumbShown = true`) before a wheel
  // or drag arrives, and `hovered` holds it shown while the pointer stays on
  // the strip.
  function interceptWheel(el: HTMLElement): (() => void) | undefined {
    if (!thumbShown) return;
    const life = createLifetime();
    life.listen(el, 'wheel', onWheel, { passive: false });
    return life.dispose;
  }

  // Owns the idle-hide timer, so it never fires after unmount.
  const idleLife = createLifetime();
  onDestroy(idleLife.dispose);
  let idlePending = false;
  let idleDeadline = 0;

  function scheduleIdleHide(): void {
    if (idlePending) return;
    const remaining = Math.max(0, idleDeadline - Date.now());
    idlePending = true;
    idleLife.timeout(() => {
      idlePending = false;
      const left = idleDeadline - Date.now();
      if (left > 1) {
        scheduleIdleHide();
        return;
      }
      recentlyActive = false;
    }, remaining);
  }

  function markActive(): void {
    // Reveal transition: geometry went stale while the bar was hidden
    // (hidden bars skip every sample — see onScroll), so the thumb must
    // be repositioned before this frame shows it.
    if (!recentlyActive && !dragging) sample();
    recentlyActive = true;
    idleDeadline = Date.now() + IDLE_HIDE_MS;
    scheduleIdleHide();
  }

  function applyMetrics(next: ScrollMetrics): void {
    if (
      next.scrollTop !== metrics.scrollTop
      || next.scrollHeight !== metrics.scrollHeight
      || next.clientHeight !== metrics.clientHeight
    ) {
      metrics = next;
    }
  }

  function sample(sampleTarget = target, deliveredMetrics?: ScrollMetrics): void {
    if (deliveredMetrics && trackPx > 0 && deliveredMetrics.clientHeight === metrics.clientHeight) {
      applyMetrics(deliveredMetrics);
      return;
    }
    if (sampleTarget) {
      applyMetrics(deliveredMetrics ?? readScrollMetrics(sampleTarget));
    }
    if (trackEl) {
      const nextTrackPx = trackEl.clientHeight;
      if (nextTrackPx !== trackPx) trackPx = nextTrackPx;
    }
  }

  function isAtBottom(value: ScrollMetrics): boolean {
    return value.scrollHeight - value.scrollTop - value.clientHeight <= 1;
  }

  function throwGestureErrors(errors: unknown[], message: string): void {
    if (errors.length === 0) return;
    if (errors.length === 1) throw errors[0];
    throw new AggregateError(errors, message);
  }

  function reportTargetCleanupFailure(error: unknown): void {
    let detail = 'unprintable cleanup failure';
    try {
      detail = error instanceof Error
        ? `${error.name}: ${error.message}`
        : String(error);
    } catch (conversionError) {
      // The diagnostic itself must not strand the replacement effect when a
      // hostile thrown value has a throwing string conversion.
      console.error(
        '[overlay-scrollbar] cleanup failure could not be converted to text',
        conversionError,
      );
    }
    const message = 'overlay scrollbar target cleanup failed';
    console.warn(`[overlay-scrollbar] ${message}`, detail);
    reportFrontendDiagnostic(message, detail);
  }

  function writeTargetScrollTop(
    scrollTarget: HTMLElement,
    top: number,
    activeControl: OverlayScrollbarControl | undefined,
  ): void {
    if (activeControl) {
      activeControl.scrollTo(top);
      return;
    }
    scrollTarget.scrollTop = top;
  }

  /** Run a complete non-drag gesture without leaving its owner half-notified. */
  function runDiscreteGesture(
    scrollTarget: HTMLElement,
    move: (activeControl: OverlayScrollbarControl | undefined) => void,
  ): void {
    const activeControl = control;
    const start = onUserScrollStart;
    const end = onUserScrollEnd;
    const errors: unknown[] = [];
    try {
      activeControl?.begin();
      start?.();
    } catch (error) {
      errors.push(error);
    }
    if (errors.length === 0) {
      try {
        move(activeControl);
      } catch (error) {
        errors.push(error);
      }
    }
    let finalMetrics: ScrollMetrics | undefined;
    try {
      finalMetrics = readScrollMetrics(scrollTarget);
      if (target === scrollTarget) metrics = finalMetrics;
    } catch (error) {
      errors.push(error);
    }
    const atBottom = finalMetrics ? isAtBottom(finalMetrics) : false;
    try {
      activeControl?.end(atBottom);
      end?.(atBottom);
    } catch (error) {
      errors.push(error);
    }
    throwGestureErrors(errors, 'overlay scrollbar gesture failed');
  }

  /** Finish the gesture against the surface and callback that started it. */
  function finishDrag(active: ActiveDrag): void {
    if (drag !== active) return;
    drag = null;
    const errors: unknown[] = [];
    try {
      if (active.captureOwner.hasPointerCapture(active.pointerId)) {
        active.captureOwner.releasePointerCapture(active.pointerId);
      }
    } catch (error) {
      errors.push(error);
    }
    let finalMetrics: ScrollMetrics | undefined;
    try {
      finalMetrics = readScrollMetrics(active.target);
      // A target transition must not publish the old target's geometry as the
      // replacement's. The new owner supplies its own first geometry sample.
      if (target === active.target) metrics = finalMetrics;
    } catch (error) {
      errors.push(error);
    }
    if (active.notifyEnd) {
      const atBottom = finalMetrics ? isAtBottom(finalMetrics) : false;
      try {
        active.control?.end(atBottom);
        active.onEnd?.(atBottom);
      } catch (error) {
        errors.push(error);
      }
    }
    throwGestureErrors(errors, 'overlay scrollbar drag finalization failed');
  }

  $effect(() => {
    const el = target;
    if (!el) {
      metrics = EMPTY_METRICS;
      return;
    }
    // Metrics belong to one controlled target. Hide the thumb until the
    // replacement's owner delivers geometry instead of painting the prior
    // target's range as a clickable control for a different surface.
    metrics = EMPTY_METRICS;
    function onScroll(event: Event): void {
      // A streaming surface pins itself to new content on every chunk, and
      // each pin is a scroll event. Fading on those would mean never fading.
      if (!ownerDrivenPosition?.()) markActive();
      // A hidden bar is inert: sampling here writes `style:top` on an
      // opacity-0 thumb on EVERY glide frame (× every mounted bar), which
      // alone kept style→paint→layerize→raster running for whole streaming
      // turns (measured 2026-08-25: the dominant renderer garbage source).
      // markActive() re-samples on the hidden→visible transition, so the
      // thumb is fresh the frame it can first be seen.
      if (recentlyActive || dragging) {
        const observedTop = observedScrollTopFromEvent(event);
        if (observedTop !== undefined && metrics.scrollHeight > 0 && trackPx > 0) {
          if (observedTop !== metrics.scrollTop) {
            metrics = {
              scrollTop: observedTop,
              scrollHeight: metrics.scrollHeight,
              clientHeight: metrics.clientHeight,
            };
          }
        } else {
          sample();
        }
      }
    }
    const life = createLifetime();
    life.listen(el, 'scroll', onScroll, { passive: true });
    // The surface owner reports both content and viewport geometry after it
    // has processed the delivery. That one source replaces observers on the
    // scroller and track as well as the old content observer: an auto-height
    // nested scroller is an ancestor of its measured rows, so observing it
    // from here recreates the same deferred-ancestor ResizeObserver loop.
    // The first owner delivery is normally the post-layout mount sample. A
    // one-shot observer armed at the next frame covers a stable owner that
    // delivered before this child subscribed. Its initial delivery runs after
    // layout, unlike a requestAnimationFrame geometry read, which would force
    // layout before paint. Hidden bars skip every later sample; interaction
    // paths sample before they read.
    let sampledGeometry = false;
    let mountFallback: ResizeObserver | undefined;
    const unsubscribeContentGeometry = contentGeometry.subscribe((scrollable, deliveredMetrics) => {
      if (life.disposed) return;
      if (!sampledGeometry || recentlyActive || dragging) {
        sampledGeometry = true;
        mountFallback?.disconnect();
        mountFallback = undefined;
        sample(target, deliveredMetrics);
      } else if (scrollable !== thumb.visible) {
        // Hidden bars keep full position/size geometry quiet, but their hit
        // target still has to appear and disappear when overflow crosses
        // zero. The owner derives this boolean from geometry it already has;
        // only the edge pays a sample and a reactive update.
        sample(target, deliveredMetrics);
      }
    });
    const initialSampleFrame = requestAnimationFrame(() => {
      if (life.disposed || sampledGeometry) return;
      const fallbackTarget = trackEl;
      if (!fallbackTarget) {
        throw new Error('OverlayScrollbar mount fallback requires its track element');
      }
      mountFallback = life.observe(new ResizeObserver(() => {
        mountFallback?.disconnect();
        mountFallback = undefined;
        if (life.disposed || sampledGeometry) return;
        sampledGeometry = true;
        sample();
      }), fallbackTarget);
    });
    return () => {
      life.dispose();
      unsubscribeContentGeometry();
      cancelAnimationFrame(initialSampleFrame);
      const active = drag;
      if (active?.target === el) {
        try {
          finishDrag(active);
        } catch (error) {
          // Throwing from an effect teardown prevents Svelte from running the
          // replacement effect, stranding the control on the old target. The
          // finalizer has already cleared capture and drag state. Record the
          // callback/geometry failure, then let the new owner attach.
          reportTargetCleanupFailure(error);
        }
      }
    };
  });

  let scrolledPercent = $derived.by(() => {
    const scrollable = metrics.scrollHeight - metrics.clientHeight;
    if (scrollable <= 0) return 0;
    return Math.round((metrics.scrollTop / scrollable) * 100);
  });

  function offsetWithinTrack(clientY: number): number {
    return trackEl ? clientY - trackEl.getBoundingClientRect().top : 0;
  }

  // One handler for the whole control: a press on the thumb is a drag, a
  // press anywhere else on the track pages toward it. Splitting them
  // across two elements would need the inner one to carry its own ARIA
  // role, and the scrollbar is one widget, not two.
  function onPointerDown(event: PointerEvent): void {
    // A drag owns the control until it ends: a second pointer must neither
    // take it over nor page the surface out from under it.
    const scrollTarget = target;
    const captureOwner = trackEl;
    if (!scrollTarget || !captureOwner || event.button !== 0 || drag) return;
    sample(scrollTarget);
    if (!thumb.visible) return;
    const offsetY = offsetWithinTrack(event.clientY);
    const onThumb = offsetY >= thumb.topPx && offsetY <= thumb.topPx + thumb.heightPx;
    markActive();

    if (!onThumb) {
      // A track click moves the position deliberately, so it states the same
      // intent a drag does — as a complete gesture, since a click has no
      // release to wait for. Without it a bottom-following surface never
      // learns the reader left, and its next growth pulls them back down.
      runDiscreteGesture(scrollTarget, (activeControl) => {
        writeTargetScrollTop(
          scrollTarget,
          scrollTopForTrackClick(offsetY, metrics, trackPx),
          activeControl,
        );
      });
      return;
    }

    event.preventDefault();
    const active: ActiveDrag = {
      pointerId: event.pointerId,
      origin: { scrollTop: metrics.scrollTop, pointerY: event.clientY },
      target: scrollTarget,
      captureOwner,
      control,
      onEnd: onUserScrollEnd,
      notifyEnd: false,
    };
    drag = active;
    // Capture keeps the drag alive once the pointer leaves the 6px strip,
    // which it will immediately — nobody tracks a thin bar precisely.
    try {
      captureOwner.setPointerCapture(event.pointerId);
      // Set this before invoking user code. A callback can update its owner
      // and then throw, so the rollback still has to balance that transition.
      active.notifyEnd = true;
      active.control?.begin();
      onUserScrollStart?.();
    } catch (startError) {
      try {
        finishDrag(active);
      } catch (cleanupError) {
        throw new AggregateError(
          [startError, cleanupError],
          'overlay scrollbar drag start failed and rollback failed',
          { cause: cleanupError },
        );
      }
      throw startError;
    }
  }

  function onPointerMove(event: PointerEvent): void {
    const active = drag;
    if (!active || event.pointerId !== active.pointerId) return;
    // The target effect normally finalizes first. This guard also covers a
    // prop change made synchronously during the same input turn.
    if (target !== active.target) {
      finishDrag(active);
      return;
    }
    writeTargetScrollTop(
      active.target,
      scrollTopForDrag(active.origin, event.clientY, metrics, trackPx),
      active.control,
    );
    sample(active.target);
    markActive();
  }

  // Every way a drag can end funnels through here, including the ones the
  // user did not ask for: `lostpointercapture` fires when the capture is
  // taken away (the element leaves the DOM, the browser cancels the pointer),
  // and without it the drag would outlive the gesture — holding the bar
  // visible forever, leaving an origin the next pointermove would scroll
  // against, and never telling the owner it may
  // re-stick. Idempotent: the first call clears the state the rest test, and
  // only the pointer that started the drag can end it.
  function endDrag(event: PointerEvent): void {
    const active = drag;
    if (!active || event.pointerId !== active.pointerId) return;
    // `hasPointerCapture` is already false when this runs from
    // `lostpointercapture`, so the shared finalizer is safe for every exit.
    finishDrag(active);
  }

  // The bar sits BESIDE the surface it drives, so a wheel over the strip never
  // reaches that surface: it bubbles to whatever scroller contains the bar —
  // for an activity run, the conversation — which scrolls instead, and its
  // intent machine reads the gesture as the reader leaving the bottom. Two
  // wrong outcomes from one notch. So the bar applies the delta itself and
  // takes the event out of the tree, stating the same intent a drag does.
  //
  // At the surface's own edge it does neither: the event chains outward and the
  // outer machine reacts normally. That is the same rule attribution applies to
  // a nested box, which is why the edge test is the same function.
  function onWheel(event: WheelEvent): void {
    const scrollTarget = target;
    if (!scrollTarget || event.deltaY === 0) return;
    // Browser zoom, not a scroll.
    if (event.ctrlKey) return;
    // Metrics can be stale while the bar is hidden (hidden bars skip
    // every sample); both the visibility test and the wheel target read
    // from them.
    sample(scrollTarget);
    if (!thumb.visible) return;
    if (drag) {
      // The drag owns the position until it ends. A wheel would move the
      // surface out from under an origin that still describes the old offset.
      event.preventDefault();
      event.stopPropagation();
      return;
    }
    if (!canConsumeDelta(scrollTarget, event.deltaY)) return;
    event.preventDefault();
    event.stopPropagation();
    runDiscreteGesture(scrollTarget, (activeControl) => {
      writeTargetScrollTop(
        scrollTarget,
        scrollTopForWheel(metrics, event.deltaY, event.deltaMode),
        activeControl,
      );
      markActive();
    });
  }
</script>

<!-- Inert whenever there is nothing to scroll: an invisible 6px strip that
     still swallowed clicks would be a worse bug than the one this fixes.
     While it IS scrollable the strip sits in column padding that holds no
     content, so being interactive costs nothing — and hovering it brings
     the faded thumb back, which is what makes a drag discoverable. -->
<!-- `touch-none`: a touch drag on the strip must be this control's gesture, not
     a native pan of whatever scroller is behind it. `preventDefault` on
     pointerdown cannot suppress that — only `touch-action` can. -->
<!-- Hidden via `visibility: hidden` after its 150ms fade-out transition (and
     immediately when `!thumb.visible`) so neither Blink nor WebKit allocates an
     Overlap composited layer over the scroller while idle or streaming. Neither
     track nor thumb ever writes `visibility: visible`, preserving inherited
     `visibility: hidden` during compact screen swaps. Hover discoverability for
     both inside-host (`right-0.5`) and outside-host (`-right-3`) placements is
     maintained by `watchHoverReveal` above while faded out. -->
<div
  bind:this={trackEl}
  {@attach watchHoverReveal}
  {@attach interceptWheel}
  class={`overlay-scrollbar-track absolute ${placement}`}
  class:touch-none={thumbShown}
  class:pointer-events-none={!thumb.visible}
  class:opacity-0={!thumbShown}
  class:opacity-100={thumbShown}
  role="scrollbar"
  aria-label={ariaLabel}
  aria-orientation="vertical"
  aria-controls={target?.id}
  aria-valuemin={0}
  aria-valuemax={100}
  aria-valuenow={scrolledPercent}
  tabindex="-1"
  data-testid="overlay-scrollbar"
  data-visible={thumb.visible ? 'true' : 'false'}
  data-shown={thumbShown ? 'true' : 'false'}
  data-dragging={dragging ? 'true' : 'false'}
  onpointerdown={onPointerDown}
  onpointermove={onPointerMove}
  onpointerup={endDrag}
  onpointercancel={endDrag}
  onlostpointercapture={endDrag}
  onpointerenter={() => {
    hovered = true;
    markActive();
  }}
  onpointerleave={() => {
    hovered = false;
  }}
>
  {#if thumb.visible}
    <!-- Presentational: the widget is the track, and a second focusable
         element inside a `scrollbar` role would be a second widget. -->
    <div
      class="absolute left-0 top-0 w-full rounded-full bg-border/80"
      style:transform="translateY({thumb.topPx}px)"
      style:height="{thumb.heightPx}px"
      aria-hidden="true"
      data-testid="overlay-scrollbar-thumb"
    ></div>
  {/if}
</div>

<style>
  /* Delay visibility:hidden until the 150ms opacity fade-out completes, and
     clear it immediately (to inherited visibility, never `visibility: visible`)
     on reveal so compact screen swaps stay hidden. */
  .overlay-scrollbar-track {
    visibility: hidden;
    transition: opacity 150ms cubic-bezier(0.4, 0, 0.2, 1), visibility 0s linear 150ms;
  }
  .overlay-scrollbar-track[data-shown='true'] {
    visibility: inherit;
    transition: opacity 150ms cubic-bezier(0.4, 0, 0.2, 1), visibility 0s;
  }
</style>
