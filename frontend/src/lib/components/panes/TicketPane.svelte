<script module lang="ts">
  import { errString } from '../../utils/errors';
  import { createCachedComponentLoader } from '../../utils/lazyComponent';

  // The ticket's code loads on the first ticket pane; a later pane renders
  // it at once.
  const bodyLoader = createCachedComponentLoader(() => import('../issues/TicketPaneBody.svelte'));
</script>

<script lang="ts">
  // A ticket in a pane of its own (stores/ticketPanes.svelte.ts). PaneHost
  // owns the section around it; this component owns the render boundary
  // and the lazily loaded body, which is the Issues chunk's. Every state of
  // the pane wears the shared pane header (ToolPaneHeader: its title the
  // drag handle, maximize and close): this component's while the body
  // loads, fails to load, or there is no ticket to show (a saved ticket
  // that did not read back), and the body's own after.
  import RenderBoundary from '../shared/RenderBoundary.svelte';
  import ToolPaneHeader from './ToolPaneHeader.svelte';
  import { attachedBackendEntry } from '../../stores/attachedBackends.svelte';
  import { computerHasSetting, hasComputerSettings } from '../../stores/settings.svelte';
  import { openSettingsOverlay } from '../../stores/settingsOverlay.svelte';
  import { ticketPaneRecord } from '../../stores/ticketPanes.svelte';
  import { trackersOffOn, trackersOn } from '../../stores/trackers.svelte';
  import { HOME_BACKEND } from '../../transport/backendKey';

  interface Props {
    paneId: string;
    onPaneDragStart?: (event: DragEvent) => void;
  }

  let { paneId, onPaneDragStart }: Props = $props();
  const record = $derived(ticketPaneRecord(paneId));
  const known = $derived(record !== null);
  const featureDisabled = $derived.by(() => {
    if (record === null) return false;
    const backend = record.ticket.ref.backend;
    if (attachedBackendEntry(backend) === undefined) return false;
    if (!computerHasSetting('issueTrackersEnabled', backend)) return false;
    if (backend !== HOME_BACKEND && !hasComputerSettings(backend)) return false;
    return !trackersOn(backend);
  });

  let Body = $state.raw(bodyLoader.peek());
  let loadError = $state.raw<unknown>(null);
  $effect(() => {
    if (!known || featureDisabled || Body) return;
    let current = true;
    bodyLoader.load().then(
      (component) => { if (current) Body = component; },
      (err: unknown) => { if (current) loadError = err; },
    );
    return () => { current = false; };
  });
</script>

<RenderBoundary label="This ticket pane" testId="pane-render-error">
  <div class="flex h-full min-h-0 flex-col" data-testid="ticket-pane">
    {#if known && !featureDisabled && Body}
      <Body {paneId} {onPaneDragStart} />
    {:else}
      <ToolPaneHeader {paneId} title={record?.ticket.seed.key || 'Ticket'} titleTestId="ticket-key" {onPaneDragStart} />
      {#if !known}
        <p class="px-4 py-6 text-sm text-fg-muted" role="status" data-testid="ticket-pane-unknown">The ticket this pane showed could not be read back from the saved layout. Close the pane and open the ticket again.</p>
      {:else if featureDisabled && record}
        <div class="flex flex-1 flex-col items-start gap-3 px-4 py-6 text-sm text-fg-muted" role="status" data-testid="ticket-pane-disabled">
          <p>{trackersOffOn(record.ticket.ref.backend)} Turn them on to view this ticket.</p>
          <button
            type="button"
            class="cursor-pointer rounded-[var(--radius-field)] border border-border-subtle px-2.5 py-1 text-xs text-fg hover:bg-surface-2/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
            onclick={() => openSettingsOverlay('experimental', record.ticket.ref.backend)}
          >
            Open Experimental settings
          </button>
        </div>
      {:else if loadError}
        <p class="px-4 py-6 text-sm text-error" role="alert" data-testid="ticket-pane-load-error">The ticket could not load: {errString(loadError)}. Reload the window to try again.</p>
      {:else}
        <p class="px-4 py-6 text-sm text-fg-muted" data-testid="ticket-pane-loading">Opening the ticket…</p>
      {/if}
    {/if}
  </div>
</RenderBoundary>
