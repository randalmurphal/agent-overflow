<script lang="ts" generics="T">
  import { untrack, type Snippet } from 'svelte';
  import { createRowEstimate } from '../../utils/virtual/priors';
  import type {
    ControlledVirtualizerScrollHost,
    TimelineVirtualizerHandle,
  } from '../../utils/virtual/types';
  import { createUseStickToBottomController } from '../../utils/scroll/index.svelte';
  import { createContentGeometryNotifier } from '../../utils/scroll/contentGeometryNotifier';
  import { nestedScroll } from '../../utils/scroll/wheelAttribution';
  import TimelineVirtualizer from '../virtual/TimelineVirtualizer.svelte';
  import OverlayScrollbar from '../shared/OverlayScrollbar.svelte';
  import type { PaneScrollController } from '../../stores/threadPaneShared';
  import { createClipWindowController } from './clipWindowController';

  let {
    nodes,
    getKey,
    depth,
    live,
    maxHeight = 'min(50vh, 20rem)',
    renderNode,
    windowOwner,
  }: {
    nodes: T[];
    getKey: (node: T) => string;
    depth: number;
    live: boolean;
    /** CSS max-height of the clip's viewport. */
    maxHeight?: string;
    renderNode: Snippet<[T, number]>;
    windowOwner?: {
      attach(controller: PaneScrollController): void;
      detach(controller: PaneScrollController): void;
      itemIds(node: T): Iterable<string>;
    };
  } = $props();

  const IS_HAPPY_DOM =
    import.meta.env.MODE === 'test' && typeof window !== 'undefined' && 'happyDOM' in window;
  const estimate = createRowEstimate({ defaultSize: 36 });
  const scrollbarGeometry = createContentGeometryNotifier();
  const stick = createUseStickToBottomController({
    liveContentActive: () => live,
    externalContentGeometry: true,
    onContentGeometryProcessed: scrollbarGeometry.notify,
    onScrollTopWritten: (top, kind) => listRef?.noteScrollTopWritten(top, kind),
  });
  // A clip follows while near the bottom, not only while strictly sticky,
  // so it tracks a reading anchor only once the reader leaves that zone.
  const scrollHost: ControlledVirtualizerScrollHost = {
    ...stick.virtualizerHost,
    trackReadingAnchor: () => !stick.isAtBottom || stick.escapedFromLock,
  };

  let scrollEl = $state<HTMLElement | undefined>();
  let listRef = $state<TimelineVirtualizerHandle | undefined>();
  let fadedTop = $state(false);

  // Both attachments run on the scroller. The virtualizer inside it binds
  // `listRef` before they first run, and they read it tracked, so a list that
  // is not bound yet defers them to the flush that binds it.
  function registerClipWindow(): (() => void) | undefined {
    const owner = windowOwner;
    const list = listRef;
    if (!owner || !list) return;
    const controller = createClipWindowController({ stick, list, nodes: () => nodes, itemIds: owner.itemIds });
    untrack(() => owner.attach(controller));
    return () => owner.detach(controller);
  }

  function followClip(scroll: HTMLElement): (() => void) | undefined {
    const list = listRef;
    if (!list) return;
    // Geometry is a subscription taken AFTER attach — never a
    // fire-and-forget wire — so a sample the virtualizer published
    // before this effect ran replays into an attached controller
    // instead of being dropped and deduped away (the 2026-08-29
    // populated-first-mount class; deliverContentGeometry throws on a
    // detached delivery in dev).
    const unsubscribe = untrack(() => {
      stick.attach(scroll);
      // A newly expanded digest starts at its newest activity. The scroller
      // carries its height cap from its first render (the virtualizer also
      // applies it, a flush later), so this claim lands on the capped
      // bottom. Claiming it before rows finish measuring also makes later
      // live growth use the same spring as the main timeline.
      stick.forceStick();
      return list.subscribeContentGeometry(stick.deliverContentGeometry);
    });
    return () => {
      unsubscribe();
      stick.detach();
    };
  }

  function handleScroll(offset: number): void {
    fadedTop = offset > 1;
  }
</script>

<div class="relative" data-testid="subagent-group-scroll-host">
  <div
    bind:this={scrollEl}
    class="activity-run-clip pane-scroll-surface overflow-y-auto overflow-x-hidden [overflow-anchor:none]"
    use:nestedScroll
    {@attach registerClipWindow}
    {@attach followClip}
    data-testid="subagent-group-scroll"
    data-scroll-owner="controller"
    style={`max-height:${maxHeight}`}
  >
    <TimelineVirtualizer
      bind:this={listRef}
      scrollRef={scrollEl}
      intrinsicViewportMaxHeight={maxHeight}
      data={nodes}
      {getKey}
      {estimate}
      bufferSize={480}
      renderAll={IS_HAPPY_DOM}
      onscroll={handleScroll}
      {scrollHost}
    >
      {#snippet children(node)}
        {@render renderNode(node, depth)}
      {/snippet}
    </TimelineVirtualizer>
  </div>
  <div
    aria-hidden="true"
    class="scroll-top-fade right-0"
    class:opacity-0={!fadedTop}
    style="--scroll-top-fade-depth:24px"
    data-testid="subagent-group-top-fade"
  ></div>
  <OverlayScrollbar
    target={scrollEl}
    contentGeometry={scrollbarGeometry}
    ariaLabel="Scroll agent activity"
    ownerDrivenPosition={() => stick.positionOwnerDriven}
    control={stick.overlayScrollbarControl}
  />
</div>
