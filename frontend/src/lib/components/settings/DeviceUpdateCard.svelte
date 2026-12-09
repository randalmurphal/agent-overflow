<script lang="ts">
  // One device on Settings → Updates: this computer, this phone or a
  // paired computer. Every card has the same header (the device's name, a
  // badge, what it runs, and its actions), the flow's body below it, and an
  // optional footer row (Other versions). A card opened from a computer's
  // update pill (`highlighted`) scrolls into view and is ringed.
  import { untrack, type Snippet } from 'svelte';

  interface Props {
    name: string;
    badge?: string;
    /** What the device runs, under its name. */
    detail: Snippet;
    actions?: Snippet;
    children?: Snippet;
    footer?: Snippet;
    testId: string;
    backend?: string;
    highlighted?: boolean;
  }

  const { name, badge, detail, actions, children, footer, testId, backend, highlighted = false }: Props = $props();

  function reveal(node: HTMLElement): void {
    if (highlighted) untrack(() => node.scrollIntoView({ block: 'nearest' }));
  }
</script>

<section
  class="flex flex-col gap-3 rounded-[var(--radius-field)] border bg-surface-0/40 px-4 py-3 {highlighted ? 'border-accent/40 ring-2 ring-accent/40' : 'border-border-subtle'}"
  data-testid={testId}
  data-backend={backend}
  data-highlighted={highlighted || undefined}
  {@attach reveal}
>
  <div class="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
    <div class="flex min-w-0 flex-col gap-0.5">
      <span class="flex min-w-0 items-center gap-2">
        <span class="truncate text-[0.8125rem] font-medium text-fg">{name}</span>
        {#if badge}
          <span class="shrink-0 rounded-full bg-surface-2 px-1.5 py-px text-[0.625rem] font-medium text-fg-muted">{badge}</span>
        {/if}
      </span>
      {@render detail()}
    </div>
    {#if actions}
      <div class="flex flex-wrap items-center justify-end gap-2">{@render actions()}</div>
    {/if}
  </div>
  {@render children?.()}
  {#if footer}
    <div class="border-t border-border-subtle pt-2">{@render footer()}</div>
  {/if}
</section>
