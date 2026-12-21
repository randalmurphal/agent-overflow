<script lang="ts">
  import ArrowDown from '@lucide/svelte/icons/arrow-down';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import { fade } from 'svelte/transition';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';

  interface Props {
    visible: boolean;
    onClick: () => void;
  }

  let { visible, onClick }: Props = $props();
  let compact = $derived(isCompactLayout());
</script>

{#if visible}
  <!-- Chat publishes `--composer-jump-height` (snug above the composer card
       when the rail band is clear) and `--composer-height` (full overlay);
       AgentPane sets neither so the chip sits 0.5rem above its footer.
       The surface-0 halo lives on this wrapper so Button's focus-visible
       ring (which also uses box-shadow) paints unobstructed. -->
  <div
    transition:fade={{ duration: 120 }}
    style="bottom: calc(var(--composer-jump-height, var(--composer-height, 0px)) + 0.5rem);"
    class={[
      'jump-chip absolute z-30 flex w-max rounded-full bg-surface-2',
      compact ? 'right-3' : 'inset-x-0 mx-auto',
    ].join(' ')}
  >
    <Button
      onclick={onClick}
      testId="scroll-to-bottom"
      size="sm"
      ariaLabel={compact ? 'Jump to bottom' : undefined}
      title={compact ? 'Jump to bottom' : undefined}
      class={[
        'rounded-full! border-border-strong/75! text-fg! hover:bg-surface-3! hover:border-border-strong!',
        compact ? 'size-9! px-0!' : '',
      ].join(' ')}
    >
      {#if compact}
        <Icon icon={ArrowDown} size={16} strokeWidth={2.25} class="text-accent" />
      {:else}
        Jump to bottom
        <Icon icon={ChevronDown} size={14} strokeWidth={2.25} class="text-accent" />
      {/if}
    </Button>
  </div>
{/if}

<style>
  /* On near-black themes a dark drop shadow disappears; a tight surface-0
     halo cleanly separates scrolling transcript text from the pill border
     while --shadow-menu provides elevation on lighter grounds. */
  .jump-chip {
    box-shadow:
      0 0 0 2px var(--color-surface-0),
      0 0 0.625rem 0.125rem var(--color-surface-0),
      var(--shadow-menu);
  }
</style>
