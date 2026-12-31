<script lang="ts">
  // One tile of the collapsed rail: a mark, disjoint waiting-count and
  // activity-dot signals, and a left-edge pill/tick for pane presence.
  import type { Snippet } from 'svelte';
  import { isThreadOpen } from '../../stores/panes.svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import type { Thread } from '../../types/models';
  import CountBadge from '../primitives/CountBadge.svelte';
  import { createRailSignals, threadShownIn } from './sidebarModel.svelte';

  interface Props {
    /** What the tile stands for, as its rows' header names it. */
    name: string;
    threads: readonly Thread[];
    pane: ThreadPane | null;
    /** The tile's part of the sidebar is open beside the rail. */
    open: boolean;
    /** Stable key identifying this tile in rail DOM order (`assistants` or project rowKey). */
    railKey: string;
    /** Digit hint ("0"–"9") shown while holding Option/Alt. */
    jumpHint?: string | null;
    testId: string;
    projectId?: string;
    onPress: (tile: HTMLElement) => void;
    onHover?: (event: PointerEvent, tile: HTMLElement) => void;
    onLeave?: (event: PointerEvent) => void;
    onMenu?: (tile: HTMLElement) => void;
    /** The 2rem mark. */
    children: Snippet;
  }

  let { name, threads, pane, open, railKey, jumpHint = null, testId, projectId, onPress, onHover, onLeave, onMenu, children }: Props = $props();

  const railSignals = createRailSignals(() => threads);
  let signals = $derived(railSignals.current);
  let active = $derived(threadShownIn(pane, threads) !== null);
  let elsewhere = $derived(!active && threads.some((thread) => isThreadOpen(thread.id)));
  let label = $derived.by(() => {
    const parts = [name];
    if (signals.needYou > 0) parts.push(`${signals.needYou} waiting on you`);
    if (signals.activity) parts.push(signals.activity.pill.label);
    return parts.join(' · ');
  });

  function revealInRail(node: HTMLElement): void {
    node.scrollIntoView({ block: 'nearest' });
  }

  function handleContextMenu(event: MouseEvent & { currentTarget: HTMLElement }): void {
    if (!onMenu) return;
    event.preventDefault();
    event.stopPropagation();
    onMenu(event.currentTarget);
  }
</script>

<!-- `data-sidebar-peek-tile`: the open peek leaves a press here to the tile,
     which closes it or moves it on (Sidebar.svelte). -->
<div class="relative flex w-full shrink-0 justify-center">
  {#if active}
    <span
      class="rail-pill pointer-events-none absolute inset-y-0 left-0 my-auto h-4 w-[3px] rounded-r-full bg-accent"
      aria-hidden="true"
      data-testid="sidebar-rail-active-pill"
    ></span>
  {:else if elsewhere}
    <span
      class="rail-tick pointer-events-none absolute inset-y-0 left-0 my-auto h-1.5 w-[3px] rounded-r-full bg-fg-subtle"
      aria-hidden="true"
      data-testid="sidebar-rail-open-tick"
    ></span>
  {/if}
  <button
    type="button"
    class={[
      'group/tile relative size-8 shrink-0 cursor-pointer rounded-[22%] transition-shadow focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60',
      open ? 'ring-1 ring-border-strong' : '',
    ]}
    aria-label={label}
    title={open ? undefined : label}
    aria-expanded={open}
    aria-current={active ? 'true' : undefined}
    data-sidebar-peek-tile
    data-rail-key={railKey}
    data-testid={testId}
    data-project-id={projectId}
    onclick={(event) => onPress(event.currentTarget)}
    onpointerenter={(event) => onHover?.(event, event.currentTarget)}
    onpointerleave={(event) => onLeave?.(event)}
    oncontextmenu={handleContextMenu}
    {@attach active && revealInRail}
  >
    <span class={['rail-tile-mark block size-full transition-opacity', active || elsewhere || open ? 'opacity-100' : 'opacity-85 group-hover/tile:opacity-100']}>
      {@render children()}
    </span>
    {#if jumpHint}
      <kbd
        class="rail-jump-hint pointer-events-none absolute -left-1 -top-1 z-10 min-w-[1rem] rounded border border-border-strong bg-surface-2 px-1 text-center font-mono text-[10px] font-semibold leading-[1.3] text-fg shadow-sheet"
        aria-hidden="true"
        data-testid="sidebar-rail-jump-hint"
      >{jumpHint}</kbd>
    {/if}
    <CountBadge
      count={signals.needYou}
      tone="warning"
      solid
      title={`${signals.needYou} waiting on you`}
      testId="sidebar-rail-need-you"
      class="rail-badge pointer-events-none absolute -right-1 -top-1"
    />
    {#if signals.activity}
      <span
        class="rail-status-dot pointer-events-none absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full bg-surface-0 p-0.5"
        data-testid="sidebar-rail-status-dot"
        data-status={signals.activity.liveStatus}
      >
        <span class="block size-full rounded-full {signals.activity.pill.dotClass} {signals.activity.pill.pulse ? 'animate-pulse' : ''}"></span>
      </span>
    {/if}
  </button>
</div>
