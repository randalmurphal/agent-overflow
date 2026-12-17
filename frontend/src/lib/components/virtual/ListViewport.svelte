<script lang="ts">
  // A classic scrollbar changes the wrap width the moment measured rows
  // start overflowing. Keep the bar outside the measured box in both states.
  import { untrack, type Snippet } from 'svelte';
  import type { HTMLAttributes } from 'svelte/elements';
  import { createLifetime } from '../../utils/lifetime';
  import { readScrollMetrics, ScrollbarGeometry } from '../../utils/scroll/overlayScrollbar';
  import { reportReaderNavigation } from '../../utils/scroll/readerInput';
  import type { OverlayScrollbarControl } from '../../utils/scroll/types';
  import type { StandaloneVirtualizerScrollHost, TimelineVirtualizerHandle } from '../../utils/virtual/types';
  import OverlayScrollbar from '../shared/OverlayScrollbar.svelte';

  type Props = HTMLAttributes<HTMLDivElement> & {
    scroller: HTMLElement | undefined;
    scrollbarLabel: string;
    overlay?: Snippet;
    after?: Snippet;
    children: Snippet;
  } & (
    | { owner: StandaloneVirtualizerScrollHost; list: Pick<TimelineVirtualizerHandle, 'subscribeContentGeometry'> | undefined }
    | { owner: OverlayScrollbarControl; list?: never }
  );

  let {
    scroller = $bindable(),
    scrollbarLabel,
    owner,
    list,
    overlay,
    after,
    children,
    class: classes,
    ...attributes
  }: Props = $props();

  const id = $props.id();
  const geometry = new ScrollbarGeometry();
  function standalone(host: StandaloneVirtualizerScrollHost): OverlayScrollbarControl {
    return {
      geometry,
      following: false,
      begin() { reportReaderNavigation(scroller); },
      scrollTo: host.applyScrollTarget,
      end() {},
    };
  }
  const control = $derived('geometry' in owner ? owner : standalone(owner));

  // The list publishes after its rows resize. Observing their common
  // parent instead would invalidate an ancestor in the same resize pass.
  function measureList(el: HTMLElement) {
    const ref = list;
    if (!ref) return;
    return untrack(() => ref.subscribeContentGeometry(() => geometry.update(readScrollMetrics(el))));
  }

  // Only content outside the measured list needs its own observation.
  function observeAfter(footer: HTMLElement) {
    const el = scroller;
    if (!el || typeof ResizeObserver === 'undefined') return;
    const life = createLifetime();
    const observer = life.observe(new ResizeObserver(() => geometry.update(readScrollMetrics(el))), footer);
    if (!list) observer.observe(el);
    return life.dispose;
  }
</script>

<div class="list-viewport relative h-full min-h-0 min-w-0 flex-1">
  {@render overlay?.()}
  <div
    {id}
    {...attributes}
    bind:this={scroller}
    {@attach measureList}
    class={['list-scroll-surface relative h-full overflow-y-auto [overflow-anchor:none] focus:outline-none', classes]}
  >
    {@render children()}
    {#if after}
      <div class="flow-root" {@attach observeAfter}>{@render after()}</div>
    {/if}
  </div>
  <OverlayScrollbar
    target={scroller}
    ariaLabel={scrollbarLabel}
    placement="pane-edge-scrollbar inset-y-0 z-20"
    {control}
  />
</div>
