<script lang="ts">
  import Button from '../primitives/Button.svelte';
  import { createLifetime } from '../../utils/lifetime';
  import { onMount } from 'svelte';
  import { terminateStoppingSession } from '../../stores/threadInterrupt.svelte';

  let { pane, turnId, canTerminate }: {
    pane: Parameters<typeof terminateStoppingSession>[0];
    turnId: string;
    canTerminate: boolean;
  } = $props();

  let visible = $state(false);
  let showAction = $state(false);
  let terminating = $state(false);
  onMount(() => {
    const life = createLifetime();
    // Ordinary interrupt acknowledgements are followed by a terminal in
    // the next frames. Avoid moving the composer for those frames.
    life.timeout(() => { visible = true; }, 250);
    life.timeout(() => { showAction = true; }, 4000);
    return life.dispose;
  });

  async function terminate() {
    terminating = true;
    try {
      await terminateStoppingSession(pane, turnId);
    } finally {
      terminating = false;
    }
  }
</script>

{#if visible}
<div data-stopping-turn class="flex flex-wrap items-center justify-between gap-2 px-4 py-2 text-xs text-fg-muted">
  <span role="status">Stopping… Waiting for the provider to finish.</span>
  {#if showAction && canTerminate}
    <Button size="sm" variant="danger-outline" disabled={terminating} onclick={terminate}>
      {terminating ? 'Terminating…' : 'Terminate session'}
    </Button>
  {/if}
</div>
{/if}
