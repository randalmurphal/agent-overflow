<script lang="ts">
  // The registry decides which runs have a clip. Only the revealed tail
  // needs a spring. A displaced clip keeps its owner through any unfinished
  // chase or scrollbar drag, then uses the settled clip's layout observer.

  import type { Snippet } from 'svelte';
  import type { Attachment } from 'svelte/attachments';
  import { getContext, tick } from 'svelte';
  import type {
    PaneSession,
    RevealRead,
    ScrollHost,
    TimelineSource,
  } from '../../stores/threadPaneRoles';
  import type { ActivityRunNode, TimelineNode } from '../../utils/subagentGrouping';
  import { timelineNodeItemId, timelineNodeKey } from '../../utils/subagentGrouping';
  import {
    ACTIVITY_RUN_CHUNK_ROWS,
    activityRunRowIndexOfItem,
    activityRunWindowGrownNewer,
    activityRunWindowGrownOlder,
  } from '../../utils/activityRunWindow';
  import {
    activityRunCenteredScrollTop,
    ACTIVITY_RUN_CAP_CSS,
    activityRunChildElement,
    activityRunAtBottom,
    captureActivityRunHead,
    type ActivityRunHead,
    activityRunRowFullyVisible,
    activityRunHeadShift,
    activityRunShouldMountEarlier,
    observeActivityRunExpansion,
  } from '../../utils/activityRunClip';
  import { atScrollTop, readScrollMetrics, ScrollbarGeometry, type ScrollMetrics } from '../../utils/scroll/overlayScrollbar';
  import { shiftWithContent } from '../../utils/scroll/ledger';
  import { createMeasuredScrollLayout } from '../../utils/scroll/layout';
  import { observedScrollTopFromEvent } from '../../utils/scroll/eventObservation';
  import { chatRowDomId } from '../../utils/chatDomIds';
  import { nestedScroll } from '../../utils/scroll/wheelAttribution';
  import {
    createUseStickToBottomController,
    type UseStickToBottomController,
  } from '../../utils/scroll/index.svelte';
  import { navigationKeyScrollDelta, ScrollGesture, TouchDrag, UnclaimedTravel } from '../../utils/scroll/readerInput';
  import type { OverlayScrollbarControl } from '../../utils/scroll/types';
  import { createLifetime, type Lifetime } from '../../utils/lifetime';
  import { nowMs } from '../../utils/clock';
  import {
    isLiveContentActive,
    LIVE_CONTENT_ACTIVE_HOLD_MS,
  } from '../../utils/liveContentActivity';
  import OverlayScrollbar from '../shared/OverlayScrollbar.svelte';
  import ActivityRunBoundary from './ActivityRunBoundary.svelte';
  import ActivityRunHeader from './ActivityRunHeader.svelte';
  import { PENDING_CUT_DIM_CLASS, PENDING_CUT_ROWS_CONTEXT, type PendingCutRows } from './pendingCutRows';

  let {
    pane,
    run,
    depth,
    live,
    atTail,
    renderNode,
  }: {
    pane: PaneSession & RevealRead & ScrollHost & TimelineSource;
    run: ActivityRunNode;
    depth: number;
    /** This run holds the timeline's tail, so new activity lands here. */
    live: boolean;
    /**
     * This run is the newest node the reader can see. Wider than `live`,
     * which ends the moment closing prose exists behind the reveal gate —
     * mid-stream from where the reader sits. The controller's lifetime keys
     * on THIS: keying it on `live` tore the spring down under a still-
     * streaming thinking tail and the geometry owner snapped the canceled
     * glide's whole remainder in one frame (the 2026-08-19 in-run jump).
     */
    atTail: boolean;
    renderNode: Snippet<[TimelineNode, number]>;
  } = $props();

  let clipEl = $state<HTMLElement | undefined>();
  const scrollbarGeometry = new ScrollbarGeometry();

  // The run's identity as a PRIMITIVE. Every projection pass hands this
  // component a fresh node object, so an effect that reads `run.runId`
  // subscribes to the whole prop and re-runs on every appended row. For the
  // controller effect below that would mean tearing down and rebuilding the
  // spring, its observers, and its warm gate on every streamed activity row —
  // exactly the mid-turn controller churn the registry's stable `runId` exists
  // to prevent. A derived primitive recomputes but does not propagate while
  // its value is unchanged, so the effect sees the identity without the churn.
  let runId = $derived(run.runId);

  // A fresh run object arrives on each stream update. Scope the attachments
  // to the values that actually change the clip or its mount window.
  let collapsed = $derived(run.collapsed);
  let isLive = $derived(live);
  let isTail = $derived(atTail);
  let mountedFrom = $derived(run.mountedFrom);
  // And on the mount window's head ROW, which the compensation below must
  // react to exactly when it moves and never on the passes where it has not.
  // By identity: rows fetched above the loaded span move `mountedFrom` without
  // moving the head.
  let mountedHeadKey = $derived.by(() => {
    const head = run.children[run.mountedFrom];
    return head ? timelineNodeKey(head) : null;
  });

  // Only the newest visible run needs a spring. Closing prose can already
  // exist behind the reveal gate while this row is still the visible tail.
  let stick = $state.raw<UseStickToBottomController | null>(null);

  function createStick(): UseStickToBottomController {
    return createUseStickToBottomController({
      liveContentActive: () =>
        isTail && isLiveContentActive(
          nowMs(),
          pane.lastLiveContentAt,
          LIVE_CONTENT_ACTIVE_HOLD_MS,
        ),
      onElementGeometry: processClipGeometry,
      onScrollTopWritten: (top, kind) => {
        if (kind !== 'reader') notePlacement(top);
        fadedTop = top > FADE_EPSILON_PX;
      },
      onAttributedReaderInput: armPaging,
    });
  }

  // Mount window: only `mountedRows` children starting at `mountedFrom` are
  // in the DOM. Without it a 200-row run would mount 200 rows the moment its
  // single timeline row entered the virtualizer's buffer — the DOM bound the
  // virtualizer provides at top level has to be re-established inside. The
  // window rests on the run's tail and relocates when a jump resolves into
  // the run (utils/activityRunWindow.ts).
  //
  // `children` is itself a window: the pane holds a span of the run's
  // members and the server counts the rest (`run.unshippedBefore/After`,
  // docs/architecture/timeline-window-pages.md §6). Each boundary counts
  // both — the loaded rows it hides and the members past them — so the
  // reader sees the run's true extent, and mounting past the loaded span
  // fetches before it grows (`mountEarlier` / `mountLater`).
  let mountedChildren = $derived(
    run.children.slice(run.mountedFrom, run.mountedFrom + run.mountedRows),
  );

  // An edit-and-resend revert in flight whose cut goes THROUGH this run (a
  // Codex turn cut, where the run absorbed the agent message that opened
  // the anchor's turn): its doomed members dim here, and the header with
  // them, since its counts are about to change. A run the cut takes whole
  // is dimmed by the timeline's row wrapper instead (`pendingCutRows.ts`).
  const pendingCut = getContext<PendingCutRows | undefined>(PENDING_CUT_ROWS_CONTEXT);
  let cutThrough = $derived.by(() => {
    if (!pendingCut || run.children.length === 0) return false;
    return !pendingCut.isCut(run.children[0]) && pendingCut.isCut(run.children[run.children.length - 1]);
  });
  let hiddenEarlier = $derived(mountedFrom + run.unshippedBefore);
  let hiddenLater = $derived(
    run.children.length - run.mountedFrom - run.mountedRows + run.unshippedAfter,
  );
  // The mounted SET as a primitive (same rule as `runId` above):
  // `mountedChildren` slices a fresh array on every projection pass, and a
  // fresh array never compares equal, so an effect reading it re-ran per
  // streamed row for every mounted run in the buffer. The expansion
  // observer keyed on it tore down and rebuilt its MutationObserver +
  // ResizeObserver and re-walked the clip subtree (forced layout per
  // disclosure body) each time. The joined node keys change exactly when
  // the mounted set does.
  let mountedWindowKey = $derived(mountedChildren.map(timelineNodeKey).join('|'));

  // Run ids are minted per REGISTRY, so this one needs the pane scope more
  // than the item-keyed ids do: every pane's first run is `r1`, so two panes
  // collide even on different threads. Passed to the header rather than
  // rebuilt there (utils/chatDomIds.ts).
  let clipId = $derived(chatRowDomId(pane, 'activity-run', run.runId));

  function toggle(): void {
    // The state on screen, not the registry's override: an un-overridden live
    // run renders open under `expanded` mode, so asking the registry to invert
    // its override would hand back the state the reader is already looking at.
    // The viewport-bottom hold is the registry's own (see
    // `ThreadActivityRuns.setCollapsed`) — do not wrap.
    pane.activityRuns.setCollapsed(run.runId, !collapsed);
  }

  // Guards `mountEarlier` / `mountLater` against overlap. Deliberately plain
  // locals, not `$state`: nothing renders from them, and a reactive read
  // would invalidate the template twice per chunk for no visible difference.
  let mountingEarlier = false;
  let mountingLater = false;
  // These two DO render: a chunk that has to come from the server takes a
  // round trip, and the boundary that asked for it says so meanwhile.
  let fetchingEarlier = $state(false);
  let fetchingLater = $state(false);

  /**
   * Bring `limit` older members into the pane, above the loaded span.
   * Resolves false when the fetch produced nothing (a failure, already
   * reported to the reader) or the clip went away while it was in flight;
   * the boundary then reads as it did, and the reader's next gesture asks
   * again.
   */
  async function fetchEarlier(clip: HTMLElement, limit: number): Promise<boolean> {
    fetchingEarlier = true;
    try {
      const held = await pane.activityRuns.fetchMembers(run.runId, {
        direction: 'before',
        limit,
      });
      if (held.length === 0) return false;
    } finally {
      fetchingEarlier = false;
    }
    // The projection after the mount hands this component the run with the
    // fetched rows at the head of `children`, above the window it kept.
    await tick();
    return clip === clipEl;
  }

  async function mountEarlier(): Promise<void> {
    // Narrowing, not a fallback: the boundary that calls this renders INSIDE
    // the clip, so the element is bound before any click can reach it.
    const clip = clipEl;
    // Two paths reach here — the boundary button and the scroll trigger below
    // — and either can arrive while the other is still awaiting its tick.
    // Overlapping mounts would each measure a `scrollHeight` the other is
    // about to change and compensate by the wrong amount, so the second waits
    // for the next scroll event instead. `hiddenEarlier` is re-checked because
    // the prop that feeds it does not update until that tick.
    if (!clip || mountingEarlier || hiddenEarlier <= 0) return;
    mountingEarlier = true;
    try {
      // Every step grows by a whole chunk. When fewer rows than that are
      // loaded above the window and the server holds more, fetch the
      // shortfall first, then grow over the loaded and fetched rows
      // together. A failed fetch still mounts the loaded rows; with none
      // loaded there is nothing to grow over.
      const shortfall = ACTIVITY_RUN_CHUNK_ROWS - run.mountedFrom;
      if (shortfall > 0 && run.unshippedBefore > 0) {
        const fetched = await fetchEarlier(clip, shortfall);
        if (clip !== clipEl || (!fetched && run.mountedFrom === 0)) return;
      }
      // Read after the fetch, not before it: the fetched rows land above the
      // window and move no mounted row, while the reader's scrolling and a
      // live append during the round trip are positions this must keep.
      const beforeHeight = clip.scrollHeight;

      pane.activityRuns.setMountWindow(run.runId, activityRunWindowGrownOlder(run));
      await tick();
      if (clip !== clipEl) return;
      const metrics = readScrollMetrics(clip);
      const grew = metrics.scrollHeight - beforeHeight;
      shiftRows(clip, metrics, Math.max(0, grew));
    } finally {
      mountingEarlier = false;
    }
  }

  // No compensation on this edge: rows appended BELOW the reading position
  // move nothing above it.
  async function mountLater(): Promise<void> {
    if (mountingLater || hiddenLater <= 0) return;
    mountingLater = true;
    try {
      const loadedBelow = run.children.length - run.mountedFrom - run.mountedRows;
      if (loadedBelow <= 0) {
        // The chunk is on the server, and it lands BELOW the loaded span. A
        // tail-following window would slide down onto it and take the rows
        // the reader is looking at along, so the window is pinned to its
        // head first — the same pin an escaped reader's scroll holds — and
        // the fetched rows collect behind this boundary for the grow below.
        const head = run.children[run.mountedFrom];
        stopFollowing();
        if (head) pane.activityRuns.setWindowAnchor(run.runId, timelineNodeItemId(head));
        fetchingLater = true;
        try {
          const held = await pane.activityRuns.fetchMembers(run.runId, {
            direction: 'after',
            limit: ACTIVITY_RUN_CHUNK_ROWS,
          });
          if (held.length === 0) return;
        } finally {
          fetchingLater = false;
        }
        await tick();
        if (!clipEl) return;
      }
      pane.activityRuns.setMountWindow(run.runId, activityRunWindowGrownNewer(run));
    } finally {
      mountingLater = false;
    }
  }

  // The clip's effects are attachments on it, in the order they run: they
  // start and stop with the clip, which `{#if !collapsed}` mounts.
  //
  // The content wrapper is the clip's only child.
  function clipContent(clip: HTMLElement): HTMLElement {
    return clip.firstElementChild as HTMLElement;
  }

  // A change of driver on the same element is not a new mount. Keep the
  // placement, paging gesture and unfinished restore for the clip's lifetime.
  let measuredClip: HTMLElement | undefined;
  function mountClip(clip: HTMLElement): () => void {
    measuredClip = clip;
    const detach = layout.attach(clip);
    const snapshot = pane.activityRuns.scrollSnapshot(runId);
    settledFollowing = !snapshot?.escaped && pane.activityRuns.windowAnchor(runId) === null;
    pendingRestoreTop = !settledFollowing && snapshot ? snapshot.scrollTop : null;
    notePlacement(null);
    return () => {
      detach();
      measuredClip = undefined;
      scrollbarGeometry.update(null);
    };
  }

  // Expanded payloads lift the cap by their own height; the observer owns
  // the clip's `max-height` from here (see utils/activityRunClip.ts for why
  // the write is imperative and same-flush). The markup passes
  // `mountedWindowKey`, so a change to the mounted set re-creates this
  // attachment and re-targets the observers: a row can remount already
  // expanded from its lease, which mutates no attribute for the observer
  // inside to see.
  function observeExpansion(_windowKey: string): Attachment<HTMLElement> {
    return (clip) => observeActivityRunExpansion(clip);
  }

  const FADE_EPSILON_PX = 1;
  let fadedTop = $state(false);
  // The tail owns the only spring. Other clips retain just the intent
  // needed to follow late payloads or hold a reading position.
  let settledFollowing = false;
  let pendingRestoreTop: number | null = null;
  // Keep the last placement until input claims the move, even across
  // a driver change. Wheel distance starts at the last observed position,
  // including scrolls that happened before the gesture.
  let attributedTop: number | null = null;
  let observedTop: number | null = null;
  let pagingArmed = false;
  function notePlacement(top: number | null): void {
    attributedTop = top;
    observedTop = top;
    pagingArmed = false;
  }

  function stopFollowing(): void {
    if (stick) stick.stopFollowing();
    else settledFollowing = false;
  }

  function followsBottom(): boolean {
    return stick ? stick.owner === 'following' : settledFollowing;
  }

  function saveInnerScroll(metrics: ScrollMetrics): void {
    // A thread switch can archive this run before teardown. Save each reader
    // position, ignoring the zero reported after its rows leave the DOM.
    if (metrics.scrollHeight <= metrics.clientHeight) return;
    pane.activityRuns.saveScrollSnapshot(runId, {
      scrollTop: metrics.scrollTop - layout.origin,
      escaped: !followsBottom(),
    });
  }

  function savePlacement(metrics: ScrollMetrics): void {
    notePlacement(metrics.scrollTop);
    pendingRestoreTop = null;
    fadedTop = metrics.scrollTop > FADE_EPSILON_PX;
    saveInnerScroll(metrics);
  }

  const layout = createMeasuredScrollLayout((clip, delta) => {
    applyRowShift(clip, readScrollMetrics(clip), delta);
  });

  function shiftRows(clip: HTMLElement, metrics: ScrollMetrics, delta: number): void {
    // A wheel can pass through a following clip to its parent without
    // ever scrolling the clip. Only a reader holds a layout margin.
    const box = followsBottom() ? undefined : clipContent(clip);
    const shift = layout.shift(box, metrics.scrollTop, delta);
    if (shift === null) saveInnerScroll(metrics);
    else applyRowShift(clip, metrics, shift);
  }

  function applyRowShift(clip: HTMLElement, metrics: ScrollMetrics, delta: number): void {
    // Both prepend and head advance measure the remaining shift after layout.
    if (!delta) {
      savePlacement(metrics);
    } else if (stick) {
      const result = stick.applyMeasuredShift(delta);
      if (result.status === 'applied') savePlacement(atScrollTop(metrics, result.top));
    } else {
      shiftWithContent(clip, delta);
      savePlacement(atScrollTop(metrics, clip.scrollTop));
    }
  }

  // The clip owns the range across both drivers. Resolve a jump in the
  // same full range as a saved position, even if paging is still in flight.
  function readAt(clip: HTMLElement, target: number | (() => number | null)): void {
    layout.settle();
    const top = typeof target === 'number' ? target : target();
    if (top === null) stopFollowing();
    else if (stick) stick.readAt(top);
    else {
      settledFollowing = false;
      clip.scrollTop = top;
    }
  }

  function armPaging(): void {
    pendingRestoreTop = null;
    if (pagingArmed) return;
    pagingArmed = true;
    const clip = clipEl;
    if (clip && attributedTop !== null) {
      const top = clip.scrollTop;
      if (Math.abs(attributedTop - top) > 1) recordReaderPosition(clip, top);
    }
  }

  function attachSettledClip(clip: HTMLElement, life: Lifetime): void {
    // The controller can retire after native travel but before its input.
    // Compare to the last position on this element, including across handoff.
    let travel: UnclaimedTravel | undefined;
    function pendingTravel(top: number, max: number): boolean {
      if (attributedTop === null || top >= Math.min(attributedTop, max) - 1) return false;
      if (!travel) {
        travel = new UnclaimedTravel(() => life, measure);
        travel.observe({ delta: top - attributedTop, distFromBottom: max - top }, nowMs());
      }
      return travel.deferFollow();
    }
    function measure(): void {
      let metrics = readScrollMetrics(clip);
      const max = Math.max(0, metrics.scrollHeight - metrics.clientHeight);
      if (settledFollowing && attributedTop !== max && !pendingTravel(metrics.scrollTop, max)) {
        travel?.clear();
        travel = undefined;
        if (max !== metrics.scrollTop) {
          shiftWithContent(clip, max - metrics.scrollTop);
          metrics = atScrollTop(metrics, clip.scrollTop);
        }
        notePlacement(metrics.scrollTop);
      }
      processClipGeometry(metrics);
    }
    const geometry = life.observe(new ResizeObserver(measure), clip);
    life.observe(geometry, clipContent(clip));

    // A resize can arrive between input and native movement. Relinquish
    // follow on upward input even when the first scroll is still pending.
    function input(delta: number, nested = false): void {
      if (delta === 0) return;
      if (!nested && delta < 0 && settledFollowing && clip.scrollHeight > clip.clientHeight) {
        settledFollowing = false;
        travel?.clear();
        travel = undefined;
      }
      armPaging();
    }

    const opts = { passive: true } as const;
    let wheel: ScrollGesture | undefined;
    life.listen(clip, 'wheel', (e) => {
      if (e.ctrlKey) {
        // Zoom invalidates the previous placement.
        if (settledFollowing) notePlacement(null);
      } else if (e.deltaY !== 0) {
        wheel ??= new ScrollGesture('wheel');
        input(e.deltaY, wheel.routesToChild(e.target, clip, e.deltaY, nowMs()));
      }
    }, opts);
    let finger: TouchDrag | undefined;
    let drag: ScrollGesture | undefined;
    life.listen(clip, 'touchstart', (e) => {
      drag?.reset();
      finger ??= new TouchDrag();
      finger.reset(e.touches[0]);
    }, opts);
    life.listen(clip, 'touchmove', (e) => {
      const dy = finger?.move(e.touches[0]);
      if (!dy || dy === 'horizontal') return;
      drag ??= new ScrollGesture('touch');
      input(-dy, drag.routesToChild(e.target, clip, -dy, nowMs()));
    }, opts);
    life.listen(clip, 'keydown', (e) => input(navigationKeyScrollDelta(e, clip)));
    life.listen(clip, 'pointerdown', () => { pagingArmed = true; }, opts);
  }

  function onClipScroll(event: Event): void {
    const clip = clipEl;
    if (!clip) return;
    const top = observedScrollTopFromEvent(event) ?? clip.scrollTop;
    const travel = dragOwner === null && observedTop !== null ? top - observedTop : 0;
    observedTop = top;
    if (!pagingArmed) return;
    recordReaderPosition(clip, top);
    layout.noteScroll(top, travel);
  }

  function recordReaderPosition(clip: HTMLElement, scrollTop: number): void {
    const metrics = {
      scrollTop,
      scrollHeight: clip.scrollHeight,
      clientHeight: clip.clientHeight,
    };
    attributedTop = scrollTop;
    fadedTop = metrics.scrollTop > FADE_EPSILON_PX;
    if (!stick && dragOwner === null) settledFollowing = activityRunAtBottom(metrics);
    saveInnerScroll(metrics);
    const logical = atScrollTop(metrics, scrollTop - layout.origin);
    if (activityRunShouldMountEarlier(logical, hiddenEarlier)) void mountEarlier();
  }

  // Keep one writer for the whole gesture. Closing prose can displace a
  // run between pointer capture and the next move, or disappear again.
  let dragOwner = $state<'controller' | 'settle' | null>(null);
  const scrollbarControl: OverlayScrollbarControl = {
    geometry: scrollbarGeometry,
    restoreRange: layout.settle,
    get following() {
      return stick ? stick.overlayScrollbarControl.following : settledFollowing && !pagingArmed;
    },
    begin() {
      dragOwner = stick ? 'controller' : 'settle';
      if (stick) stick.overlayScrollbarControl.begin();
      else {
        settledFollowing = false;
        armPaging();
      }
    },
    scrollTo(top) {
      if (stick) stick.overlayScrollbarControl.scrollTo(top);
      else if (clipEl) clipEl.scrollTop = top;
    },
    end(atBottom) {
      dragOwner = null;
      if (stick) stick.overlayScrollbarControl.end(atBottom);
      else settledFollowing = atBottom;
    },
  };

  // Selection can pause a glide indefinitely. Retire on the spring's own
  // completion or cancellation, without polling on every animation frame.
  let wantsController = $derived(dragOwner !== null
    ? dragOwner === 'controller'
    : isTail || (stick?.autoScrollInFlight() ?? false));

  function attachClip(clip: HTMLElement): () => void {
    const controller = wantsController ? createStick() : null;
    const life = createLifetime();
    stick = controller;
    if (controller) {
      controller.attach(clip, clipContent(clip));
      if (!settledFollowing) controller.stopFollowing();
    } else {
      attachSettledClip(clip, life);
    }
    return () => {
      life.dispose();
      saveInnerScroll(readScrollMetrics(clip));
      if (controller) {
        settledFollowing = controller.owner === 'following';
        controller.detach();
      }
      stick = null;
    };
  }

  function processClipGeometry(metrics: ScrollMetrics): void {
    const clip = clipEl;
    if (!clip) return;
    const max = Math.max(0, metrics.scrollHeight - metrics.clientHeight);
    if (pendingRestoreTop !== null && max > 0) {
      readAt(clip, Math.min(pendingRestoreTop, max));
      metrics = atScrollTop(metrics, clip.scrollTop);
      notePlacement(metrics.scrollTop);
      if (max >= pendingRestoreTop) pendingRestoreTop = null;
    }
    fadedTop = metrics.scrollTop > FADE_EPSILON_PX;
    scrollbarGeometry.update(metrics);
  }

  // A sliding window can replace its first row with an equally tall last
  // row. Hold the new head across the flush, then let the spring follow
  // the append even though the total height stayed constant.
  let headAdvance: ActivityRunHead | null = null;
  let headSeen: string | null = null;

  $effect.pre(() => {
    const key = mountedHeadKey;
    const previous = headSeen;
    headSeen = key;
    headAdvance = null;
    const clip = measuredClip;
    if (!clip || previous === null || key === null || key === previous) return;
    headAdvance = captureActivityRunHead(clip, key);
  });

  // The markup passes the head row's key, not the node: a new key re-creates
  // this attachment, so it runs on the same flush as the measurement above
  // and on no other.
  function holdHeadRow(_headKey: string | null): Attachment<HTMLElement> {
    return (clip) => holdAdvancedHead(clip);
  }

  function holdAdvancedHead(clip: HTMLElement): void {
    const advance = headAdvance;
    headAdvance = null;
    if (!advance) return;
    const metrics = readScrollMetrics(clip);
    const shift = activityRunHeadShift(clip, advance, metrics);
    if (shift === null) return;
    shiftRows(clip, metrics, shift);
    stick?.markStructuralContentPending();
    stick?.observe('live-content');
  }

  // A jump takes precedence over both a saved position and a head shift.
  function focusRequestedRow(_revision: number): Attachment<HTMLElement> {
    return (clip) => scrollToRequestedRow(clip);
  }

  function scrollToRequestedRow(clip: HTMLElement): void {
    const request = pane.activityRuns.takeFocus(runId);
    if (!request) return;
    const row = activityRunRowIndexOfItem(run, request.itemId);
    // The item left the run between the request and this flush (a live-window
    // prune). Nothing to scroll to; the outer jump still put the run on
    // screen.
    if (row < run.mountedFrom || row >= run.mountedFrom + run.mountedRows) return;
    const el = activityRunChildElement(clip, row);
    if (!el) return;
    readAt(clip, () => request.relocated || !activityRunRowFullyVisible(clip, el)
      ? activityRunCenteredScrollTop(clip, el)
      : null);
    savePlacement(readScrollMetrics(clip));
  }

  // Whether the window follows the run's tail is a question about the READER,
  // so it is answered here, where the controller that tracks them lives.
  //
  // A tail-following window drops one head row for every row appended — an
  // implicit head trim. Under a reader who has scrolled up inside the clip
  // that is exactly wrong: the rows they are reading slide up by a row height
  // per append, and the one they were reading eventually unmounts from under
  // them. So while the controller is escaped the window pins to its own head
  // row, and new activity collects behind an "N later" boundary instead.
  //
  // Both directions are load-bearing. A pin left behind after the reader
  // returns to the bottom would strand a still-streaming run behind that
  // boundary, so returning releases it and the run resumes
  // following. A component's effects run after its attachments, so a jump
  // (which escapes deliberately) has stated its intent before this reads it.
  //
  // Historical runs have no controller and no tail to follow; they never
  // slide, so there is nothing here for them to do.
  $effect(() => {
    // A controller exists only for a mounted clip (the `{#if !collapsed}`
    // drops both together), so its presence already says the run has rows
    // to pin — a collapse check on top of it would be a second copy of the
    // same fact.
    const controller = stick;
    if (!controller) return;
    // Deliberately RAW prop reads (no $derived cutoff, unlike the effects
    // above): this effect is a per-pass reconciler, not an edge detector. A
    // registry write can RELEASE the pin without the head moving — a "N
    // later" grow that reaches the run's last row stores `startItemId: null`
    // (tail mode) — and the escaped reader's pin must be re-asserted on the
    // projection pass that follows. A head-id cutoff skipped exactly that
    // wake and let the next append slide the window (the regression test
    // "holds the jumped-to window while activity arrives" catches it).
    // setWindowAnchor's own value guard keeps the per-pass call cheap.
    const head = run.children[run.mountedFrom];
    pane.activityRuns.setWindowAnchor(
      run.runId,
      controller.owner !== 'following' && head ? timelineNodeItemId(head) : null,
    );
  });

  // No head TRIM, deliberately: the slice above is a window, not a high-water
  // mark, so a run that streams to 500 rows still mounts `mountedRows` of
  // them and growth cannot accumulate DOM on its own. Dropping a chunk the
  // user explicitly asked for would revert an explicit action — a short run
  // whose boundary is visible without scrolling would flash the rows in and
  // drop them in the same frame. What they asked for stays until the run
  // unmounts.
