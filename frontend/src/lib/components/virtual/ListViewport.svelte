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
  function measureList(el: HTMLElement, footer?: HTMLElement) {
    const host = owner;
    if (!('attachViewport' in host)) return;
    const life = createLifetime();
    const measure = () => geometry.update(readScrollMetrics(el));
    const observer = footer && typeof ResizeObserver !== 'undefined'
      ? life.observe(new ResizeObserver(measure), footer)
      : undefined;
    life.add(untrack(() => host.attachViewport(() => {
      measure();
      onGeometry?.();
    }, () => {
      // When only the footer is present, its observer also measures the
      // viewport. Return that job to the list as soon as it mounts.
      observer?.observe(el);
      return () => observer?.unobserve(el);
    })));
    return life.dispose;
  }

  function measureWithFooter(footer: HTMLElement) {
    if (scroller) return measureList(scroller, footer);
  }
</script>

<div class="list-viewport relative h-full min-h-0 min-w-0 flex-1">
  {@render overlay?.()}
  <div
    {id}
    {...attributes}
    bind:this={scroller}
    {@attach after ? undefined : measureList}
    class={['list-scroll-surface relative h-full overflow-y-auto [overflow-anchor:none] focus:outline-none', classes]}
  >
    {@render children()}
    {#if after}
      <div class="flow-root" {@attach measureWithFooter}>{@render after()}</div>
    {/if}
  </div>
  <OverlayScrollbar
    target={scroller}
    ariaLabel={scrollbarLabel}
    placement="pane-edge-scrollbar inset-y-0 z-20"
    {control}
  />
</div>
