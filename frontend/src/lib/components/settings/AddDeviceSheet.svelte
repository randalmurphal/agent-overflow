<script lang="ts">
  // The one chooser for adding a device, opened from Computers and from
  // Access & network alike so neither page has to be the right guess. It
  // only chooses: each page passes the flows it can run there (a page
  // that cannot run one omits it) and the sheet closes before running it.
  import Smartphone from '@lucide/svelte/icons/smartphone';
  import Laptop from '@lucide/svelte/icons/laptop';
  import Server from '@lucide/svelte/icons/server';
  import SquareTerminal from '@lucide/svelte/icons/square-terminal';
  import Modal from '../primitives/Modal.svelte';
  import Icon from '../primitives/Icon.svelte';

  let { open, onClose, onPhone, onComputer, onSSH, onManual }: {
    open: boolean;
    onClose: () => void;
    /** Pair a phone or tablet with a QR code or link. */
    onPhone?: () => void;
    /** Connect another computer: nearby, by address or pairing link, or let it find this one. */
    onComputer?: () => void;
    /** Install and connect a server reached over SSH. */
    onSSH?: () => void;
    /** Type an address or pairing link, or pair a headless computer. */
    onManual?: () => void;
  } = $props();

  function choose(run: () => void): void {
    onClose();
    run();
  }
</script>

{#snippet option(icon: typeof Smartphone, label: string, hint: string, run: () => void)}
  <button
    type="button"
    class="flex w-full cursor-pointer items-center gap-3 rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5 text-left transition-colors hover:border-accent/40 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 compact:select-none"
    onclick={() => choose(run)}
  >
    <span class="shrink-0 text-fg-hint"><Icon {icon} size={20} strokeWidth={1.75} /></span>
    <span class="flex min-w-0 flex-col gap-0.5">
      <span class="text-[0.75rem] font-medium text-fg">{label}</span>
      <span class="text-[0.6875rem] leading-snug text-fg-hint">{hint}</span>
    </span>
  </button>
{/snippet}

<Modal {open} title="Add a device" {onClose} width="sm">
  <div class="flex flex-col gap-2" data-testid="add-device-sheet">
    {#if onPhone}{@render option(Smartphone, 'Phone or tablet', 'Scan a QR code with its camera, or open a link', onPhone)}{/if}
    {#if onComputer}{@render option(Laptop, 'Another computer', 'Find it nearby, or let it find this computer', onComputer)}{/if}
    {#if onSSH}{@render option(Server, 'Server over SSH', 'Install and connect a computer you reach with ssh', onSSH)}{/if}
    {#if onManual}{@render option(SquareTerminal, 'Manual or headless', 'Enter an address or pairing link, or pair a computer without a screen', onManual)}{/if}
  </div>
</Modal>