</script>

<div
  class="relative"
  data-testid="activity-run"
  data-rail="true"
  data-run-id={run.runId}
  data-collapsed={collapsed ? 'true' : 'false'}
  data-live={isLive ? 'true' : 'false'}
>
  <!-- Always, in both states. The run's summary is also its visible collapse
       control, so expanding cannot remove the thing the reader just clicked;
       and because the header never moves, a run collapsing off-screen changes
       nothing the engine's anchoring has to guess about.

       pl-[8.5px] centres the 12px chevron on the rail border below (drawn at
       14px + 1px wide): the header sits OUTSIDE the rail, its chevron marking
       the line's x, so collapsing reads as the rail folding up into its
       control. Padding rather than margin — the header is w-full, and a
       margin would push it past the row's box. -->
  <ActivityRunHeader
    {pane}
    {run}
    {clipId}
    expanded={!collapsed}
    onToggle={toggle}
    class={cutThrough ? `pl-[8.5px] ${PENDING_CUT_DIM_CLASS}` : 'pl-[8.5px]'}
  />
  {#if !collapsed}
    <!-- Rail offsets match what the per-row wrapper used to apply:
         ml-[14px] places the border 14px into the row column (under the
         chevron gutter) and pl-[18px] shifts the rows past the icon and
         label gutters. Applying them once here rather than per row is what
         makes the border one continuous line instead of N abutting ones —
         and wrapping only the clip is what keeps the header from sitting
         behind a second edge. -->
    <div class="relative ml-[14px] border-l border-border-subtle pl-[18px]">
      <!-- A second collapse target on the rail: a hit strip straddling the
           border, in the gutter where no content sits. Absolutely positioned so
           it consumes no width and cannot shift the row; it folds with the clip,
           because a collapsed run has no edge left to click — the header is the
           whole run then.

           Pointer-only, deliberately. It duplicates the header above, and an
           invisible duplicate is worth having for the mouse (the block of rows
           reads as one thing, so clicking its edge should fold it) and worth
           hiding from everything else: a keyboard user would land a focus ring
           on a transparent 16px strip, and a screen reader would hear the run's
           state announced twice from two buttons naming one region.
           `aria-hidden` with `tabindex="-1"` rather than either alone — hiding
           a focusable element is its own defect. The header is the accessible
           control, and it is always there. -->
      <button
        type="button"
        class="absolute inset-y-0 -left-2 w-4 cursor-pointer bg-transparent"
        onclick={toggle}
        tabindex="-1"
        aria-hidden="true"
        data-testid="activity-run-rail"
      ></button>

      <!-- Clip host. Exists so the overlay bar has a box exactly the clip's
           height to hang beside: measured against the run instead, it would
           span the header too and put the thumb at the wrong offset. -->
      <div class="relative">
        <!-- overflow-x is hidden on purpose: a wide preview inside a tool row
             must not raise a horizontal bar at run level, which would consume
             HEIGHT and shift every row below. overscroll-behavior stays auto —
             chaining out at the inner edge is wanted, and gesture correctness
             comes from attribution (utils/scroll/wheelAttribution.ts), not
             from blocking the chain. -->
        <div
          bind:this={clipEl}
          id={clipId}
          class="activity-run-clip pane-scroll-surface overflow-y-auto overflow-x-hidden [overflow-anchor:none]"
          style={`max-height:${ACTIVITY_RUN_CAP_CSS}`}
          use:nestedScroll
          {@attach mountClip}
          {@attach observeExpansion(mountedWindowKey)}
          {@attach attachClip}
          {@attach holdHeadRow(mountedHeadKey)}
          {@attach focusRequestedRow(pane.activityRuns.revision)}
          onscroll={onClipScroll}
          data-testid="activity-run-clip"
          data-scroll-owner={stick ? 'controller' : 'settle'}
        >
          <div>
            {#if hiddenEarlier > 0}
              <ActivityRunBoundary
                count={hiddenEarlier}
                edge="earlier"
                pending={fetchingEarlier}
                onclick={() => {
                  stick?.beginReaderLayout();
                  void mountEarlier();
                }}
              />
            {/if}
            <!-- The wrapper carries the row's index because that is the only
                 handle a jump has on a non-leaf row: only leaves emit
                 `data-item-id`, and a hit inside a subagent card resolves to
                 the card. It carries the node key for the head compensation,
                 which needs the row across a flush that re-indexes it. A
                 plain div, so row margins keep collapsing exactly as they
                 did when these rows were the virtualizer's own. -->
            {#each mountedChildren as child, i (timelineNodeKey(child))}
              <div
                data-run-child={mountedFrom + i}
                data-run-key={timelineNodeKey(child)}
                class={cutThrough && pendingCut?.isCut(child) ? PENDING_CUT_DIM_CLASS : undefined}
                data-pending-cut={cutThrough && pendingCut?.isCut(child) ? 'true' : undefined}
              >
                {@render renderNode(child, depth)}
              </div>
            {/each}
            {#if hiddenLater > 0}
              <ActivityRunBoundary
                count={hiddenLater}
                edge="later"
                pending={fetchingLater}
                onclick={mountLater}
              />
            {/if}
          </div>
        </div>
        <!-- Top fade, the run's own copy of the conversation's: rows dissolve
             as they rise out of the clip instead of being cut by a hard edge.
             Same gradient OVERLAY technique for the same reason — a mask on the
             clip rasterizes a full clip-sized texture on every streaming
             repaint, while this is a strip that paints once (see
             MessageTimeline's TOP_FADE_PX). Paint-only either way: no effect on
             scrollHeight/clientHeight/scrollTop and no content-RO traffic, so
             it stays clear of the controller.

             Shorter than the conversation's 32px — a run shows a handful of
             rows, and a third of one is enough to read as a dissolve without
             dimming the row behind it. It needs no scrollbar-safe inset:
             `right-0` is the clip's own right edge, and the overlay bar hangs
             outside it.

             It starts ONE PIXEL ABOVE the clip. The clip's top lands on a
             fractional y (row heights above it are LayoutUnit sums), and the
             browser clips its content to device-pixel coverage while this
             strip is antialiased at the fractional edge — so the content's first
             pixel row showed through above the gradient, unfaded: a bright
             1px slit of glyph bottoms that strobed as rows glided under it
             (2026-08-22, "the top pixel is not in the fade"). Presentation
             varied with browser layer state, so the strip covers the row
             regardless of that state. Nothing clips
             the strip — the overflow-hidden wrapper that used to bound it
             was the same antialiased fractional edge and cut the extra row
             back off. It needs no bound: the shortest run, one tool row, is
             already taller than the strip (pinned in
             activityRunScroll.browser.test.ts).

             The fade SNAPS in and out — no transition-opacity. It flips in
             the same commit as expand (the clip mounts scrolled to its tail),
             and a transition starting there licenses the compositor to
             present before the toggle's re-raster finishes (see the timeline
             transition kill rule in app.css). -->
        <div
          aria-hidden="true"
          class="scroll-top-fade right-0"
          class:opacity-0={!fadedTop}
          style="--scroll-top-fade-depth:24px"
          data-testid="activity-run-top-fade"
          data-faded={fadedTop ? 'true' : 'false'}
        ></div>
        <OverlayScrollbar
          target={clipEl}
          ariaLabel="Scroll activity run"
          control={scrollbarControl}
        />
      </div>
    </div>
  {/if}
</div>
