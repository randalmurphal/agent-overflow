<script lang="ts">
  // A classic scrollbar changes the wrap width the moment measured rows
  // start overflowing. Keep the bar outside the measured box in both states.
  import { untrack, type Snippet } from 'svelte';
  import type { HTMLAttributes } from 'svelte/elements';
  import { createLifetime } from '../../utils/lifetime';
  import type { StandaloneListHost } from '../../utils/scroll/list';
  import { readScrollMetrics, ScrollbarGeometry } from '../../utils/scroll/overlayScrollbar';
  import { reportReaderNavigation } from '../../utils/scroll/readerInput';
  import type { OverlayScrollbarControl } from '../../utils/scroll/types';
  import OverlayScrollbar from '../shared/OverlayScrollbar.svelte';

  type Props = HTMLAttributes<HTMLDivElement> & {
    scroller: HTMLElement | undefined;
    scrollbarLabel: string;
    overlay?: Snippet;
    after?: Snippet;
    children: Snippet;
  } & (
    | { owner: StandaloneListHost; onGeometry?: () => void }
    | { owner: OverlayScrollbarControl; onGeometry?: never }
  );

  let {
    scroller = $bindable(),
    scrollbarLabel,
    owner,
    onGeometry,
    overlay,
    after,
    children,
    class: classes,
    ...attributes
  }: Props = $props();

  const id = $props.id();
  const geometry = new ScrollbarGeometry();
  function standalone(host: StandaloneListHost): OverlayScrollbarControl {
    return {
      geometry,
      following: false,
      restoreRange: host.restoreRange,
      begin() { reportReaderNavigation(scroller); },
      scrollTo: host.applyScrollTarget,
      end() {},
    };
  }
  const control = $derived('geometry' in owner ? owner : standalone(owner));

  // The list publishes after its rows resize. Observing their common
  // parent instead would invalidate an ancestor in the same resize pass.
  function measureList(el: HTMLElement) {
    const host = owner;
    if (!('observeList' in host)) return;
    const measure = () => geometry.update(readScrollMetrics(el));
    return untrack(() => host.observeList(list => {
      if (list) return list.subscribeContentGeometry(() => {
        measure();
        onGeometry?.();
      });
      // Empty columns and sections have only a footer. Return viewport
      // observation to the list as soon as it mounts.
      if (typeof ResizeObserver === 'undefined') return;
      const life = createLifetime();
      life.observe(new ResizeObserver(measure), el);
      return life.dispose;
    }));
  }

  // Only content outside the measured list needs its own observation.
  function observeAfter(footer: HTMLElement) {
    const el = scroller;
    if (!el || typeof ResizeObserver === 'undefined') return;
    const life = createLifetime();
    life.observe(new ResizeObserver(() => geometry.update(readScrollMetrics(el))), footer);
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
