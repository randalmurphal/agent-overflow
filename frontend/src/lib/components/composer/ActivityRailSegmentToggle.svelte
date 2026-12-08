<script lang="ts">
  // An activity rail segment's toggle: icon, name, count and a pulse while
  // a row runs. While a row needs a human (`attention`) the count and the
  // dot turn amber; the count stays on every density rung, so the tint
  // shows where the pulse is hidden. A count of nothing open is left out: the Agents segment
  // shows with none open while it has Past rows or a failed read. The Background segment uses it in the composer's rail and
  // an agent pane's rail, the Agents segment in the composer's; each host
  // owns the open state and the body.
  import type { Component } from 'svelte';
  import type { LucideProps } from '@lucide/svelte';
  import { activityRailChipClasses } from './activityRailClasses';
  import Icon from '../primitives/Icon.svelte';

  let {
    icon,
    name,
    segment,
    count,
    running,
    attention = false,
    open,
    onToggle,
    controls,
    testIdPrefix = 'activity-rail',
  }: {
    icon: Component<LucideProps>;
    /** The segment's name, shown on the wide rungs. */
    name: string;
    /** The segment's test id part: `<prefix>-<segment>-toggle`. */
    segment: string;
    count: number;
    running: boolean;
    /** A row is parked on a human. */
    attention?: boolean;
    open: boolean;
    onToggle: () => void;
    /** Id of the body the toggle opens. */
    controls: string;
    testIdPrefix?: string;
  } = $props();
</script>

<button
  type="button"
  class="{activityRailChipClasses} shrink-0 text-fg-muted transition-colors hover:bg-surface-2/45 hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/35 {open ? 'bg-accent/10 text-accent' : ''}"
  onclick={onToggle}
  aria-controls={controls}
  aria-expanded={open}
  aria-label={`${count > 0 ? `${name} ${count}` : name}${attention ? ', needs attention' : ''}`}
  title={name}
  data-testid="{testIdPrefix}-{segment}-toggle"
  data-attention={attention || undefined}
>
  <Icon
    {icon}
    size={11}
    strokeWidth={2.25}
    class="shrink-0 text-fg-hint/70"
  />
  <span data-activity-rail-name>{name}</span>
  {#if count > 0}
    <span
      class="rounded-[var(--radius-field)] px-1 text-[0.625rem] font-medium {attention ? 'bg-warning/15 text-warning' : 'bg-accent/15 text-accent'}"
      data-testid="{testIdPrefix}-{segment}-count"
    >{count}</span>
  {/if}
  {#if running || attention}
    <span
      class="h-1.5 w-1.5 rounded-full {attention ? 'bg-warning' : 'bg-accent'} animate-pulse"
      aria-hidden="true"
      data-activity-rail-pulse
      data-testid="{testIdPrefix}-{segment}-pulse"
    ></span>
  {/if}
</button>
