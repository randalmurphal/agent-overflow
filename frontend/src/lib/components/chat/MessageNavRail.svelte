<script lang="ts">
  // Left-edge message navigation rail: one tick pill per user message in
  // the WHOLE thread (not just the loaded window), a fisheye hover that
  // magnifies the ticks near the pointer, a hover card previewing that
  // turn (the ask + how it resolved), ONE accent-filled "current" tick —
  // the on-screen message closest to the visible-band center — and a
  // position dot that sits in the GAP between the two ticks the reader
  // is between, shown only while NO message is on screen. Exactly one
  // position claim at a time (fill when a message is visible, dot
  // mid-gap). Clicking a tick jumps to that message instantly — the
  // jump path pages unloaded history in.
  //
  // Tick sourcing: the store baseline (GetTimelineNavTicks, one
  // read per thread switch) spliced under the loaded window's
  // live-derived ticks (`mergeNavTicks`), so sends, reverts, and
  // streaming reveals track with no refetch while unloaded history
  // stays on the map.
  //
  // Placement contract (C24): this component mounts OUTSIDE the scroll
  // container, as a sibling overlay in MessageTimeline's non-scrolling
  // wrapper — absolute positioning inside the scroller would render in
  // scroll-content space. Being outside the scroller is also what makes
  // its hover transitions legal (the timeline transition kill rule stops
  // at the scroller's subtree).
  //
  // Perf contract: the tick list derives from the projection's node
  // array (structural passes only, never streaming deltas); the
  // per-scroll work lives in messageNavRailSync.ts (rAF-coalesced,
  // diff-only DOM writes, no reactivity). The fisheye is transform-only
  // on fixed-size boxes — hover costs no layout, and the in-view fill
  // flips instantly (print-like) because a background-color transition
  // started from the scroll path would keep animations active exactly
  // while the scroller commits compensated moves.
  //
  // The hit strip is pointer-only (aria-hidden + tabindex -1, the
  // activity-run rail precedent); the first/last arrows are real
  // buttons and the keyboard-reachable surface.

  import { untrack } from 'svelte';
  import ChevronsUp from '@lucide/svelte/icons/chevrons-up';
  import ChevronsDown from '@lucide/svelte/icons/chevrons-down';
  import type {
    PaneSession,
    TimelineSource,
    TimelineWindow,
  } from '../../stores/threadPaneRoles';
  import type { TimelineNode } from '../../utils/subagentGrouping';
  import type { TimelineVirtualizerHandle } from '../../utils/virtual/types';
  import {
    GetThreadTurnPreview,
    GetTimelineNavTicks,
    GetTimelineUserMessageTicks,
  } from '../../stores/bindings';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import Icon from '../primitives/Icon.svelte';
  import {
    NAV_RAIL_HIT_WIDTH_PX,
    NAV_RAIL_MIN_TICKS,
    NAV_RAIL_TICK_LEFT_PX,
    decodeCompactNavTicks,
    deriveNavTicks,
    itemWindowBounds,
    mergeNavTicks,
    naturalRailHeightPx,
    previewTranslateYPercent,
    railHeightPx,
    railOverflows,
    TICK_FULL_WIDTH_PX,
    TICK_REST_WIDTH_PX,
    tickFraction,
    tickIndexFromPointer,
    tickTransform,
    turnPreview,
    type BaselineTick,
    type CompactNavTicksPayload,
    type NavTick,
    type NavTickPreview,
  } from './messageNavRail';
  import { createNavRailViewportSync } from './messageNavRailSync';
  import { createLifetime } from '../../utils/lifetime';

  let {
    pane,
    nodes,
    getListRef,
    onJumpToItem,
    beginNavigation,
  }: {
    pane: PaneSession & TimelineSource & TimelineWindow;
    nodes: TimelineNode[];
    getListRef(): TimelineVirtualizerHandle | undefined;
    onJumpToItem(id: string): void;
    beginNavigation?(): () => boolean;
  } = $props();

  // The rail's geometry is px (it pairs with the rows' px gutter), so the
  // arrow box stays 24px at every Interface scale; its rem icon is capped
  // to the box (`max-h-full max-w-full`) instead of overflowing it.
  const ARROW_SIZE_PX = 24;
  const ARROW_GAP_PX = 4;
  // Vertical px the rail column reserves for the two arrow slots and
  // breathing room: two targets plus their rail gaps and 20px slack.
  // A CONSTANT on purpose: deriving it from whether the arrows
  // currently render would couple available height → overflow
  // → arrows → available height into a layout feedback loop.
  const RAIL_VERTICAL_RESERVE_PX = 2 * (ARROW_SIZE_PX + ARROW_GAP_PX) + 20;
  // The clip wrapper's vertical grace beyond the rail window: edge
  // ticks and the dot render whole instead of losing their half past
  // the window boundary. The wrapper's negative insets and the strip's
  // compensating top offset BOTH render from this constant (px, never
  // a rem utility — a root font-size change must not desync them), so
  // strip coordinates stay rail-anchored.
  const CLIP_GRACE_PX = 4;
  // The hit strip extends this far past the rail's ends — enough grace
  // to catch a near-miss, small enough (< ARROW_GAP_PX) not to overlap
  // the arrows, and bounded so a click in the wider left gutter never
  // teleports the reader to the first/last message.
  const STRIP_PAD_PX = 2;
  // One grace period when the pointer first enters the rail. It prevents a
  // pass across the gutter from throwing a card over the transcript. After
  // activation, every tick preview follows immediately so the reader can
  // scan the thread without paying this delay per message.
  const PREVIEW_ACTIVATION_GRACE_MS = 120;
  // The gap dot's x: centered on the RESTING tick's visual span. Ticks
  // start at NAV_RAIL_TICK_LEFT_PX + their resting width. Rest-state on
  // purpose — the magnify effect is transient and the dot deliberately
  // does not track it.
  const MARKER_CENTER_X_PX = NAV_RAIL_TICK_LEFT_PX + TICK_REST_WIDTH_PX / 2;
  const ARROW_LEFT_PX = MARKER_CENTER_X_PX - ARROW_SIZE_PX / 2;

  // ============================================================
  // Tick sourcing: store baseline + loaded-window splice
  // ============================================================

  let baseline: BaselineTick[] = $state.raw([]);
  let idsHydrated = false;
  let hydrateIdsInFlight: { key: string; promise: Promise<BaselineTick[] | null> } | null = null;
  let lastScopeKey = '';
  let fetchedSessionKey = '';
  let jumpIntentToken = 0;
  let destroyed = false;

  // Wait until the initial window settles so non-windowed threads (where every
  // user message is already in `pane.items`) skip the RPC completely. Keying
  // the fetch on `pane.historyRevision` refetches compact coordinates after any
  // authoritative history recovery while keeping existing ticks rendered until
  // the replacement lands (clearing only on thread/generation/scope changes).
  $effect(() => {
    const threadId = pane.threadId;
    const generation = pane.switchGeneration;
    const scopeRootId = pane.agentScopeRootId ?? '';
    const historyRevision = pane.historyRevision;
    const loading = pane.loading;
    const hasUnloaded = pane.hasMoreHistory || pane.hasMoreNewer;
    const scopeKey = `${threadId ?? ''}\0${generation}\0${scopeRootId}`;
    const sessionKey = `${scopeKey}\0${historyRevision}`;
    if (scopeKey !== lastScopeKey) {
      lastScopeKey = scopeKey;
      fetchedSessionKey = '';
      idsHydrated = false;
      hydrateIdsInFlight = null;
      jumpIntentToken += 1;
      baseline = [];
      remotePreviews = {};
      resetHover();
    }
    if (!threadId || loading || !hasUnloaded) return;
    if (fetchedSessionKey === sessionKey) return;
    fetchedSessionKey = sessionKey;
    void (async () => {
      try {
        const compact = (await GetTimelineNavTicks(threadId, { scopeRootId })) as CompactNavTicksPayload;
        if (!sameSession(threadId, generation, scopeRootId, historyRevision)) return;
        baseline = decodeCompactNavTicks(compact);
        idsHydrated = false;
        hydrateIdsInFlight = null;
      } catch (err) {
        if (fetchedSessionKey === sessionKey) fetchedSessionKey = '';
        // The rail degrades to loaded-window ticks; jumping and the
        // fill still work, only unloaded history is off the map.
        console.error('Failed to load nav rail ticks:', err);
      }
    })();
  });

  // The window-bounds read touches pane.items' edge rows, which the
  // streaming apply replaces per flush — deriving the bounds down to
  // PRIMITIVES puts Svelte's equality cutoff between those deltas and
  // the tick merge, so `merged` (and the O(ticks) merge it drives) only
  // recomputes when the window's span actually moves.
  // -1 is the "nothing loaded" sentinel; real turn indices are >= 0.
  let windowBounds = $derived(itemWindowBounds(pane.items));
  let windowFirstTurn = $derived(windowBounds?.first.turnIndex ?? -1);
  let windowFirstItem = $derived(windowBounds?.first.itemIndex ?? -1);
  let windowLastTurn = $derived(windowBounds?.last.turnIndex ?? -1);
  let windowLastItem = $derived(windowBounds?.last.itemIndex ?? -1);
  let merged = $derived.by(() =>
    mergeNavTicks(
      baseline,
      deriveNavTicks(nodes, pane.agentScopeRootId),
      windowFirstTurn < 0 ? null : { turnIndex: windowFirstTurn, itemIndex: windowFirstItem },
      windowLastTurn < 0 ? null : { turnIndex: windowLastTurn, itemIndex: windowLastItem },
      pane.hasMoreHistory,
      pane.hasMoreNewer,
    ),
  );
  let ticks = $derived(merged.ticks);
  let visible = $derived(ticks.length >= NAV_RAIL_MIN_TICKS);

  // The container's top-8 inset in px — kept in sync with the class on
  // the container div below. With the bottom inset (composer + 1rem)
  // the container spans exactly the VISIBLE band of the scroller, so
  // its extent is what "center of the visible screen" means (the raw
  // scroll viewport extends under the composer overlay).
  const TOP_INSET_PX = 32;

  let containerEl: HTMLDivElement | undefined = $state(undefined);
  let markerEl: HTMLDivElement | undefined = $state(undefined);
  let stripEl: HTMLDivElement | undefined = $state(undefined);
  let firstArrowEl: HTMLButtonElement | undefined = $state(undefined);
  let latestArrowEl: HTMLButtonElement | undefined = $state(undefined);

  // Passive wheel listener so hovering over the left rail never blocks
  // compositor scrolling on the chat timeline.
  function resetHoverOnWheel(strip: HTMLButtonElement): () => void {
    const life = createLifetime();
    life.listen(strip, 'wheel', resetHover, { passive: true });
    return life.dispose;
  }
  let availableHeightPx = $state(0);
  // Raw container height for the visible-band center. Plain (not
  // $state) on purpose: only the sync module reads it, per frame,
  // through a getter — nothing renders from it.
  let containerHeightPx = 0;

  let naturalH = $derived(naturalRailHeightPx(ticks.length));
  let railH = $derived(railHeightPx(ticks.length, availableHeightPx));
  // Spacing never compresses: a strip taller than the column is CLIPPED
  // to a window that slides with the reader (the sync module writes the
  // translate). The arrows exist only in that state, and each shows
  // only while ITS end tick is clipped out (also the sync module's
  // per-frame call). The availableHeightPx > 0 gate stops a one-frame
  // flash before the ResizeObserver's first delivery (height 0 reads
  // as overflowing).
  let overflowing = $derived(availableHeightPx > 0 && railOverflows(ticks.length, availableHeightPx));

  // Available height for the rail comes from the container's own RO —
  // async-only, no synchronous layout seed (the C20 width-oscillation
  // lesson: never mix a sync gBCR read into an RO-fed value). Both heights
  // return to 0 when the container unmounts.
  function observeAvailableHeight(container: HTMLDivElement): () => void {
    const life = createLifetime();
    life.add(() => {
      availableHeightPx = 0;
      containerHeightPx = 0;
    });
    life.observe(new ResizeObserver((entries) => {
      const h = entries[entries.length - 1]?.contentRect.height ?? 0;
      containerHeightPx = h;
      availableHeightPx = Math.max(0, h - RAIL_VERTICAL_RESERVE_PX);
    }), container);
    return life.dispose;
  }

  // ============================================================
  // Hover: fisheye + preview card
  // ============================================================

  let activeIndex: number | null = $state(null);
  // Clamp against the live tick list — a structural pass can shrink it
  // mid-hover, and resetting state on data change is jumpier than
  // resolving defensively.
  let resolvedActive = $derived(
    activeIndex === null || ticks.length === 0
      ? null
      : Math.min(activeIndex, ticks.length - 1),
  );

  // Preview activation is session-shaped, not tick-shaped. The first tick
  // waits through one grace period; once that fires, previewIndex follows
  // activeIndex synchronously until the pointer leaves both rail and card.
  let previewIndex: number | null = $state(null);
  let previewActivated = false;
  // Owns the activation grace timer; disposed on unmount.
  const previewLife = createLifetime();
  let previewActivationTimer: (() => void) | undefined;
  let resolvedPreviewIndex = $derived(
    previewIndex === null || ticks.length === 0
      ? null
      : Math.min(previewIndex, ticks.length - 1),
  );

  // Previews for unloaded ticks, fetched once the rail's entry grace has
  // elapsed and cached for the thread's lifetime in this pane (reset with
  // the baseline). Unresolved coordinate ticks hydrate all tick IDs once on
  // first rail hover or click via GetTimelineUserMessageTicks.
  let remotePreviews: Record<string, NavTickPreview> = $state.raw({});
  const remotePreviewInFlight = new Set<string>();

  function sameSession(threadId: string, generation: number, scopeRootId: string, historyRevision: number): boolean {
    return !destroyed
      && pane.threadId === threadId
      && pane.switchGeneration === generation
      && (pane.agentScopeRootId ?? '') === scopeRootId
      && untrack(() => pane.historyRevision) === historyRevision;
  }

  function ensureTickIds(
    threadId: string,
    generation: number,
    scopeRootId: string,
    historyRevision: number,
  ): Promise<BaselineTick[] | null> {
    if (idsHydrated) return Promise.resolve(baseline);
    const key = `${threadId}\0${generation}\0${scopeRootId}\0${historyRevision}`;
    if (hydrateIdsInFlight?.key === key) return hydrateIdsInFlight.promise;
    const promise = (GetTimelineUserMessageTicks(threadId, { scopeRootId }) as Promise<BaselineTick[] | null>)
      .then((rows) => {
        const full = Array.isArray(rows)
          ? rows.map((row) => ({ id: row.id, turnIndex: row.turnIndex, itemIndex: row.itemIndex }))
          : [];
        if (sameSession(threadId, generation, scopeRootId, historyRevision)) {
          baseline = full;
          idsHydrated = true;
        }
        return full;
      })
      .finally(() => {
        if (hydrateIdsInFlight?.promise === promise) hydrateIdsInFlight = null;
      });
    hydrateIdsInFlight = { key, promise };
    return promise;
  }

  function fetchRemotePreview(threadId: string, tick: NavTick): void {
    const generation = pane.switchGeneration;
    const scopeRootId = pane.agentScopeRootId ?? '';
    const historyRevision = untrack(() => pane.historyRevision);
    if (tick.unresolved) {
      void ensureTickIds(threadId, generation, scopeRootId, historyRevision).catch((err) => {
        if (sameSession(threadId, generation, scopeRootId, historyRevision)) {
          console.error('Failed to hydrate nav rail tick ids:', err);
        }
      });
      return;
    }
    const cacheKey = tick.id;
    const requestKey = `${threadId}\0${generation}\0${scopeRootId}\0${historyRevision}\0${cacheKey}`;
    if (remotePreviewInFlight.has(requestKey)) return;
    remotePreviewInFlight.add(requestKey);
    void (async () => {
      try {
        const p = (await GetThreadTurnPreview(threadId, tick.id)) as NavTickPreview;
        if (!sameSession(threadId, generation, scopeRootId, historyRevision)) return;
        remotePreviews = { ...remotePreviews, [cacheKey]: p };
      } catch (err) {
        if (sameSession(threadId, generation, scopeRootId, historyRevision)) {
          console.error('Failed to load nav rail preview:', err);
        }
      } finally {
        remotePreviewInFlight.delete(requestKey);
      }
    })();
  }

  // Unloaded-tick fetch. The entry grace already established intent, so
  // changing ticks in an active scan starts this immediately rather than
  // stacking a second per-message delay on top.
  $effect(() => {
    const idx = resolvedPreviewIndex;
    if (idx === null) return;
    const tick = ticks[idx];
    if (!tick || tick.nodeIndex !== null) return;
    if (remotePreviews[tick.id]) return;
    const threadId = pane.threadId;
    if (!threadId) return;
    fetchRemotePreview(threadId, tick);
  });

  // Guard BEFORE touching pane.items so an idle rail tracks only the
  // hover index, not every streaming upsert batch. A loaded tick derives
  // locally — structure from `pane.items`, the two summaries through
  // `pane.getItemById` so a streaming answer's in-place writes reach the
  // card; an unloaded one reads the RPC cache.
  let preview = $derived.by(() => {
    if (resolvedPreviewIndex === null) return null;
    const tick = ticks[resolvedPreviewIndex];
    if (!tick) return null;
    if (tick.nodeIndex !== null) return turnPreview(pane.items, tick.id, pane.getItemById);
    return remotePreviews[tick.id] ?? null;
  });

  function tickStyleTransform(index: number): string {
    return tickTransform(resolvedActive === null ? null : Math.abs(index - resolvedActive));
  }

  // The hit strip spans exactly the rail window plus STRIP_PAD_PX each
  // end, so the event's own offsetY maps onto the tick strip with plain
  // arithmetic — no getBoundingClientRect on the pointer-move path
  // (forced layout at pointer frequency, precisely while streaming
  // keeps layout dirty). The sync module's clip offset converts window
  // y into strip y; 0 whenever the strip fits.
  function indexFromStripOffsetY(offsetY: number): number {
    if (ticks.length === 0) return -1;
    return tickIndexFromPointer(
      offsetY - STRIP_PAD_PX + sync.getClipOffsetPx(),
      naturalH,
      ticks.length,
    );
  }

  function handleStripMove(event: MouseEvent): void {
    const idx = indexFromStripOffsetY(event.offsetY);
    if (idx < 0) {
      resetHover();
      return;
    }
    activeIndex = idx;
    if (previewActivated) {
      previewIndex = idx;
      return;
    }
    if (previewActivationTimer !== undefined) return;
    previewActivationTimer = previewLife.timeout(() => {
      previewActivationTimer = undefined;
      if (activeIndex === null) return;
      previewActivated = true;
      previewIndex = activeIndex;
    }, PREVIEW_ACTIVATION_GRACE_MS);
  }

  function cancelPreviewActivation(): void {
    if (previewActivationTimer === undefined) return;
    previewActivationTimer();
    previewActivationTimer = undefined;
  }

  function resetHover(): void {
    cancelPreviewActivation();
    previewActivated = false;
    previewIndex = null;
    activeIndex = null;
  }

  function handleHoverLeave(event: MouseEvent): void {
    // Moving between the strip and the preview card keeps the hover; the
    // card adjoins the strip's right edge so the pointer never crosses
    // dead space.
    const next = event.relatedTarget;
    if (next instanceof Node && containerEl?.contains(next)) return;
    resetHover();
  }

  function jumpToTick(tick: NavTick | undefined): void {
    if (!tick) return;
    const token = ++jumpIntentToken;
    if (!tick.unresolved) {
      onJumpToItem(tick.id);
      return;
    }
    const threadId = pane.threadId;
    if (!threadId) return;
    const generation = pane.switchGeneration;
    const scopeRootId = pane.agentScopeRootId ?? '';
    const historyRevision = untrack(() => pane.historyRevision);
    // Reserve the shared timeline navigation claim synchronously before
    // awaiting tick IDs so a wheel scroll, search jump, or Latest click
    // cancels this pending jump cleanly instead of being overridden.
    const isNavLive = beginNavigation?.();
    void (async () => {
      try {
        const full = await ensureTickIds(threadId, generation, scopeRootId, historyRevision);
        if (
          jumpIntentToken !== token
          || (isNavLive && !isNavLive())
          || !sameSession(threadId, generation, scopeRootId, historyRevision)
        ) return;
        const match = full?.find((row) => row.turnIndex === tick.turnIndex && row.itemIndex === tick.itemIndex);
        if (!match?.id) {
          addToast('warning', 'Message is no longer in this thread');
          return;
        }
        onJumpToItem(match.id);
      } catch (err) {
        if (
          jumpIntentToken !== token
          || (isNavLive && !isNavLive())
          || !sameSession(threadId, generation, scopeRootId, historyRevision)
        ) return;
        console.error('Failed to resolve nav rail jump target:', err);
        addErrorToast('Failed to jump to that message', err);
      }
    })();
  }

  function handleStripClick(event: MouseEvent): void {
    // Re-resolve from the click's own position — the hover index can be
    // stale if the pointer moved during the press.
    const idx = indexFromStripOffsetY(event.offsetY);
    jumpToTick(ticks[idx]);
  }

  // ============================================================
  // Viewport sync: in-view fill + position dot (imperative)
  // ============================================================

  const sync = createNavRailViewportSync({
    // Wrapped rather than passed by reference: the prop is a reactive
    // getter, and capturing its init-time value would pin the first
    // listRef forever (svelte/state_referenced_locally).
    getListRef: () => getListRef(),
    getTicks: () => merged,
    getMarkerEl: () => markerEl,
    getStripEl: () => stripEl,
    getFirstArrowEl: () => firstArrowEl,
    getLatestArrowEl: () => latestArrowEl,
    getAvailableHeightPx: () => availableHeightPx,
    // 0 before the RO's first delivery; the sync module falls back to
    // the raw viewport center then.
    getVisibleCenterY: () => (containerHeightPx > 0 ? TOP_INSET_PX + containerHeightPx / 2 : 0),
    isEnabled: () => visible,
    // The strip slid under the pointer (a scroll the strip's own wheel
    // handler never saw — bottom-follow streaming, keyboard scroll, a
    // landing jump): drop the hover rather than let the preview lie
    // about which tick it points at. Guarded so the rAF path writes
    // state only when a hover actually exists.
    onClipChange: () => {
      if (activeIndex !== null) resetHover();
    },
  });

  /**
   * Public entry: MessageTimeline calls this from the virtualizer's
   * scroll callback, scroll-end, and content-geometry deliveries. rAF
   * coalesced so a burst costs one recompute per frame.
   */
  export function scheduleViewportSync(): void {
    sync.schedule();
  }

  // A structural pass replaces the tick list, which can move the claim
  // to a different tick with no scroll event behind it — resync. The
  // sync's applied caches are element-keyed, so nothing has to be
  // cleared first. untrack because schedule() reads ctx getters
  // (isEnabled → `visible`): these effects must re-run on exactly their
  // named dependency, not on whatever a getter happens to touch.
  $effect(() => {
    if (!visible) {
      untrack(() => sync.cancel());
      return;
    }
    void ticks;
    untrack(() => sync.schedule());
  });

  // A column resize changes the window's clip math without a scroll
  // event to schedule the sync — re-sync on the RO-fed height.
  $effect(() => {
    void availableHeightPx;
    untrack(() => sync.schedule());
  });

  $effect(() => () => {
    destroyed = true;
    jumpIntentToken += 1;
    previewActivationTimer = undefined;
    previewLife.dispose();
    sync.cancel();
  });

  let railTop = $derived(`calc(50% - ${railH / 2}px)`);

  // Preview anchor: the hovered tick's y within the rail WINDOW (strip
  // y minus the slide). getClipOffsetPx is a plain read of the last
  // synced value, recomputed per hover-index change — the cadence the
  // card moves at anyway (wheel over the strip drops the hover).
  let previewAnchor = $derived.by(() => {
    if (resolvedPreviewIndex === null) return null;
    const y = tickFraction(resolvedPreviewIndex, ticks.length) * naturalH - sync.getClipOffsetPx();
    return { y, translatePercent: previewTranslateYPercent(railH > 0 ? y / railH : 0.5) };
  });

  // ONE nullable derived carrying everything the card renders, so every
  // template expression inside the guarded branch can be total. The
  // position needs `railTop` as well as the anchor, and railTop's inputs
  // (railH ← availableHeightPx, ticks.length) are exactly what kills the
  // anchor — a tick-list replacement, a column resize, the sync module's
  // rAF resetHover. An attribute effect reading `previewAnchor.y` beside
  // `railTop` can therefore be asked to render on the surviving dep after
  // the anchor is already null, before the branch tears down (crash
  // 2026-08-29). Folded here, the branch's expressions read one nullable
  // through `?.`: the dying frame renders neutral instead of throwing,
  // and the `{#if}` still owns whether the card exists at all.
  let previewCard = $derived.by(() => {
    const anchor = previewAnchor;
    if (anchor === null) return null;
    const turn = preview;
    if (!turn || !turn.userText) return null;
    return {
      top: `calc(${railTop} + ${anchor.y}px)`,
      // Named `translateY`, not `transform`: a bare `transform:` property
      // in an object literal reads as an authored CSS declaration to the
      // compositor-state scan (architecture.test.ts). The one authored
      // piece of state here is the style directive below, already
      // inventoried.
      translateY: `translateY(${anchor.translatePercent}%)`,
      userText: turn.userText,
      assistantText: turn.assistantText,
    };
  });

  const ARROW_CLASSES = [
    'pointer-events-auto absolute z-30',
    'inline-flex items-center justify-center',
    'rounded-full border-none bg-transparent p-0 text-text-secondary shadow-none',
    'transition-colors duration-150 motion-reduce:transition-none',
    'hover:text-text-primary',
    'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50',
    'cursor-pointer',
  ].join(' ');

  const CONTAINER_STYLE = `width:${NAV_RAIL_HIT_WIDTH_PX}px;bottom:calc(var(--composer-height, 0px) + 1rem)`;
  const FIRST_ARROW_STYLE = `left:${ARROW_LEFT_PX}px;width:${ARROW_SIZE_PX}px;height:${ARROW_SIZE_PX}px;top:${-(ARROW_GAP_PX + ARROW_SIZE_PX)}px;visibility:hidden`;
  const LATEST_ARROW_STYLE = `left:${ARROW_LEFT_PX}px;width:${ARROW_SIZE_PX}px;height:${ARROW_SIZE_PX}px;top:calc(100% + ${ARROW_GAP_PX}px);visibility:hidden`;
  const CLIP_WRAPPER_STYLE = `top:${-CLIP_GRACE_PX}px;bottom:${-CLIP_GRACE_PX}px`;
  const STRIP_TRACK_STYLE = `top:${CLIP_GRACE_PX}px`;
  const MARKER_STYLE = `left:${MARKER_CENTER_X_PX}px;top:0%;visibility:hidden`;

  function tickStyle(i: number, count: number): string {
    const base = `left:${NAV_RAIL_TICK_LEFT_PX}px;top:${tickFraction(i, count) * 100}%;width:${TICK_REST_WIDTH_PX}px`;
    const transform = tickStyleTransform(i);
    return transform ? `${base};transform:${transform}` : base;
  }

  function previewCardStyle(card: typeof previewCard): string {
    return `left:${NAV_RAIL_HIT_WIDTH_PX}px;top:${card?.top ?? '0px'};transform:${card?.translateY ?? 'none'}`;
  }
