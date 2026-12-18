<script lang="ts">
  import { onMount } from 'svelte';
  import { terminateStoppingSession } from '../../stores/threadInterrupt.svelte';

  let { pane, turnId, canTerminate }: {
    pane: Parameters<typeof terminateStoppingSession>[0];
    turnId: string;
    canTerminate: boolean;
  } = $props();

  let showAction = $state(false);
  let terminating = $state(false);
  onMount(() => {
    const timer = setTimeout(() => { showAction = true; }, 4000);
    return () => clearTimeout(timer);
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

<div class="flex flex-wrap items-center justify-between gap-2 px-4 py-2 text-xs text-fg-muted">
  <span role="status">Stopping… Waiting for the provider to finish.</span>
  {#if showAction && canTerminate}
    <button type="button" class="text-warning hover:underline" disabled={terminating} onclick={terminate}>
      {terminating ? 'Terminating…' : 'Terminate session'}
    </button>
  {/if}
</div>
