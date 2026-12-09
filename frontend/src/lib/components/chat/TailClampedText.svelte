<script lang="ts">
  // Shared body primitive for the reasoning-tail rows (ThinkingBlock,
  // CompactionReasoning). While collapsed the body shows only the last 3 lines
  // of the streaming tail, bottom-anchored by the LAYOUT ENGINE: a flex column
  // with `justify-content: flex-end` packs the text to the bottom of the
  // `max-h-[3lh] overflow-clip` box, so older lines overflow (and are
  // clipped) off the TOP while the newest line stays pinned at the bottom.
  //
  // The ANCHOR is intentionally pure CSS. The previous implementation pinned
  // the tail imperatively (`$effect: bodyEl.scrollTop = bodyEl.scrollHeight`)
  // with `text` as its only dependency, so it never re-ran on a width change.
  // With `whitespace-pre-wrap`, a mid-stream width oscillation (the a5a5d032
  // scroll-spring width-reflow strand) re-wrapped the body, grew its content
  // height, and left the stale `scrollTop` scrolled UP — the tail jumped out
  // of the 3-line window until the next delta re-pinned it. The flex-end
  // anchor is re-evaluated on every reflow (width re-wrap included), so it
  // cannot go stale, and it does the work without a forced `scrollHeight`
  // read per delta. Regression: tailClampedText.browser.test.ts.
  //
  // On TOP of that anchor sits one presentational enhancement: the
  // line-slide (see the animation section below), which turns the
  // anchor's instant one-line re-pack at each line boundary into a
  // tracked slide. It is decoration over the CSS truth — every guard path
  // falls back to exactly the un-animated anchor, so correctness never
  // depends on it.
  //
  // Callers feed a live tail that grows only at its end (the per-pane
  // smoother tail). The source may drop text from its start only at a
  // wrap-stable offset, and says where `text` starts in the stream
  // (`textStart`: 0, or just after a '\n'); every offset below is a stream
  // offset. A start at any other offset would re-wrap (and visibly jump) the
  // visible lines on every delta.
  //
  // The component bounds its own layout cost: clipping bounds what is
  // painted, not what is laid out, so an unbounded tail re-line-breaks the
  // ENTIRE thinking text on every ~50Hz reveal tick. While collapsed, the
  // rendered text is windowed at WRAP-STABLE offsets only (hard newlines, or
  // a measured rendered line start for a monster single paragraph; see
  // tailWindow.ts), which keeps the visible lines pixel-identical while
  // capping per-tick layout at the window cap (~8k chars) instead of the
  // whole accumulated tail. Append-detection sentinels reset the window on
  // the non-append transitions, such as the swap to the rune-trimmed summary
  // when the retained tail is dropped (offscreen prune, budget eviction,
  // post-settle summary overwrite; see threadStreamingReveal.svelte.ts).
  // When expanded the clamp, anchor, and window are all dropped (plain
  // `block`; full text flows to full height).
  import { untrack } from 'svelte';
  import { motionReduced } from '../../utils/reducedMotion';
  import {
    createAnimationFrameBatcher,
    getCurrentFrameStepMs,
  } from '../../utils/animationFrameBatcher';
  import {
    getObservedDisplayFramePeriodMs,
  } from '../../utils/scroll/cadence';
  import { slideDecision, stepSlide, type SlideObservation } from '../../utils/tailSlide';
  import { createLifetime } from '../../utils/lifetime';
  import {
    TAIL_CLAMP_LINES,
    TAIL_WINDOW_CAP_CHARS,
    TAIL_WINDOW_KEEP_LINES,
    TAIL_WINDOW_MEASURE_RETRY_CHARS,
    TAIL_WINDOW_MIN_KEEP_CHARS,
    heightAbove,
    isMonotonicAppend,
    measuredLineStartOffset,
    newlineCutOffset,
  } from '../../utils/tailWindow';

  let {
    text,
    textStart = 0,
    expanded,
    id,
    testId,
    class: extraClass = '',
    findText = false,
  }: {
    text: string;
    /** Stream offset of `text`: 0, or just after a '\n'. */
    textStart?: number;
    expanded: boolean;
    id?: string;
    testId?: string;
    class?: string;
    /** The text is its row's find text (threadFindText.ts). */
    findText?: boolean;
  } = $props();

  // Keep paragraph separators in the source, but lay them out only once text follows.
  const displayText = $derived(text.trimEnd());

  // The clamp box and its inner wrapper (the box's only child). Plain, not
  // state: `bindElements` sets them when the box mounts, the attachments after
  // it on the box read them, and the pre-effect reads them before a DOM update.
  let el: HTMLSpanElement | undefined;
  let innerEl: HTMLSpanElement | undefined;

  function bindElements(outer: HTMLSpanElement): () => void {
    el = outer;
    innerEl = outer.firstElementChild as HTMLSpanElement;
    return () => {
      el = undefined;
      innerEl = undefined;
    };
  }

  /** Stream offset where the wrap-stable window starts while collapsed. */
  let cutOffset = $state(0);

  // Non-reactive bookkeeping for isMonotonicAppend (which detects the
  // non-append transitions, such as the swap to the shorter rune-trimmed
  // summary when the retained tail is dropped, and resets the window)
  // and for throttling failed measurements. Stream offsets.
  let prevEnd = 0;
  /** Stream offset the text node rendered from after the last update. */
  let prevNodeStart = 0;
  let prevLastCharCode = 0;
  let cutFirstCharCode = 0;
  let measureFloor = 0;

  // ── Line-slide animation ─────────────────────────────────────────────
  // When the flex-end anchor re-packs the content one line up at a line
  // boundary, invert the jump with a relative `top` offset on the inner
  // wrapper in the same frame the layout moved (ResizeObserver callbacks run
  // after layout, before paint, so nothing flashes), then drain that offset
  // back to zero over the next frames — the newest line rises from under
  // the bottom clip edge, which is exactly what a smooth ticker looks
  // like. Using `position: relative; top` rather than `transform: translateY`
  // avoids promoting the entire unclipped ~8 KB inner wrapper into a GPU
  // backing store while painting only the 3 visible lines inside the clip.
  //
  // The RO watches the inner wrapper and the clamp box, whose heights
  // only change at line boundaries (and reflows) — zero per-reveal-tick
  // cost, no forced layout reads on the streaming path. WHICH
  // observations animate — and the full recalibrate-and-snap matrix
  // (mount, width reflow, box shrink incl. the expanded flip, hidden
  // ancestor) — is tailSlide.ts's `slideDecision`, unit-tested there.
  // `slideMemory === null` is the one reset sentinel: the RO's next
  // delivery recalibrates.
  //
  // The drain is a rAF tracker over the pending offset (`stepSlide`), not
  // a fixed-duration transition: an offset the reveal keeps topping up
  // just tickers faster, where a per-line 140ms FLIP saturated at its
  // one-window cap under short-line text and teleported every further
  // line (bug-report-20260904T184019Z). The offset is owned here, so a
  // compounding advance never reads computed style; the loop runs only
  // while an offset is pending, and at rest the wrapper carries no
  // inline offset at all.
  let slideMemory: SlideObservation | null = null;
  let slideOffset = 0;
  let slideFrame = 0;
  let slideLastTs: number | null = null;
  let slideStartedAt: number | null = null;
  // An update whose rendered start advanced (the window's own cut, or the
  // source window's start moving past it) removes height from above the
  // box in the frame of the text that landed, so the observer sees the
  // lines that landed less the lines removed, and a cut that removes
  // exactly what landed changes no size and wakes no observer. The height
  // removed is read in two parts, each where the rows still exist: the
  // rows the source dropped (its start moving past the rendered start)
  // on the layout before the update (`overtakenPx`, the pre-effect), and
  // the rows the window's own cut drops as the inner's height with the
  // appended text rendered from the previous start, read before the cut
  // applies, less its height once the DOM shows the cut (settleCut).
  // Heights rather than character rectangles: an append that completes a
  // word at the right margin carries the previous last character onto
  // the new row with it, so no character marks the previous end's row.
  let slideCut: { preCutH: number; overtakenPx: number; cut: number } | null = null;
  let overtakenPx = 0;

  const slideFrames = createAnimationFrameBatcher('tail-clamped-slide', 'dom-update');
  let lastSlidePx = 0;
  let lastSlideEl: HTMLElement | undefined;

  function applySlide(inner: HTMLElement): void {
    const quantized = slideOffset > 0 ? Math.max(0.25, Math.round(slideOffset * 4) / 4) : 0;
    if (inner === lastSlideEl && quantized === lastSlidePx) return;
    lastSlideEl = inner;
    lastSlidePx = quantized;
    inner.style.top = quantized > 0 ? `${quantized}px` : '';
  }

  function clearSlide(): void {
    if (slideFrame !== 0) slideFrames.cancel(slideFrame);
    slideFrame = 0;
    slideLastTs = null;
    slideStartedAt = null;
    slideOffset = 0;
    if (innerEl) applySlide(innerEl);
  }

  function onSlideFrame(ts: number): void {
    slideFrame = 0;
    const inner = innerEl;
    if (!inner || !inner.isConnected) {
      slideLastTs = null;
      slideStartedAt = null;
      slideOffset = 0;
      return;
    }
    // Seed frame 1 from the shared display period; before any cadence has been
    // observed in the session, anchor `slideLastTs` on frame 1 so a cold
    // 165Hz/240Hz slide never leaps a 16.67ms 60Hz step. Never exceed one 60Hz
    // frame or the elapsed time since startSlide so a single slow mount frame
    // (~49ms) cannot teleport a freshly armed slide on a normal 16.7ms frame.
    // Subsequent frames use the coordinator's foreign-clock-aware step so
    // repeated timestamps from another monitor still advance smoothly at the
    // delivered panel rate.
    const SIXTY_HZ_MS = 1000 / 60;
    let dtMs: number;
    if (slideLastTs === null) {
      const knownPeriod = getObservedDisplayFramePeriodMs();
      if (knownPeriod === null) {
        slideLastTs = ts;
        slideStartedAt = null;
        slideFrame = slideFrames.request(onSlideFrame);
        return;
      }
      dtMs = Math.min(knownPeriod, SIXTY_HZ_MS);
      const coordinatedStep = getCurrentFrameStepMs();
      if (coordinatedStep !== null && coordinatedStep > 0) {
        dtMs = Math.min(dtMs, coordinatedStep);
      }
      if (slideStartedAt !== null && typeof performance !== 'undefined') {
        const wallElapsed = performance.now() - slideStartedAt;
        if (wallElapsed > 0) dtMs = Math.min(dtMs, wallElapsed);
      }
    } else {
      dtMs = getCurrentFrameStepMs() ?? Math.max(0, ts - slideLastTs);
    }
    slideLastTs = ts;
    slideStartedAt = null;
    slideOffset = stepSlide(slideOffset, dtMs);
    applySlide(inner);
    if (slideOffset > 0) slideFrame = slideFrames.request(onSlideFrame);
    else slideLastTs = null;
  }

  function startSlide(inner: HTMLElement, offsetPx: number): void {
    slideOffset = offsetPx;
    applySlide(inner);
    if (slideFrame === 0) {
      slideLastTs = null;
      slideStartedAt = typeof performance !== 'undefined' ? performance.now() : null;
      slideFrame = slideFrames.request(onSlideFrame);
    }
  }

  function observeSlide(inner: HTMLElement, next: SlideObservation, removedPx = 0): void {
    const decision = slideDecision(slideMemory, next, slideOffset, removedPx);
    slideMemory = decision.memory;
    if (decision.kind === 'clear') {
      clearSlide();
      return;
    }
    // Gate checked after the baseline update so a low-power toggle
    // mid-stream leaves the geometry bookkeeping calibrated.
    if (decision.kind !== 'slide' || motionReduced()) return;
    startSlide(inner, decision.startPx);
  }

  // After the DOM shows a cut: decide from the geometry as it is now, with
  // the height the cut removed. The observer's later delivery, if any,
  // sees the same sizes and does nothing.
  function settleCut(): void {
    const pending = slideCut;
    slideCut = null;
    if (!pending || !innerEl || !el || slideMemory === null) return;
    const inner = innerEl.getBoundingClientRect();
    const outer = el.getBoundingClientRect();
    const removed = pending.overtakenPx + pending.preCutH - inner.height;
    observeSlide(innerEl, { innerH: inner.height, innerW: inner.width, outerH: outer.height }, Math.max(0, removed));
  }

  const isExpanded = $derived(Boolean(expanded));

  function observeSlideGeometry(outer: HTMLSpanElement): (() => void) | undefined {
    const inner = innerEl;
    // Expanded blocks render full height without the 3-line clamp, so there is
    // no line-slide to animate and no reason to keep a ResizeObserver mounted.
    if (isExpanded || !inner || typeof ResizeObserver === 'undefined') {
      slideMemory = null;
      clearSlide();
      return;
    }
    // Geometry comes from the RO entries themselves: border-box,
    // fractional, transform-independent — exactly SlideObservation's
    // contract (the 19.5px line height and sub-pixel width oscillations
    // both round away in offset* ints). A delivery only carries the
    // element that changed, so last-known sizes are held per element.
    // The old shape took two getBoundingClientRect reads per delivery
    // for numbers the observer had already measured — 68ms of gBCR at
    // this site over a 40s 3-pane storm (2026-08-26).
    const sizes = new Map<Element, { h: number; w: number }>();
    const life = createLifetime();
    life.add(() => {
      slideMemory = null;
      clearSlide();
    });
    const ro = life.observe(new ResizeObserver((entries) => {
      for (const entry of entries) {
        const box = entry.borderBoxSize?.[0];
        sizes.set(
          entry.target,
          box
            ? { h: box.blockSize, w: box.inlineSize }
            : { h: entry.contentRect.height, w: entry.contentRect.width },
        );
      }
      const innerSize = sizes.get(inner);
      const outerSize = sizes.get(outer);
      if (!innerSize || !outerSize) return;
      observeSlide(inner, { innerH: innerSize.h, innerW: innerSize.w, outerH: outerSize.h });
    }), inner);
    life.observe(ro, outer);
    return life.dispose;
  }

  // Seed the window before the first render: a windowing remount can
  // arrive with the full retained tail (tens of KB), and starting at
  // cutOffset 0 would line-break the entire string once before the
  // effect below installs a cut. Newline cuts need no geometry, so they
  // can run at init; the monster-single-paragraph case still pays one
  // full first layout and gets its measured cut after the first flush.
  // untrack: the INITIAL prop values are exactly what a mount seed
  // wants — later changes are the effect's job.
  const initialText = untrack(() => displayText);
  if (!untrack(() => expanded) && initialText.length > TAIL_WINDOW_CAP_CHARS) {
    const initialCut = newlineCutOffset(initialText, 0, TAIL_WINDOW_MIN_KEEP_CHARS, TAIL_WINDOW_KEEP_LINES);
    if (initialCut !== null) {
      cutOffset = untrack(() => textStart) + initialCut;
      cutFirstCharCode = initialText.charCodeAt(initialCut);
    }
  }

  // A cut the source has moved past renders from the source's start, which
  // is also wrap-stable; the effect below adopts it.
  const renderedFrom = $derived(Math.max(0, cutOffset - textStart));
  const rendered = $derived(expanded || renderedFrom === 0 ? displayText : displayText.slice(renderedFrom));

  // Before the DOM update of an append whose source start moved past the
  // rendered start: the text node still renders the previous window, so
  // the rows the source dropped are measurable here and nowhere later.
  $effect.pre(() => {
    const t = displayText;
    const start = textStart;
    overtakenPx = 0;
    const node = innerEl?.firstChild;
    if (!el || !(node instanceof Text) || untrack(() => expanded) || start <= prevNodeStart) return;
    const renderedCut = untrack(() => cutOffset);
    if (!isMonotonicAppend(t, start, prevEnd, prevLastCharCode, renderedCut, cutFirstCharCode)) return;
    const lineHeight = Number.parseFloat(getComputedStyle(el).lineHeight);
    overtakenPx = heightAbove(node, start - prevNodeStart, lineHeight) ?? 0;
  });

  // Depends on `displayText`, `textStart` and `expanded`. `cutOffset` reads go
  // through `untrack` so its own cut writes can't re-trigger it. Attached to
  // the box after `bindElements`, so its first run already measures the
  // rendered text node.
  function updateWindow(): void {
    const t = displayText;
    const start = textStart;
    const end = start + t.length;
    const renderedCut = untrack(() => cutOffset);
    const overtaken = overtakenPx;
    overtakenPx = 0;
    let cut = renderedCut;

    const appended = isMonotonicAppend(t, start, prevEnd, prevLastCharCode, cut, cutFirstCharCode);
    if (!appended) {
      cut = start;
      measureFloor = 0;
      // The content was REPLACED (retained-tail drop → trimmed summary).
      // Any clip change is a swap, not a slide: recalibrate, and drop an
      // in-flight slide even if the swap lands height-identical (the one
      // swap shape the RO cannot see). The expanded flip needs no arm
      // here: it moves the clamp box, and the RO watches the box.
      slideMemory = null;
      slideCut = null;
      clearSlide();
    } else if (cut < start) {
      cut = start;
    }
    prevEnd = end;
    prevLastCharCode = t.length > 0 ? t.charCodeAt(t.length - 1) : 0;

    if (!expanded && end - cut > TAIL_WINDOW_CAP_CHARS) {
      const nlCut = newlineCutOffset(t, cut - start, TAIL_WINDOW_MIN_KEEP_CHARS, TAIL_WINDOW_KEEP_LINES);
      if (nlCut !== null) {
        cut = start + nlCut;
      } else if (cut === Math.max(renderedCut, start) && end >= measureFloor) {
        // The whole advanceable region is one giant paragraph, so cut at
        // a measured rendered line start instead. Effects run after DOM
        // flush, so the text node renders the stream from
        // max(renderedCut, start), and a measured offset is relative to
        // it. A replacement that reset the cut below that offset measures
        // on a later update, once the text node renders from the cut.
        const node = innerEl?.firstChild;
        if (el && node instanceof Text) {
          const lineHeight = Number.parseFloat(getComputedStyle(el).lineHeight);
          const rel = measuredLineStartOffset(node, TAIL_WINDOW_KEEP_LINES, lineHeight);
          if (rel === null) measureFloor = end + TAIL_WINDOW_MEASURE_RETRY_CHARS;
          else cut += rel;
        }
      }
    }

    // A rendered start that advanced removes height from above the box in
    // the same frame as the text that landed. The text node still renders
    // the appended text from the previous start here (the cut applies on
    // the next flush), so its height now less its height after the cut is
    // what the cut removed: settle the slide once the DOM shows the cut.
    if (appended && cut > renderedCut && !expanded && innerEl) {
      slideCut = { preCutH: innerEl.getBoundingClientRect().height, overtakenPx: overtaken, cut };
    }

    // A replacement can leave the cut where it was, over different text.
    if (cut !== renderedCut || !appended) {
      cutFirstCharCode = cut > 0 ? t.charCodeAt(cut - start) : 0;
      cutOffset = cut;
    }
    prevNodeStart = expanded ? start : Math.max(cut, start);
  }

  // The cut write above renders on the next flush; this runs after that
  // render, before the observer's delivery and paint.
  $effect(() => {
    const shown = cutOffset;
    if (slideCut?.cut === shown) untrack(settleCut);
  });
</script>

<!-- data-collapsed-lines tells an enclosing activity run's height cap that
     this body occupies up to that many lines while collapsed — expanding it
     adds only the height beyond the clamp (utils/activityRunClip.ts). Present
     in both states: the cap reads it while the row is EXPANDED, including a
     row that remounts already-expanded and never renders its clamp. -->
<!-- The inner wrapper exists for the slide animation: it is the element
     whose height tracks the content (the RO's line-boundary signal) and the
     relative-offset target for the slide. It must be the outer flex column's
     ONLY child: with `whitespace-pre-wrap`, stray template whitespace inside
     the flex container would become a real anonymous flex item. -->
<span
  {id}
  data-testid={testId}
  data-collapsed-lines={TAIL_CLAMP_LINES}
  data-find-text={findText ? '' : undefined}
  class={[
    'flex-1 min-w-0 text-[0.75rem] text-fg-muted/70 italic whitespace-pre-wrap leading-relaxed',
    expanded ? 'block' : 'flex flex-col justify-end max-h-[3lh] overflow-clip',
    extraClass || null,
  ]}
  {@attach bindElements}
  {@attach observeSlideGeometry}
  {@attach updateWindow}
><span class={expanded ? 'block' : 'relative block'}>{rendered}</span></span>
