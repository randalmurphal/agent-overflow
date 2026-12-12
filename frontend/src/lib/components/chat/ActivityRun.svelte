<script lang="ts">
  // One maximal run of consecutive activity rows (tool calls, completions,
  // thinking, and the group containers that sit on the same rail), rendered
  // as a single timeline row.
  //
  // A header line that is always there, and under it a height-capped clip
  // that comes and goes. Expanded, the clip scrolls in place — a run shorter
  // than the cap renders exactly as it did before this component existed,
  // which is why no row-count threshold is needed. Collapsed, the header is
  // all that is left.
  //
  // Under `activityRunLiveDefault: 'expanded'`, a live run keeps its clip
  // while working and after settling until the timeline's gate collapses it
  // off-screen (timelineActivityRunAutoCollapse.ts). Under `'collapsed'`, even
  // live runs render header-only unless opened explicitly. Both are the
  // registry's resolution (`collapsedFor`), so `run.collapsed` is the whole
  // answer here: this component renders presence, it never decides it.
  //
  // The rail belongs to the run, not to its rows: one continuous border for
  // the block of rows, doubling as a second, larger collapse target. Per-row
  // borders would draw the same line but could not be clicked as one thing.
  // It spans the CLIP only — the header is the run's own boundary, and a
  // line beside it doubled that edge; instead the header's chevron sits
  // centred on the rail's x, reading as the line folded into its control.
  //
  // Only the run holding the revealed tail (`atTail`) gets a scroll
  // controller. Historical runs never chase, so they need no ResizeObserver,
  // no intent listeners, no warm gate, and no composited layer — a
  // controller each would tax every run in the buffer for physics only one
  // of them can use.

  import type { Snippet } from 'svelte';
  import type { Attachment } from 'svelte/attachments';
  import { getContext, tick, untrack } from 'svelte';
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
    activityRunKeyedRow,
    activityRunRowFullyVisible,
    activityRunRowViewportTop,
    activityRunScrollTopHoldingRow,
    activityRunShouldMountEarlier,
    observeActivityRunExpansion,
  } from '../../utils/activityRunClip';
  import { readScrollMetrics, type ScrollMetrics } from '../../utils/scroll/overlayScrollbar';
  import { createAnimationFrameBatcher } from '../../utils/animationFrameBatcher';
  import { createContentGeometryNotifier } from '../../utils/scroll/contentGeometryNotifier';
  import { chatRowDomId } from '../../utils/chatDomIds';
  import { nestedScroll } from '../../utils/scroll/wheelAttribution';
  import {
    createUseStickToBottomController,
    type UseStickToBottomController,
  } from '../../utils/scroll/index.svelte';
  import { navigationKeyScrollDelta } from '../../utils/scroll/intent';
  import type { ScrollWriteKind } from '../../utils/scroll/types';
  import { createLifetime } from '../../utils/lifetime';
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
  const scrollbarGeometry = createContentGeometryNotifier();

  // The run's identity as a PRIMITIVE. Every projection pass hands this
  // component a fresh node object, so an effect that reads `run.runId`
  // subscribes to the whole prop and re-runs on every appended row. For the
  // controller effect below that would mean tearing down and rebuilding the
  // spring, its observers, and its warm gate on every streamed activity row —
  // exactly the mid-turn controller churn the registry's stable `runId` exists
  // to prevent. A derived primitive recomputes but does not propagate while
  // its value is unchanged, so the effect sees the identity without the churn.
  let runId = $derived(run.runId);

  // The same treatment, for the same reason, on the two facts the effects
  // below branch on. Both arrive as plain reads of a prop the projection
  // replaces on every streamed row — `run.collapsed` off a fresh node object,
  // and `live` as a pass-through of one — so an effect reading either directly
  // re-runs every pass even though neither has changed. That was measurable,
  // not theoretical: it tore the controller down and rebuilt it mid-gesture,
  // dropping the arming that tells the run a reader is the one scrolling it.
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

  // Built only for the tail run, with retirement after its final chase —
  // a settled run that a later node displaces has no use for a spring, and a
  // controller per run in the buffer would be a spring, an observer set, and
  // intent listeners each for physics only one of them can use.
  //
  // TAIL-ness, not liveness, on purpose — the same rule collapse resolution
  // follows, for the same reason. `live` ends the moment closing prose
  // arrives on the wire behind the reveal gate, which is mid-stream from
  // where the reader sits: the thinking tail is still growing, the spring is
  // still chasing it, and tearing the controller down there cancels the
  // glide where it stands. The geometry owner below then snaps the whole
  // remaining distance in one frame on the next delta — the in-run jump the
  // scrollbar witnessed (2026-08-19; its thumb shows on exactly the writes
  // the departed controller can no longer claim). Tail-ness ends when the
  // reader can SEE the displacing node. Any remaining inner chase finishes
  // before ownership passes to the historical geometry handler.
  //
  // Same factory, spring constants, and scrollTop-only motion as the main pane,
  // so a streaming run feels identical to a streaming thread. It NEVER
  // calls `pane.attachScrollController`: that slot is single-occupancy and
  // belongs to the timeline.
  //
  // `externalContentGeometry` is deliberately unset. There is no
  // virtualizer inside a run, so the controller's own contentEl
  // ResizeObserver is the right geometry source; the timeline leaves it
  // set because its engine reports
  // geometry the RO would otherwise have to re-derive.
  //
  // `$state.raw` because the controller is compared by identity: a plain
  // `$state` proxies the object it holds, so `stick === controller` in the
  // teardown below was permanently false and the slot was never cleared.
  // Nothing here wants deep reactivity over a controller — its own state is
  // already reactive from the inside. The pane's own controller slot
  // (`thread.svelte.ts`) is `raw` for exactly this reason; it had the same
  // defect, found by the Svelte proxy-equality warning this suite emitted.
  let stick = $state.raw<UseStickToBottomController | null>(null);

  function createStick(): UseStickToBottomController {
    return createUseStickToBottomController({
      cacheObservedBottomTarget: true,
      liveContentActive: () =>
        isTail && isLiveContentActive(
          nowMs(),
          pane.lastLiveContentAt,
          LIVE_CONTENT_ACTIVE_HOLD_MS,
        ),
      onContentGeometryProcessed: (_scrollable, metrics) => processClipGeometry(false, metrics),
      // Every controller write states the fade from the written value, so
      // the scroll event it fires needs no geometry read (`onClipScroll`
      // skips non-reader frames entirely).
      onScrollTopWritten: syncPositionFromWrittenTop,
      onAttributedReaderInput: () => {
        armReaderScroll();
      },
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
      const beforeTop = clip.scrollTop;

      pane.activityRuns.setMountWindow(run.runId, activityRunWindowGrownOlder(run));
      await tick();

      // Manual prepend compensation. WebKit has no `overflow-anchor`, so
      // rows added ABOVE the viewport would otherwise push the reading
      // position down by exactly their height. Route through the controller's
      // relative shift when live so ledger state and momentum stay coherent.
      const grew = clip.scrollHeight - beforeHeight;
      let landedTop = beforeTop + Math.max(grew, 0);
      if (grew > 0) {
        if (stick) {
          const outcome = stick.applyRelativeShift(grew, 'activityRun.prepend', {
            skipClampAdjustment: true,
          });
          if (outcome.status === 'applied') landedTop = outcome.top;
        } else {
          clip.scrollTop = landedTop;
        }
      }
      // Stated before the geometry owner sees the same growth: rows
      // arriving ABOVE the reader must not be mistaken for the run growing
      // under one who is resting on its last row. The follow state carries
      // through unchanged — compensation keeps the distance to the run's last
      // row exactly as it was, so it says nothing new about the reader.
      // The reads above already flushed layout, so refresh the height cache
      // for free while it is exact.
      if (knownMetrics) {
        knownMetrics.scrollHeight = clip.scrollHeight;
        knownMetrics.clientHeight = clip.clientHeight;
      }
      positionWritten(clip, followingBottom, landedTop);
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
        stick?.markEscaped();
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

  // The `$effect.pre` below measures the clip before a DOM update, which an
  // attachment cannot do, so it reads the clip from here.
  let measuredClip: HTMLElement | undefined;
  function trackMeasuredClip(clip: HTMLElement): () => void {
    measuredClip = clip;
    return () => {
      measuredClip = undefined;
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

  // Persisted per reader-owned scroll frame, not only at teardown: a thread
  // switch clears the registry synchronously with the data change, well
  // before Svelte tears this row down, so a teardown-only save would archive
  // a position several reads stale. Takes the metrics the caller already
  // read — re-reading them here was a second forced style recalc on the same
  // event (2026-08-26, the 165Hz frame-drop attribution).
  function saveInnerScroll(metrics: ScrollMetrics): void {
    // Only a laid-out, scrollable clip has a position worth archiving. During
    // unmount the content collapses before the row is gone, the browser clamps
    // `scrollTop` to 0 and fires a scroll event for it — and that artifact
    // overwrote the reader's real position (saved per-frame while they
    // scrolled), so every remount parked the run at its top with the fade off.
    // An unscrollable clip can only ever be at 0 anyway; refusing the save
    // keeps the last meaningful position for the restore path.
    if (metrics.scrollHeight <= metrics.clientHeight) return;
    pane.activityRuns.saveScrollSnapshot(runId, {
      scrollTop: metrics.scrollTop,
      // One fact — "the reader has left bottom-follow" — recorded from
      // whichever half of the run owns it. The tail run's controller tracks it
      // as `escapedFromLock`; a run without one tracks it as the absence of
      // `followingBottom`. A run can change which half owns it (a tail run is
      // displaced by a newer node), so the snapshot must not care which wrote it.
      escaped: stick ? stick.escapedFromLock : !followingBottom,
    });
  }

  // Whether activity is currently passing under the clip's upper edge, which
  // is the only state the top fade should paint in: a run resting at its first
  // row has nothing above to dissolve, and tinting that row would just make it
  // look dimmer than the rows below it. Sub-pixel slack because a fractional
  // row height can leave a scroller "at the top" reporting 0.4.
  let fadedTop = $state(false);
  const FADE_EPSILON_PX = 1;

  // Whether the clip should stay on the run's last row as content settles
  // under it — and, read the other way, whether the reader has stepped into
  // the run.
  //
  // A stored answer rather than a geometric one, and that is the whole point.
  // "Is it at the bottom right now" is the wrong question during a settle: the
  // clip is written to the bottom, the rows inside then grow, and the `scroll`
  // event from that write arrives AFTER the growth — reporting, correctly, a
  // position that is no longer at the bottom. Re-deriving from it dropped the
  // follow on the first row that resolved, which is why a run reopened by a
  // bulk expand landed near its top and stayed there. Growth moves
  // the bottom away from the reader; only the reader can decide to leave it.
  let followingBottom = $state(false);

  /**
   * The last geometry actually read from the clip. Kept so authored writes
   * can state where the clip is without asking the DOM: every getter on a
   * style-dirty tree forces a style recalc, and during streaming the tree is
   * dirty on exactly the frames the follow writes land in — re-reading per
   * write was one of the two extra forced-recalc passes per streamed frame
   * (2026-08-26 attribution: `readScrollMetrics` 1310 forced recalcs/120s).
   * Refreshed wherever a read is free or already owed: the mount seed, the
   * ResizeObserver callbacks (which run AFTER layout, so their reads force
   * nothing), and reader-owned scroll events.
   */
  let knownMetrics: ScrollMetrics | null = null;

  /**
   * Re-read what the clip's position looks like. Paint only — the fade is the
   * one thing that IS a pure function of the current geometry, so it is the
   * one thing read back from it after every move.
   */
  function syncPosition(clip: HTMLElement): ScrollMetrics {
    const metrics = readScrollMetrics(clip);
    knownMetrics = metrics;
    fadedTop = metrics.scrollTop > FADE_EPSILON_PX;
    return metrics;
  }

  /**
   * State the fade from a position this component (or the controller) just
   * WROTE, using cached heights instead of a DOM read. The browser clamps a
   * write against max-scroll, so the cached clamp is applied here too; a
   * cache staler than the current frame is corrected by the next observer
   * fire, which is at most one frame away for any size change.
   */
  function syncPositionFromWrittenTop(top: number, kind?: ScrollWriteKind): void {
    if (kind !== 'reader') readerScrolling = false;
    const known = knownMetrics;
    if (!known) return;
    const max = Math.max(0, known.scrollHeight - known.clientHeight);
    const clamped = Math.min(Math.max(top, 0), max);
    known.scrollTop = clamped;
    fadedTop = clamped > FADE_EPSILON_PX;
  }

  // Whether the reader is driving the clip's position right now.
  //
  // Arming the paging gate on a GESTURE rather than on the resulting geometry
  // is the same rule the scroll package states for the conversation: intent is
  // event-sourced, never inferred from where the surface ended up. Inferring
  // it here was wrong in the one case that matters — the mount write aims at
  // `scrollHeight`, but the rows inside are not measured yet, so it lands near
  // the top, and its own scroll event then read as "the reader scrolled to the
  // top of the window" and paged in a chunk nobody asked for. Whose
  // compensation then moved them there for real.
  let readerScrolling = false;

  // A mount restore that landed against unmeasured content. The mount write
  // aims at the snapshot's scrollTop, but the rows inside are not measured at
  // that instant, so the browser clamps the write — and for a run that is not
  // bottom-following nothing ever re-asks: a settled scrollable run remounted
  // mid-thread parked at its top, scrollable but faded-top off, until a
  // gesture. The clamped target stays armed here and the geometry processor
  // below re-applies it as the content measures; any newer authored write
  // (`positionWritten`) or reader gesture supersedes it.
  let pendingRestoreTop: number | null = null;

  function armReaderScroll(): void {
    readerScrolling = true;
    pendingRestoreTop = null;
  }

  // The pointer-press arm is deliberately lighter: a press says "scroll
  // events until the next authored write are the reader's" (selection drag,
  // middle-click autoscroll), but unlike a wheel notch it is not yet a
  // scrolling gesture, so it must not kill a clamped mount restore that a
  // click-to-expand inside the run still wants re-applied.
  function armReaderPress(): void {
    readerScrolling = true;
  }

  /**
   * Arm on the gestures that scroll a clip: wheel, touch drag, the keys a
   * focused row inside it responds to, and a pointer press — a selection drag
   * past the clip's edge and middle-click autoscroll both begin with
   * `pointerdown` and then move `scrollTop` with no wheel or key event, and
   * since `onClipScroll` only reads geometry on reader-owned frames, an
   * unarmed browser-driven scroll would leave the fade and snapshot stale.
   * A press that leads to no scrolling arms harmlessly: the next authored
   * write disarms through `positionWritten`.
   *
   * An action rather than markup handlers because these observe a gesture
   * rather than answer one — the clip is a scroll surface, not a control, and
   * `onkeydown`/`ontouchmove` on a plain div would (correctly) ask for an ARIA
   * role it has no business claiming. All passive: nothing here can cancel the
   * scroll it is watching.
   */
  function readerGestures(el: HTMLElement) {
    const opts = { passive: true } as const;
    // When `stick` is attached (tail run), `stick`'s intent machine owns
    // gesture attribution on `el` and reports through `onAttributedReaderInput`,
    // avoiding false `readerScrolling` latches on disclosure clicks or shortcuts.
    const onScrollGesture = () => {
      if (stick !== null) return;
      armReaderScroll();
    };
    // Ctrl + wheel zooms the interface (stores/zoom.ts); it is not the
    // reader scrolling, and the reflow it causes must not read as theirs.
    const onWheelGesture = (e: WheelEvent) => {
      if (e.ctrlKey) return;
      onScrollGesture();
    };
    const onKeyGesture = (e: KeyboardEvent) => {
      if (stick !== null) return;
      if (navigationKeyScrollDelta(e, el) !== 0) armReaderScroll();
    };
    const onPressGesture = () => {
      if (stick !== null) return;
      armReaderPress();
    };
    const life = createLifetime();
    life.listen(el, 'wheel', onWheelGesture, opts);
    life.listen(el, 'touchmove', onScrollGesture, opts);
    life.listen(el, 'keydown', onKeyGesture, opts);
    life.listen(el, 'pointerdown', onPressGesture, opts);
    return { destroy: life.dispose };
  }

  /**
   * Record a position THIS COMPONENT wrote, and whether the run should keep
   * chasing its tail from it.
   *
   * The arming drops because a write we made is not the reader scrolling — the
   * next gesture re-arms, so a run cannot page itself backwards through its own
   * history. `following` is stated by each write rather than measured, for the
   * reason `followingBottom` exists: at the instant of a write the rows inside
   * are routinely unmeasured, so the geometry cannot answer it yet.
   *
   * `writtenTop` is the value the caller just wrote. When given, the fade is
   * stated from it against cached heights — no DOM read, because the write
   * paths run on exactly the style-dirty frames where a read forces a recalc.
   * Callers that have no value in hand (the mount seed, a jump that already
   * read geometry to center) omit it and pay one real read.
   */
  function positionWritten(clip: HTMLElement, following: boolean, writtenTop?: number): void {
    readerScrolling = false;
    followingBottom = following;
    // A newer authored position supersedes a clamped mount restore — the
    // prepend compensation, the head-splice hold, the handoff, and a jump all
    // own the position from here.
    pendingRestoreTop = null;
    if (writtenTop !== undefined && knownMetrics) {
      syncPositionFromWrittenTop(writtenTop);
    } else {
      syncPosition(clip);
    }
    // Archived as the reader's position is: an authored write's scroll event
    // is skipped, and the teardown of an evicted row cannot read a detached
    // clip, so a row remounted before the reader next scrolls would restore
    // an older position, or follow the tail and lose a jump's target.
    if (knownMetrics) saveInnerScroll(knownMetrics);
  }

  // One handler for everything the READER's position drives. Scroll events
  // this component's own writes (and the controller's) produce are skipped
  // wholesale: their positions were stated at the write site from cached
  // geometry, and reading here forced a second style recalc per streamed
  // frame against the reveal flush's dirty tree (2026-08-26 attribution).
  // The skip also swallows the unmount clamp artifact (content collapses,
  // browser clamps to 0, fires a scroll event) that `saveInnerScroll`'s
  // scrollable guard exists to refuse.
  function onClipScroll(): void {
    const clip = clipEl;
    if (!clip || !readerScrolling) return;
    const metrics = syncPosition(clip);
    // The two reader-owned decisions, both behind the same gate. Leaving the
    // run's last row is a decision, so it is read from the geometry only when
    // the reader produced that geometry; and reaching the top of the window
    // pages the next chunk in, so browsing back through a long run is one
    // continuous scroll — the same contract the conversation's own load-older
    // gate offers. The boundary stays a button: it is the affordance for
    // jumping a chunk without scrolling for it, and the only one the "N later"
    // edge has.
    followingBottom = activityRunAtBottom(metrics);
    // After the flag, so the snapshot archives this frame's answer rather than
    // the previous one's.
    saveInnerScroll(metrics);
    if (activityRunShouldMountEarlier(metrics, hiddenEarlier)) void mountEarlier();
  }

  // Retirement follows the actual chase, including selection pauses. A
  // deadline can expire while a reader is selecting and snap the remaining
  // distance. Attached before the controller so tail loss keeps the
  // existing controller until arrival or cancellation, without reattach.
  let holdForGlide = $state(false);
  let wantsController = $derived(isTail || holdForGlide);

  const glideHoldFrames = createAnimationFrameBatcher('activity-run-glide-hold', 'dom-update');

  function holdTailGlide(): (() => void) | undefined {
    if (isTail) return;
    const controller = untrack(() => stick);
    if (!controller || controller.escapedFromLock || !controller.autoScrollInFlight()) return;
    holdForGlide = true;
    let disposed = false;
    let frame = 0;
    const check = (): void => {
      frame = 0;
      if (disposed) return;
      if (controller.escapedFromLock || !controller.autoScrollInFlight()) {
        holdForGlide = false;
        return;
      }
      frame = glideHoldFrames.request(check);
    };
    frame = glideHoldFrames.request(check);
    return () => {
      disposed = true;
      if (frame !== 0) glideHoldFrames.cancel(frame);
      holdForGlide = false;
    };
  }

  // Controller lifetime and scroll-position persistence are ONE attachment on
  // purpose. The saved snapshot carries the controller's escape flag, so
  // splitting them would make the saved value depend on which teardown
  // Svelte happened to run first.
  //
  // Inner position has to survive the virtualizer evicting this row:
  // without it a run the user had scrolled up inside snaps back to its
  // tail every time it leaves the buffer.
  function attachController(clip: HTMLElement): () => void {
    const controller = wantsController ? createStick() : null;
    stick = controller;
    if (controller) controller.attach(clip, clipContent(clip));

    const snapshot = pane.activityRuns.scrollSnapshot(runId);
    // One escaped-at-mount fact, stated to BOTH halves of the run's follow.
    // A pinned window is the same "reader has left the bottom" fact recorded
    // where a run without a controller could keep it: a historical run a
    // jump pinned has no `escapedFromLock` to save, so becoming the tail
    // would hand a fresh controller a clean flag — and the anchor effect
    // below would release the pin the reader is standing on. The geometry
    // processor reads the same fact through `followingBottom`, so a pinned
    // run must not mount claiming to follow: the observer would pull the
    // reader off their pin on the next content resize.
    const pinned = pane.activityRuns.windowAnchor(runId) !== null;
    const escapedAtMount = (snapshot?.escaped ?? false) || pinned;
    // No DOM write here, deliberately. The rows inside are unmeasured at
    // this instant, so a write aimed at `scrollHeight` (or a snapshot's
    // position) clamps near the top — and the read it takes forces a
    // whole-document layout flush per mounting run, mid-mount, with the
    // tree dirty (2026-08-26: 159ms across 10 cold thread switches, the
    // dominant switch cost). The geometry observer below owns the real
    // position and fires post-layout IN THE SAME FRAME, before paint, where
    // the reads are free and the geometry is finally true: it bottoms a
    // following mount on its initial delivery and re-applies an escaped
    // mount's armed target until the content can take it. Only the flags are
    // stated synchronously. The processor's gate reads `followingBottom`
    // on that first delivery.
    readerScrolling = false;
    followingBottom = !escapedAtMount;
    pendingRestoreTop = snapshot && escapedAtMount ? snapshot.scrollTop : null;

    // Escape is event-sourced, so it is carried into a new controller rather
    // than re-derived from the geometry just written.
    if (controller && escapedAtMount) {
      controller.markEscaped();
    }

    return () => {
      // The one fact the whole teardown hands off: has the reader left
      // bottom-follow. The controller's flag is authoritative while it
      // exists — it sees escapes this component never gets a gesture for
      // (selection auto-scroll, middle-click autoscroll, a scrollbar
      // drag) — so a run without one falls back to the component's own
      // record.
      const escaped = controller ? controller.escapedFromLock : !followingBottom;
      controller?.detach();
      // The retiring chase already owns the final position. Transfer its
      // intent, including an escape known only to the controller, without
      // authoring another scroll on detach or component destruction.
      followingBottom = !escaped;
      // Same laid-out-and-scrollable refusal as `saveInnerScroll`: on a
      // windowing eviction this teardown can run against a clip whose content
      // is already gone, and `clip.scrollTop` reads 0 there — archiving that
      // destroyed the position the per-frame saves had kept. The escape flag
      // rides the per-frame saves too, so nothing is lost by refusing.
      if (clip.scrollHeight > clip.clientHeight) {
        pane.activityRuns.saveScrollSnapshot(runId, {
          scrollTop: clip.scrollTop,
          escaped,
        });
      }
      if (stick === controller) stick = null;
    };
  }

  /**
   * Process laid-out clip geometry once. Historical runs follow only while
   * resting on their newest row. Every run also refreshes its read cache and
   * advances a clamped mount restore until the content can hold the saved
   * offset. The overlay notification runs last, after any position write.
   */
  function processClipGeometry(followHistorical: boolean, known?: ScrollMetrics): void {
    const clip = clipEl;
    if (!clip) return;
    if (known) {
      knownMetrics = {
        scrollTop: known.scrollTop,
        scrollHeight: known.scrollHeight,
        clientHeight: known.clientHeight,
      };
      fadedTop = known.scrollTop > FADE_EPSILON_PX;
    } else {
      syncPosition(clip);
    }

    if (followHistorical && followingBottom) {
      const bottom = knownMetrics ? knownMetrics.scrollHeight : clip.scrollHeight;
      clip.scrollTop = bottom;
      readerScrolling = false;
      syncPositionFromWrittenTop(bottom);
    }

    const target = pendingRestoreTop;
    if (target !== null) {
      const max = knownMetrics
        ? knownMetrics.scrollHeight - knownMetrics.clientHeight
        : clip.scrollHeight - clip.clientHeight;
      if (max > 0) {
        const restored = Math.min(target, max);
        if (stick) {
          stick.applyScrollTarget(restored);
        } else {
          clip.scrollTop = restored;
        }
        readerScrolling = false;
        if (max >= target) pendingRestoreTop = null;
        syncPositionFromWrittenTop(restored);
      }
    }
    const finalMetrics = knownMetrics;
    scrollbarGeometry.notify(
      finalMetrics !== null &&
        finalMetrics.scrollHeight - finalMetrics.clientHeight > 1,
    );
  }

  // Historical runs need one observer for content growth and clip-size
  // changes. The tail controller already observes content, so its companion
  // watches only the clip. This replaces the two overlapping observers every
  // historical run previously mounted and avoids double deliveries without
  // changing who owns bottom-follow.
  function observeClipGeometry(clip: HTMLElement): () => void {
    const controller = stick;
    const life = createLifetime();
    const geometry = life.observe(new ResizeObserver(() => {
      processClipGeometry(controller === null);
    }), clip);
    if (controller === null) life.observe(geometry, clipContent(clip));
    return life.dispose;
  }

  // Holds the reading position when the mount window's head ADVANCES, and
  // hands the follow back to the spring afterwards.
  //
  // A tail-following window starts at `children.length - rows`, so an appended
  // row drops one off the head in the same flush. That is not merely a
  // stationary-content problem, and it is why the run stopped gliding: the
  // clip's content shrinks by the dropped row and grows by the new one, so with
  // the two roughly the same height the TOTAL barely changes. The content
  // observer sees a delta near zero and reports nothing, no spring has anything
  // to chase, and the rows the reader is watching are displaced upward by a row
  // height in a single frame. A run glides through its first `mountedRows` rows
  // and starts teleporting from the next one on — which is exactly what a long
  // run of tool calls looked like, while thinking text growing 1→2→3 lines
  // (growth with no slide) kept gliding throughout.
  //
  // Two halves of one flush. `$effect.pre` sees the new window against the DOM
  // that still holds the old one, which is the only moment the departing rows
  // can be priced; the post-flush attachment puts the anchor back and then
  // states the growth the observer could not see.
  //
  // ADVANCES only, decided by which row moved rather than by the index: the
  // new head is an advance exactly when the old window already mounted it,
  // below the old head. A head that retreats is a chunk the reader paged in
  // (`mountEarlier`, which compensates its own prepend) or a jump relocating the
  // window (the focus attachment, which places its own target); compensating those
  // here would be a second write for one change. A chunk fetched above the
  // loaded span moves no row at all, only the indexes.
  //
  // Attached BEFORE the focus attachment so a jump wins: this holds a position
  // the reader did not ask to leave, and a jump is a position they did ask for.
  let headAdvance: { row: HTMLElement; viewportTop: number } | null = null;
  let headSeen: string | null = null;

  $effect.pre(() => {
    const key = mountedHeadKey;
    const previous = headSeen;
    headSeen = key;
    headAdvance = null;
    const clip = measuredClip;
    if (!clip || previous === null || key === null || key === previous) return;
    // The keyed `{#each}` keeps this element through the flush, so the
    // post-flush half holds the same row this one priced.
    const row = activityRunKeyedRow(clip, key);
    // Not mounted under the old window: a retreat, or a jump that relocated
    // the window wholesale and owns where it lands. Also the path a
    // remounting clip takes, whose own mount write positions it.
    if (!row) return;
    headAdvance = { row, viewportTop: activityRunRowViewportTop(clip, row) };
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
    const target = activityRunScrollTopHoldingRow(clip, advance.row, advance.viewportTop);
    if (target === null) return;
    if (stick) {
      // `activityRunScrollTopHoldingRow` already computed `target` against the
      // post-layout row rect and post-clamp `clip.scrollTop`, so `target -
      // clip.scrollTop` is the exact remaining shift (`skipClampAdjustment: true`).
      stick.applyRelativeShift(target - clip.scrollTop, 'activityRun.prepend', {
        skipClampAdjustment: true,
      });
      // The slide ate the runway the spring would have chased. After the
      // compensation the appended row sits below the clip's edge, but the
      // content's total height hardly moved, so the geometry observer has
      // nothing to report — and this is the seam for precisely that, geometry
      // the controller's own observers cannot see. The structural mark names
      // what changed, so the follow glides rather than snapping even once the
      // liveness stamp has lapsed (a completion pairing into a settled run).
      stick.markStructuralContentPending();
      stick.observe('live-content');
    } else {
      clip.scrollTop = target;
    }
    // Ours, so it is not the reader arriving anywhere; the follow state carries
    // through untouched, because holding the anchor says nothing new about them.
    // Refresh `knownMetrics` against the post-flush DOM heights (already laid
    // out by `activityRunScrollTopHoldingRow` above) rather than clamping
    // against stale pre-flush heights.
    positionWritten(clip, followingBottom);
  }

  // Jump resolution, inner half: a search hit, review jump, or tray row
  // whose item lives in this run has already relocated the mount window and
  // expanded the run (`revealActivityRunItem`) — what is left
  // is the scroll, which needs the mounted DOM this attachment runs after.
  //
  // Attached AFTER the snapshot attachment so it wins: a run mounting with
  // both a saved position and a pending jump has to land on the jump target.
  //
  // The markup passes the registry revision, so a new request re-creates
  // this attachment. The request is the dependency, not the node: a jump can
  // target an item the current window already holds, which changes nothing
  // on the node.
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
    // Explicit navigation inside the run, so it escapes bottom-follow the
    // same way the outer timeline does — otherwise the next streamed chunk
    // would yank the reader off the item they jumped to.
    stick?.markEscaped();
    // A relocated window inherited an offset into rows that are no longer
    // mounted, so where the target sits under it is an accident — center it.
    // An unmoved window means the reader is already looking at these rows;
    // leave a target they can see where it is (utils/activityRunClip.ts).
    if (request.relocated || !activityRunRowFullyVisible(clip, el)) {
      const target = activityRunCenteredScrollTop(clip, el);
      if (stick) {
        stick.applyScrollTarget(target);
      } else {
        clip.scrollTop = target;
      }
    }
    // The jump owns the position now, so the geometry processor must not read the
    // run's next growth as licence to pull the reader off the target.
    positionWritten(clip, false);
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
      controller.escapedFromLock && head ? timelineNodeItemId(head) : null,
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
          use:readerGestures
          {@attach trackMeasuredClip}
          {@attach observeExpansion(mountedWindowKey)}
          {@attach holdTailGlide}
          {@attach attachController}
          {@attach observeClipGeometry}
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
                onclick={mountEarlier}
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
        <!-- A zero-width native bar makes the scroll package's geometric
             scrollbar-gutter hit test impossible, so a drag states its intent
             instead of having it inferred.
             The handlers are unconditional: a bar drag is the reader scrolling
             whether or not this run holds the live tail, and the controller half
             is what is optional (`stick?.`). Handing `undefined` for a historical
             run made a drag the one gesture that armed nothing, so dragging to
             the top of a run's window paged nothing in.

             `ownerDrivenPosition` answers for BOTH halves of the run's
             follow, because both write positions the reader did not ask
             for: the controller's spring while it exists, and the geometry
             processor's bottom-hold once it does not (`followingBottom` is
             exactly "the next write is ours", and `readerScrolling` fences
             the frame where a reader gesture's own scroll event arrives
             before `followingBottom` has been re-read — the answer is
             event-sourced, not listener-order-dependent). Answering only
             for the controller made every historical bottom-hold write, and the
             browser's own clamp when content shrinks under a resting clip —
             flash the thumb as if the reader had scrolled (2026-08-19). -->
        <OverlayScrollbar
          target={clipEl}
          contentGeometry={scrollbarGeometry}
          ariaLabel="Scroll activity run"
          ownerDrivenPosition={() =>
            stick ? stick.positionOwnerDriven : followingBottom && !readerScrolling}
          control={stick?.overlayScrollbarControl}
          onUserScrollStart={armReaderScroll}
        />
      </div>
    </div>
  {/if}
</div>
