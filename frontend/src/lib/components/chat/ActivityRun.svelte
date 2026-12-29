<script lang="ts">
  // The registry decides which runs have a clip. Only the revealed tail
  // needs a spring. A displaced clip keeps its owner through any unfinished
  // chase or scrollbar drag, then uses the settled clip's layout observer.

  import type { Snippet } from 'svelte';
  import type { Attachment } from 'svelte/attachments';
  import { getContext, tick, untrack } from 'svelte';
  import type {
    PaneSession,
    RevealRead,
    ScrollHost,
    TimelineSource,
  } from '../../stores/threadPaneRoles';
  import type { ActivityRunChild, ActivityRunNode } from '../../utils/subagentGrouping';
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
    activityRunRowFullyVisible,
    activityRunShouldMountEarlier,
    observeActivityRunExpansion,
  } from '../../utils/activityRunClip';
  import { atScrollTop, readScrollMetrics, ScrollbarGeometry, wheelDeltaPx, type ScrollMetrics } from '../../utils/scroll/overlayScrollbar';
  import { placeScrollTop, shiftWithContent } from '../../utils/scroll/ledger';
  import { createMeasuredScrollLayout } from '../../utils/scroll/layout';
  import { chatRowDomId } from '../../utils/chatDomIds';
  import { nestedScroll } from '../../utils/scroll/wheelAttribution';
  import {
    createUseStickToBottomController,
    type UseStickToBottomController,
  } from '../../utils/scroll/index.svelte';
  import { navigationKeyScrollDelta, ScrollGesture, TouchDrag, UnclaimedTravel } from '../../utils/scroll/readerInput';
  import type { OverlayScrollbarControl } from '../../utils/scroll/types';
  import { createLifetime, type Lifetime } from '../../utils/lifetime';
  import { installTimelineReconnect } from './timelineReconnect';
  import { nowMs } from '../../utils/clock';
  import OverlayScrollbar from '../shared/OverlayScrollbar.svelte';
  import ActivityRunBoundary from './ActivityRunBoundary.svelte';
  import ActivityRunHeader from './ActivityRunHeader.svelte';
  import { PENDING_CUT_DIM_CLASS, PENDING_CUT_ROWS_CONTEXT, type PendingCutRows } from './pendingCutRows';
  import { activityRunWindowRows } from '../../stores/activityRunPrefs.svelte';

  let {
    pane,
    run,
    live,
    atTail,
    renderNode,
  }: {
    pane: PaneSession & RevealRead & ScrollHost & TimelineSource;
    run: ActivityRunNode;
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
    renderNode: Snippet<[ActivityRunChild]>;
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

  $effect(() => {
    const controller = stick;
    const threadId = pane.threadId;
    if (!controller || !threadId) return;
    return untrack(() => installTimelineReconnect({
      pane: {
        get threadId() { return pane.threadId; },
        get thread() { return pane.thread; },
        get timelineRevision() { return pane.timelineRevision; },
      },
      threadId,
      stick: controller,
    }));
  });

  function createStick(): UseStickToBottomController {
    return createUseStickToBottomController({
      lastLiveContentAt: () => isTail ? pane.lastLiveContentAt : undefined,
      onElementGeometry: processClipGeometry,
      onElementScroll: onClipScroll,
      onScrollTopWritten: (top, kind) => {
        if (kind !== 'reader') notePlacement(top);
        fadedTop = top > FADE_EPSILON_PX;
      },
      onAttributedReaderInput: ({ direction }) => armPaging(direction),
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
  // fetches before it grows (`mountChunk`).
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

  // Both buttons and the scroll triggers change one window. A second
  // change during a fetch or prepend measurement would invalidate it.
  type Edge = 'earlier' | 'later';
  let page = $state.raw<{ edge: Edge; fetching: boolean } | null>(null);

  // Expanding a collapsed 1-shipped historical run fills the rest of its
  // initial window (`activityRunWindowRows`) automatically via the existing
  // earlier-member fetch path. The newest anchor row is already mounted, and
  // if the fetch fails the "Show N earlier" boundary remains as the retry UI.
  let autoExpandedRunId = '';
  async function autoFillInitialWindow(clip: HTMLDivElement): Promise<void> {
    const needed = activityRunWindowRows() - run.children.length;
    if (page || needed <= 0 || run.unshippedBefore <= 0) return;
    const request = { edge: 'earlier' as const, fetching: true };
    page = request;
    try {
      const id = runId;
      const live = () => page === request && runId === id && !collapsed;
      const beforeHeight = clip.scrollHeight;
      const held = await pane.activityRuns.fetchMembers(id, {
        direction: 'before',
        limit: needed,
        live,
        automatic: true,
      });
      await tick();
      if (!live() || held.length === 0 || clip !== clipEl) return;
      const metrics = readScrollMetrics(clip);
      shiftRows(clip, metrics, Math.max(0, metrics.scrollHeight - beforeHeight));
    } finally {
      if (page === request) page = null;
    }
  }

  function autoFillOnOpen(clip: HTMLDivElement): () => void {
    // Untrack all reactive reads so this attachment fires strictly once when
    // the clip mounts on expand (never re-arming on later projection passes)
    // and resets only when the clip unmounts on collapse.
    untrack(() => {
      const needed = activityRunWindowRows() - run.children.length;
      if (needed > 0 && run.unshippedBefore > 0 && autoExpandedRunId !== runId && !page) {
        autoExpandedRunId = runId;
        void autoFillInitialWindow(clip);
      }
    });
    return () => {
      autoExpandedRunId = '';
    };
  }

  async function mountChunk(edge: Edge): Promise<void> {
    const clip = clipEl;
    const earlier = edge === 'earlier';
    if (!clip || page || (earlier ? hiddenEarlier : hiddenLater) <= 0) return;
    const loaded = earlier ? run.mountedFrom : run.children.length - run.mountedFrom - run.mountedRows;
    const unshipped = earlier ? run.unshippedBefore : run.unshippedAfter;
    const limit = ACTIVITY_RUN_CHUNK_ROWS - loaded;
    const request = { edge, fetching: limit > 0 && unshipped > 0 };
    page = request;
    if (!earlier && paging) paging = 'reader';
    try {
      const id = runId;
      const head = mountedHeadKey;
      // A live append can advance a following window during an earlier
      // read. Only the later edge grows from a fixed head.
      const live = () => page === request && runId === id && (earlier || mountedHeadKey === head);
      if (!earlier) {
        // The next rows land below the loaded span. Keep the current head
        // through the fetch and grow, even if input reaches the old bottom.
        stopFollowing();
        const first = run.children[run.mountedFrom];
        if (first) pane.activityRuns.setWindowAnchor(id, timelineNodeItemId(first));
      }
      if (request.fetching) {
        const held = await pane.activityRuns.fetchMembers(id, {
          direction: earlier ? 'before' : 'after',
          limit,
          live,
        });
        // A failed read still leaves any locally available rows to show.
        await tick();
        if (!live() || (!held.length && !loaded)) return;
      }
      if (!earlier) {
        pane.activityRuns.setMountWindow(id, activityRunWindowGrownNewer(run));
        await tick();
        return;
      }
      // Read after the fetch so the measurement includes any intervening
      // travel. Only the rows prepended above the reader need compensation.
      const beforeHeight = clip.scrollHeight;
      pane.activityRuns.setMountWindow(id, activityRunWindowGrownOlder(run));
      await tick();
      if (clip !== clipEl) return;
      const metrics = readScrollMetrics(clip);
      shiftRows(clip, metrics, Math.max(0, metrics.scrollHeight - beforeHeight));
    } finally {
      if (page === request) page = null;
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
      page = null;
      detach();
      measuredClip = undefined;
      scrollbarGeometry.update(null);
    };
  }

  const FADE_EPSILON_PX = 1;
  let fadedTop = $state(false);
  // The tail owns the only spring. Other clips retain just the intent
  // needed to follow late payloads or hold a reading position.
  let settledFollowing = false;
  let pendingRestoreTop: number | null = null;
  // Keep the last placement until input claims the move, even if the
  // driver changes. Layout still observes scrolls before paging arms.
  let attributedTop: number | null = null;
  let paging: Edge | 'reader' | null = null;
  function notePlacement(top: number | null): void {
    attributedTop = top;
    layout.place(top);
    paging = null;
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
    // Clearing a held margin changes the range without resizing either box.
    scrollbarGeometry.update(metrics);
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
      placeScrollTop(clip, top);
    }
  }

  // A loaded live tail catches up through the controller. Otherwise
  // only a new downward request can spend another chunk.
  function needsLaterPage(): boolean {
    return hiddenLater > 0 && (!isLive || run.unshippedAfter > 0);
  }

  function armPaging(direction = 0, nested = false): void {
    pendingRestoreTop = null;
    const first = !paging;
    if (direction <= 0) paging = 'earlier';
    else paging = !nested && !page && needsLaterPage() ? 'later' : 'reader';
    const clip = clipEl;
    if (!clip) return;
    if (paging === 'later') {
      if (clip.scrollHeight <= clip.clientHeight) paging = 'reader';
      else if (stick) {
        // Let the controller judge this gesture, including a rebound or
        // a fractional clamp that produces no scroll event.
        if (stick.owner === 'following') stick.stopFollowing();
      } else if (activityRunAtBottom(clip)) void mountChunk('later');
    }
    if (first && attributedTop !== null) {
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

    // Native travel can still be pending when a trackpad rebounds at
    // the clamp. As on the live controller, count the outstanding pixels
    // until the browser moves or a downward request offsets them.
    let pendingUp = 0;
    function input(delta: number, nested = false): void {
      if (delta === 0) return;
      if (!nested) {
        pendingUp = Math.max(0, pendingUp - delta);
        if (delta > 0 && pendingUp > 0) return;
      }
      if (!nested && delta < 0 && settledFollowing && clip.scrollHeight > clip.clientHeight) {
        settledFollowing = false;
        travel?.clear();
        travel = undefined;
      }
      armPaging(delta, nested);
    }

    const opts = { passive: true } as const;
    let wheel: ScrollGesture | undefined;
    life.listen(clip, 'wheel', (e) => {
      if (e.ctrlKey) {
        // Zoom invalidates the previous placement.
        if (settledFollowing) notePlacement(null);
      } else if (e.deltaY !== 0) {
        wheel ??= new ScrollGesture('wheel');
        const now = nowMs();
        if (!wheel.onSurface(now)) pendingUp = 0;
        const delta = wheelDeltaPx(e.deltaY, e.deltaMode, e.deltaMode === 2 ? clip.clientHeight : 0);
        input(delta, wheel.routesToChild(e.target, clip, delta, now));
      }
    }, opts);
    let finger: TouchDrag | undefined;
    let drag: ScrollGesture | undefined;
    life.listen(clip, 'touchstart', (e) => {
      pendingUp = 0;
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
    life.listen(clip, 'keydown', (e) => {
      const delta = navigationKeyScrollDelta(e, clip);
      if (delta) {
        pendingUp = 0;
        input(delta);
      }
    });
    life.listen(clip, 'pointerdown', () => { paging = 'earlier'; }, opts);
    life.listen(clip, 'scroll', () => {
      pendingUp = 0;
      onClipScroll(clip.scrollTop);
    }, opts);
  }

  function onClipScroll(top: number): void {
    scrollbarGeometry.handleScroll(top);
    if (!paging || dragOwner !== null) layout.place(top);
    if (paging) layout.handleScroll(top, publishClipScroll);
  }

  function publishClipScroll(top: number): void {
    if (clipEl) recordReaderPosition(clipEl, top);
  }

  function recordReaderPosition(clip: HTMLElement, scrollTop: number): void {
    const metrics = {
      scrollTop,
      scrollHeight: clip.scrollHeight,
      clientHeight: clip.clientHeight,
    };
    const down = attributedTop === null || scrollTop > attributedTop;
    attributedTop = scrollTop;
    fadedTop = metrics.scrollTop > FADE_EPSILON_PX;
    if (!stick && dragOwner === null) settledFollowing = !hiddenLater && activityRunAtBottom(metrics);
    saveInnerScroll(metrics);
    const logical = atScrollTop(metrics, scrollTop - layout.origin);
    if (!stick && paging === 'later' && down && needsLaterPage() && activityRunAtBottom(metrics)) {
      void mountChunk('later');
    } else if (paging === 'earlier' && activityRunShouldMountEarlier(logical, hiddenEarlier)) {
      void mountChunk('earlier');
    }
  }

  // Keep one writer for the whole gesture. Closing prose can displace a
  // run between pointer capture and the next move, or disappear again.
  let dragOwner = $state<'controller' | 'settle' | null>(null);
  const scrollbarControl: OverlayScrollbarControl = {
    geometry: scrollbarGeometry,
    restoreRange: layout.settle,
    get following() {
      return stick ? stick.overlayScrollbarControl.following : settledFollowing && !paging;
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
      else if (clipEl) placeScrollTop(clipEl, top);
    },
    end(atBottom) {
      dragOwner = null;
      if (stick) stick.overlayScrollbarControl.end(atBottom);
      else settledFollowing = atBottom && !hiddenLater;
      if (atBottom && needsLaterPage()) void mountChunk('later');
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
  let headAdvance: { row: HTMLElement; offset: number } | undefined;

  function offsetInClip(clip: HTMLElement, row: HTMLElement): number {
    return row.getBoundingClientRect().top - clip.getBoundingClientRect().top;
  }

  $effect.pre(() => {
    const key = mountedHeadKey;
    const clip = measuredClip;
    const row = clip && key ? clip.querySelector<HTMLElement>(`[data-run-key="${CSS.escape(key)}"]`) : null;
    headAdvance = clip && row ? { row, offset: offsetInClip(clip, row) } : undefined;
  });

  // Keep both reads in the same flush. WebKit can clamp to the range
  // after removing the old head but before laying out the new tail.
  // The surviving row already reflects that movement.
  function holdHeadRow(_headKey: string | null): Attachment<HTMLElement> {
    return (clip) => holdAdvancedHead(clip);
  }

  function holdAdvancedHead(clip: HTMLElement): void {
    const advance = headAdvance;
    headAdvance = undefined;
    if (!advance || !clip.contains(advance.row)) return;
    const shift = offsetInClip(clip, advance.row) - advance.offset;
    shiftRows(clip, readScrollMetrics(clip), shift);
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
    page = null;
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

  // Pin the head while reading so a live append cannot trim a visible
  // row. Check each projection because a grow can clear the anchor without
  // moving the head. setWindowAnchor ignores an unchanged value.
  $effect(() => {
    const controller = stick;
    if (!controller) return;
    // Only the controller can prove arrival. A page holds the old
    // bottom until the new rows reach the DOM.
    if (controller.owner === 'following') {
      if (page?.edge === 'later') controller.stopFollowing();
      else if (paging === 'later' && needsLaterPage()) untrack(() => void mountChunk('later'));
    }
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
          {@attach observeActivityRunExpansion}
          {@attach attachClip}
          {@attach autoFillOnOpen}
          {@attach holdHeadRow(mountedHeadKey)}
          {@attach focusRequestedRow(pane.activityRuns.revision)}
          data-testid="activity-run-clip"
          data-scroll-owner={stick ? 'controller' : 'settle'}
        >
          <!-- The outer box owns the range. The inner box measures the
               natural height including the first and last row margins. -->
          <div>
            <div class="flow-root">
              {#if hiddenEarlier > 0}
                <ActivityRunBoundary
                  count={hiddenEarlier}
                  edge="earlier"
                  pending={page?.fetching && page.edge === 'earlier'}
                  onclick={() => {
                    stick?.beginReaderLayout();
                    void mountChunk('earlier');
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
                  {@render renderNode(child)}
                </div>
              {/each}
              {#if hiddenLater > 0}
                <ActivityRunBoundary
                  count={hiddenLater}
                  edge="later"
                  pending={page?.fetching && page.edge === 'later'}
                  onclick={() => void mountChunk('later')}
                />
              {/if}
            </div>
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
