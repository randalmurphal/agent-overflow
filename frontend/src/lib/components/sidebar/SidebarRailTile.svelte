<script lang="ts">
  // One tile of the collapsed rail: a mark, the one status its threads roll
  // up to, and a ring while the focused pane shows one of them.
  import type { Snippet } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import type { Thread } from '../../types/models';
  import { createStatusRollup, threadShownIn } from './sidebarModel.svelte';

  interface Props {
    /** What the tile stands for, as its rows' header names it. */
    name: string;
    threads: readonly Thread[];
    pane: ThreadPane | null;
    /** The tile's part of the sidebar is open beside the rail. */
    open: boolean;
    testId: string;
    projectId?: string;
    onPress: (tile: HTMLElement) => void;
    onHover?: (event: PointerEvent, tile: HTMLElement) => void;
    onLeave?: (event: PointerEvent) => void;
    onMenu?: (tile: HTMLElement) => void;
    /** The 2rem mark. */
    children: Snippet;
  }

  let { name, threads, pane, open, testId, projectId, onPress, onHover, onLeave, onMenu, children }: Props = $props();

  const statusRollup = createStatusRollup(() => threads);
  let rollup = $derived(statusRollup.current);
  let active = $derived(threadShownIn(pane, threads) !== null);
  let label = $derived(rollup ? `${name} · ${rollup.pill.label}` : name);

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
<button
  type="button"
  class={[
    'relative size-8 shrink-0 cursor-pointer rounded-[22%] transition-[opacity,box-shadow] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60',
    active ? 'ring-2 ring-accent ring-offset-2 ring-offset-surface-0' : open ? 'ring-2 ring-border-strong ring-offset-2 ring-offset-surface-0' : 'opacity-85 hover:opacity-100',
  ]}
  aria-label={label}
  title={open ? undefined : label}
  aria-expanded={open}
  aria-current={active ? 'true' : undefined}
  data-sidebar-peek-tile
  data-testid={testId}
  data-project-id={projectId}
  onclick={(event) => onPress(event.currentTarget)}
  onpointerenter={(event) => onHover?.(event, event.currentTarget)}
  onpointerleave={(event) => onLeave?.(event)}
  oncontextmenu={handleContextMenu}
  {@attach active && revealInRail}
>
  {@render children()}
  {#if rollup}
    <span
      class="absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full bg-surface-0 p-0.5"
      data-testid="sidebar-rail-status-dot"
      data-status={rollup.liveStatus}
    >
      <span class="block size-full rounded-full {rollup.pill.dotClass} {rollup.pill.pulse ? 'animate-pulse' : ''}"></span>
    </span>
  {/if}
</button>
