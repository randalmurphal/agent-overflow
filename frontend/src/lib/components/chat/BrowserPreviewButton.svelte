<script lang="ts">
  import ArrowUpRight from '@lucide/svelte/icons/arrow-up-right';
  import Globe from '@lucide/svelte/icons/globe';
  import type { PreviewButton } from '../../stores/browserPreview.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';
  import Popover from '../primitives/Popover.svelte';

  let { preview }: { preview: PreviewButton } = $props();
  let label = $derived(preview.host ? `Open ${preview.host}` : 'Open preview');
  let anchor = $state<HTMLElement>();

  function press(event: MouseEvent): void {
    if (preview.host) anchor = anchor ? undefined : event.currentTarget as HTMLElement;
    else preview.open();
  }

  function close(): void {
    anchor = undefined;
  }
</script>

<Button
  variant="tinted"
  size="xs"
  ariaLabel={label}
  title={label}
  onclick={press}
  testId="open-browser-preview"
  class="relative w-6 shrink-0 border border-accent/30 px-0 compact:w-9 compact:px-0"
>
  {#snippet children()}
    <Icon icon={Globe} size={isCompactLayout() ? 16 : 12} />
    <span class="absolute right-0.5 top-0.5 size-1.5 rounded-full bg-accent ring-1 ring-surface-0 compact:right-1 compact:top-1" aria-hidden="true"></span>
  {/snippet}
</Button>

{#if preview.host && anchor}
  <Popover open {anchor} placement="bottom-end" role="dialog" ariaLabel="Open in browser" onClose={close} restoreFocusTo={anchor}>
    <div class="max-w-[min(20rem,calc(100vw-1rem))] rounded-[var(--radius-control)] border border-border-subtle bg-surface-1 p-3 text-xs text-fg shadow-menu">
      <div class="text-fg-muted">Open in browser</div>
      <div class="mt-1 font-medium [overflow-wrap:anywhere]">{preview.host}</div>
      <div class="mt-3 flex justify-end gap-2">
        <Button variant="ghost" autofocus onclick={close}>Cancel</Button>
        <Button variant="primary" onclick={() => { close(); preview.open(); }}>
          Open <Icon icon={ArrowUpRight} size={14} />
        </Button>
      </div>
    </div>
  </Popover>
{/if}