</script>

{#if visible}
  <!-- Overlay column in the row padding at the pane's left edge. Insets
       clear the top fade and the composer overlay (same lift math as
       ScrollToBottomButton). pointer-events-none at the container;
       the strip, arrows, and preview card opt back in. -->
  <div
    bind:this={containerEl}
    class="pointer-events-none absolute left-0 top-8 z-30"
    style={CONTAINER_STYLE}
    data-testid="message-nav-rail"
    {@attach observeAvailableHeight}
  >
    <!-- Hit strip: one pointer-only surface for hover + click, spanning
         the rail plus a small vertical grace pad. Cold acquisition is
         exactly the resting tick width; once acquired, it widens to the
         fisheye width so scanning can use the expanded target. It never
         reaches the text gutter, so selection drags there stay inert.
         Pointer-only deliberately (aria-hidden + tabindex -1 together,
         the activity-run rail precedent): the arrows are the accessible
         controls, and a focus ring on an invisible strip helps nobody. -->
    <button
      type="button"
      class="pointer-events-auto absolute cursor-pointer bg-transparent"
      style={`left:${NAV_RAIL_TICK_LEFT_PX}px;width:${resolvedActive === null ? TICK_REST_WIDTH_PX : TICK_FULL_WIDTH_PX}px;top:calc(${railTop} - ${STRIP_PAD_PX}px);height:${railH + STRIP_PAD_PX * 2}px`}
      tabindex="-1"
      aria-hidden="true"
      data-testid="nav-rail-strip"
      onmousemove={handleStripMove}
      onmouseleave={handleHoverLeave}
      onclick={handleStripClick}
      onmousedown={(e) => e.preventDefault()}
      {@attach resetHoverOnWheel}
    ></button>

    {#if overflowing}
      <!-- Jump arrows exist only while the strip is clipped, and each is
           born hidden: the sync module reveals one only while ITS end
           tick is clipped out of the window (at the strip's end the
           tick itself is visible and the arrow yields). Each button's
           style attribute stays static so dynamic railTop/railH updates
           on the wrapper never clobber the sync module's imperative
           style.visibility writes. -->
      <div
        class="pointer-events-none absolute left-0 w-full"
        style={`top:${railTop};height:${railH}px`}
      >
        <button
          bind:this={firstArrowEl}
          type="button"
          class={ARROW_CLASSES}
          style={FIRST_ARROW_STYLE}
          aria-label="Jump to first message"
          title="Jump to first message"
          data-testid="nav-rail-jump-first"
          onclick={() => jumpToTick(ticks[0])}
        >
          <Icon icon={ChevronsUp} size={13} strokeWidth={2.5} class="max-h-full max-w-full" />
        </button>
        <button
          bind:this={latestArrowEl}
          type="button"
          class={ARROW_CLASSES}
          style={LATEST_ARROW_STYLE}
          aria-label="Jump to latest message"
          title="Jump to latest message"
          data-testid="nav-rail-jump-latest"
          onclick={() => jumpToTick(ticks[ticks.length - 1])}
        >
          <Icon icon={ChevronsDown} size={13} strokeWidth={2.5} class="max-h-full max-w-full" />
        </button>
      </div>
    {/if}

    <!-- The rail proper: a vertically centered WINDOW onto the tick
         strip. The strip lays every tick out at natural spacing; when
         it outgrows the window the clip wrapper cuts it and the sync
         module slides it (translateY) with the reader's position. The
         wrapper's CLIP_GRACE_PX insets let edge ticks render whole;
         the strip's matching static top offset keeps strip y
         rail-anchored. Ticks are decorative — the hit strip
         owns the events. The tick transition is transform-ONLY: the
         current fill flips from the scroll path and must not start
         animations there. A tick at REST has no transform (its box is
         its resting width; `-mt-px` is the vertical centering the old
         translateY(-50%) did) — see `tickTransform` for why a resting
         transform on every tick was a renderer-wide memory cost. -->
    <div
      class="absolute left-0 w-full"
      style={`top:${railTop};height:${railH}px`}
      aria-hidden="true"
    >
      <div
        class="absolute inset-x-0 overflow-hidden"
        style={CLIP_WRAPPER_STYLE}
      >
        <!-- stripEl keeps a static style attribute so dynamic naturalH
             updates on its inner sizing child never overwrite the sync
             module's imperative style.transform writes. -->
        <div
          bind:this={stripEl}
          class="absolute inset-x-0"
          style={STRIP_TRACK_STYLE}
          data-testid="nav-rail-strip-track"
        >
          <div class="relative w-full" style={`height:${naturalH}px`}>
            {#each ticks as tick, i (tick.id)}
              <div
                use:sync.registerTick={i}
                data-current="false"
                data-hovered={resolvedActive === i ? 'true' : 'false'}
                class="nav-rail-tick absolute -mt-px h-0.5 origin-left rounded-full transition-transform duration-150 motion-reduce:transition-none"
                style={tickStyle(i, ticks.length)}
              ></div>
            {/each}

            {#if ticks.length > 0}
              <!-- Position dot: sits IN the tick column, x-centered on the
                   resting tick lines, centered in the gap between the two
                   ticks the reader is between, and hops to the next gap on
                   reaching the next message. Shows ONLY while no user message
                   is on screen — whenever one is, the current tick's fill is
                   the position claim and the dot yields (the sync module owns
                   that exclusivity). Smaller and dimmer than the fill on
                   purpose: it is the between-messages state, not the primary
                   marker. style.top and visibility are written imperatively
                   by the sync module; born hidden so it never paints before
                   the first sync. -->
              <div
                bind:this={markerEl}
                class="absolute h-[3px] w-[3px] -translate-x-1/2 -translate-y-1/2 rounded-full bg-accent/75"
                style={MARKER_STYLE}
                data-testid="nav-rail-marker"
              ></div>
            {/if}
          </div>
        </div>
      </div>
    </div>

    {#if previewCard}
      <!-- Turn preview. Anchored to the hovered tick's position within
           the rail window; cards near the window's edges flip instead
           of clipping. Selectable on purpose — mouseleave keeps the
           hover while the pointer is anywhere in the container, so text
           can be selected without the card vanishing. -->
      <div
        role="tooltip"
        class="pointer-events-auto absolute z-40 w-80 max-w-[min(20rem,60vw)] cursor-text select-text rounded-lg border border-border-subtle bg-card p-3 shadow-sheet"
        style={previewCardStyle(previewCard)}
        onmouseleave={handleHoverLeave}
        data-testid="nav-rail-preview"
      >
        <p class="line-clamp-2 text-xs font-medium text-text-primary">{previewCard?.userText ?? ''}</p>
        {#if previewCard?.assistantText}
          <p class="mt-1.5 line-clamp-3 text-xs text-text-secondary">{previewCard?.assistantText ?? ''}</p>
        {/if}
      </div>
    {/if}
  </div>
{/if}

<style>
  /* Theme roles, not element opacity: custom themes own every color and idle
     ticks create no opacity effect nodes. Current wins over hover because the
     viewport position is the rail's authoritative claim. None transitions. */
  :global(.nav-rail-tick) {
    background-color: var(--color-border);
  }

  :global(.nav-rail-tick[data-hovered='true']) {
    background-color: var(--color-border-strong);
  }

  :global(.nav-rail-tick[data-current='true']) {
    background-color: var(--color-accent);
  }
</style>
