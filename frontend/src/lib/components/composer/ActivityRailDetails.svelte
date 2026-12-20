<script lang="ts">
  import type { Snippet } from 'svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { activityRailHeight, setActivityRailHeight, type ActivityRailSurface } from '../../stores/liveTodoState.svelte';
  import { activityHeightClass } from '../../utils/composerHeightClass';
  import { createLifetime } from '../../utils/lifetime';
  import { clamp } from '../../utils/math';
  import { createResizeGesture } from '../../utils/resizeGesture.svelte';
  import { viewportSize } from '../../utils/viewportSize';

  // All open sections share one height budget. Short lists still size to
  // their content. A smaller viewport clamps the cap without losing the
  // height the reader chose before opening the keyboard.
  let { open, threadId, surface = 'thread', children }: {
    open: boolean;
    threadId: string | null;
    surface?: ActivityRailSurface;
    children: Snippet;
  } = $props();
  let viewport = $state(viewportSize().height);
  const preferred = $derived(activityRailHeight(threadId, surface));
  let available = $state(Infinity);
  const maximum = $derived(Math.min(available, Math.floor(viewport * (isCompactLayout() ? 0.35 : 0.5))));
  const minimum = $derived(Math.min(72, maximum));
  const limit = $derived(clamp(preferred ?? Math.min(208, Math.round(viewport / 4)), minimum, maximum));
  let contentHeight = $state(0);
  const height = $derived(Math.min(contentHeight, limit));

  const resize = createResizeGesture(() => ({
    axis: 'y',
    cursor: 'row-resize',
    currentSize: height,
    minSize: minimum,
    maxSize: maximum,
    direction: -1,
    onResizeLive: px => setActivityRailHeight(threadId, surface, px),
    onResizeEnd: () => {},
  }));

  function trackViewport(panel: HTMLDivElement) {
    const life = createLifetime();
    const measure = () => { viewport = viewportSize().height; };
    measure();
    life.listen(window.visualViewport ?? window, 'resize', measure, { passive: true });

    // The composer floats over the timeline. Exclude the whole panel from
    // the measurement so resizing it cannot feed back into its own limit.
    // Leave 48px of transcript plus space for the grip.
    const overlay = panel.closest<HTMLElement>('[data-composer-overlay]');
    const timeline = overlay?.parentElement;
    if (overlay && timeline) {
      const observer = life.observe(new ResizeObserver(() => {
        const rest = overlay.offsetHeight - panel.offsetHeight;
        available = Math.max(72, timeline.clientHeight - rest - 66);
      }), timeline);
      observer.observe(overlay);
    }
    return life.dispose;
  }

  function onKeyDown(event: KeyboardEvent) {
    let next: number;
    switch (event.key) {
      case 'ArrowUp': next = height + 24; break;
      case 'ArrowDown': next = height - 24; break;
      case 'Home': next = minimum; break;
      case 'End': next = maximum; break;
      default: return;
    }
    event.preventDefault();
    setActivityRailHeight(threadId, surface, clamp(next, minimum, maximum));
  }
</script>

{#if open}
  <div {@attach trackViewport} data-activity-rail-panel={surface === 'thread' ? '' : undefined} class={surface === 'thread' ? 'overflow-hidden rounded-t-[var(--radius-composer)] border-x border-t border-border-subtle bg-card' : undefined}>
    {#if contentHeight > minimum && maximum > minimum}
      <!-- svelte-ignore a11y_no_noninteractive_tabindex, a11y_no_noninteractive_element_interactions (focusable window splitter) -->
      <div
        {@attach () => resize.destroy}
        role="separator"
        aria-label="Resize activity"
        aria-orientation="horizontal"
        aria-valuemin={minimum}
        aria-valuemax={maximum}
        aria-valuenow={height}
        tabindex="0"
        class="group/grip relative z-10 flex h-2 cursor-row-resize touch-none select-none items-center justify-center outline-none compact:h-4"
        onpointerdown={resize.onPointerDown}
        onpointermove={resize.onPointerMove}
        onpointerup={resize.endDrag}
        onpointercancel={resize.endDrag}
        onkeydown={onKeyDown}
        ondblclick={() => setActivityRailHeight(threadId, surface, null)}
      >
        <span
          class="h-0.5 w-9 rounded-full transition-colors group-hover/grip:bg-accent group-focus-visible/grip:bg-accent compact:h-1 {resize.dragging ? 'bg-accent' : 'bg-border-strong'}"
        ></span>
      </div>
    {/if}
    <div
      class="details relative overflow-y-auto overscroll-contain [overflow-wrap:anywhere] {activityHeightClass(limit)}"
      data-testid="activity-rail-details"
    >
      <div bind:clientHeight={contentHeight}>
        {@render children()}
      </div>
    </div>
  </div>
{/if}

<style>
  .details {
    max-height: var(--activity-height);
    /* Reserve the section label and the row above a nested output. */
    --activity-digest-height: max(3rem, var(--activity-height) - 7rem);
  }
</style>
