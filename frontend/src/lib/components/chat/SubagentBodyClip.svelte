<script lang="ts" generics="T">
  import { untrack, type Snippet } from 'svelte';
  import { createRowEstimate } from '../../utils/virtual/priors';
  import type {
    ControlledVirtualizerScrollHost,
    TimelineVirtualizerHandle,
  } from '../../utils/virtual/types';
  import { createUseStickToBottomController } from '../../utils/scroll/index.svelte';
  import { nestedScroll } from '../../utils/scroll/wheelAttribution';
  import TimelineVirtualizer from '../virtual/TimelineVirtualizer.svelte';
  import OverlayScrollbar from '../shared/OverlayScrollbar.svelte';
  import type { PaneScrollController } from '../../stores/threadPaneShared';
  import { createClipWindowController } from './clipWindowController';

  let {
    nodes,
    getKey,
    depth,
    maxHeight = 'min(50vh, 20rem)',
    renderNode,
    windowOwner,
  }: {
    nodes: T[];
    getKey: (node: T) => string;
    depth: number;
    /** CSS max-height of the clip's viewport. */
    maxHeight?: string;
    renderNode: Snippet<[T, number]>;
    windowOwner?: {
      readonly lastLiveContentAt: number | undefined;
      attach(controller: PaneScrollController): void;
      detach(controller: PaneScrollController): void;
      itemIds(node: T): Iterable<string>;
    };
  } = $props();

  const IS_HAPPY_DOM =
    import.meta.env.MODE === 'test' && typeof window !== 'undefined' && 'happyDOM' in window;
  const estimate = createRowEstimate({ defaultSize: 36 });
  const stick = createUseStickToBottomController({
    lastLiveContentAt: () => windowOwner?.lastLiveContentAt,
  });
  // A layout pause inside a clip leaves the bottom edge in charge.
  const scrollHost: ControlledVirtualizerScrollHost = {
    ...stick.virtualizerHost,
    followsBottom: () => stick.owner === 'following',
  };

  let scrollEl = $state<HTMLElement | undefined>();
  let listRef = $state<TimelineVirtualizerHandle | undefined>();
  let fadedTop = $state(false);

  function registerClipWindow(): (() => void) | undefined {
    const owner = windowOwner;
    const list = listRef;
    if (!owner || !list) return;
    const controller = createClipWindowController({ stick, list, nodes: () => nodes, itemIds: owner.itemIds });
    untrack(() => owner.attach(controller));
    return () => owner.detach(controller);
  }

  function followClip(scroll: HTMLElement): () => void {
    stick.attach(scroll, 'virtualizer');
    // A newly expanded digest starts at its newest activity. Its cap is
    // already present on the first render, before the list measures rows.
    untrack(() => stick.jumpToBottom());
    return () => stick.detach();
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
    ariaLabel="Scroll agent activity"
    control={stick.overlayScrollbarControl}
  />
</div>
