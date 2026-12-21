<script lang="ts">
  // Controls precede the status and duration columns so both stay aligned.
  import type { Snippet } from 'svelte';

  interface DurationSlot {
    testId: string;
    label: string;
  }

  interface Props {
    statusSlotTestId: string;
    duration?: DurationSlot;
    class?: string;
    status?: Snippet;
    actions?: Snippet;
  }

  let {
    statusSlotTestId,
    duration,
    class: className = '',
    status,
    actions,
  }: Props = $props();
</script>

<span class="flex shrink-0 items-center gap-2 compact:gap-1 {className}" data-tool-header-meta>
  {#if actions}
    {@render actions()}
  {/if}

  <span
    class="inline-flex min-w-5 compact:min-w-3 shrink-0 items-center justify-center"
    data-testid={statusSlotTestId}
  >
    {#if status}
      {@render status()}
    {/if}
  </span>

  {#if duration}
    <span
      class="ao-hover-reveal shrink-0 inline-block min-w-[3rem] compact:min-w-[2rem] text-right tabular-nums text-[0.625rem] text-fg-hint opacity-70 transition-opacity"
      data-testid={duration.testId}
    >
      {duration.label}
    </span>
  {/if}
</span>
