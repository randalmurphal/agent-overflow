<script lang="ts">
  // Set up a computer from another one. Three optional steps, each started
  // by its own button and each repeatable; nothing here is recorded. The
  // destination is fixed for the dialog's life, and every step captures the
  // source chosen when it starts (stores/computerSetup.svelte.ts).
  import { untrack } from 'svelte';
  import Modal from '../primitives/Modal.svelte';
  import Button from '../primitives/Button.svelte';
  import { SELECT_CLASS } from './styles';
  import type { BackendKey } from '../../transport/backendKey';
  import {
    closeComputerSetup,
    defaultSetupSource,
    setupComputerName,
    setupSources,
  } from '../../stores/computerSetup.svelte';
  import { getAttachedBackends } from '../../stores/attachedBackends.svelte';
  import SetupPreferences from './SetupPreferences.svelte';
  import SetupProjects from './SetupProjects.svelte';
  import SetupSignIn from './SetupSignIn.svelte';

  let { destination: destinationProp }: { destination: BackendKey } = $props();
  const destination = untrack(() => destinationProp);
  let source = $state<BackendKey | null>(untrack(() => defaultSetupSource(destination)));
  let sources = $derived(setupSources(destination));
  let destinationName = $derived(setupComputerName(destination));
  let sourceName = $derived(source === null ? '' : setupComputerName(source));
  // A destination that is removed while the dialog is open closes it; its
  // steps would only be refused.
  let attached = $derived(getAttachedBackends().some((entry) => entry.id === destination));
  $effect(() => { if (!attached) closeComputerSetup(); });
</script>

<Modal open title={`Set up ${destinationName}`} onClose={closeComputerSetup} width="lg">
  <div class="flex flex-col gap-5" data-testid="computer-setup" data-destination={destination}>
    <p class="text-xs text-fg-muted">
      Each step is optional and can be run again later from this computer's row.
      Nothing is copied until you choose it.
    </p>
    {#if sources.length === 0}
      <p class="text-xs text-fg-muted" role="status">Connect another computer here to copy preferences or projects from it.</p>
    {:else}
      <label class="flex flex-wrap items-center gap-2 text-xs text-fg">
        <span class="font-medium">Copy from</span>
        <select
          class="{SELECT_CLASS} min-w-0 flex-1"
          aria-label="Copy from"
          value={source ?? ''}
          onchange={(e) => { source = (e.currentTarget as HTMLSelectElement).value; }}
        >
          {#each sources as candidate (candidate.id)}
            <option value={candidate.id} disabled={!candidate.reachable}>
              {candidate.name}{candidate.reachable ? '' : ' (unreachable)'}
            </option>
          {/each}
        </select>
      </label>
    {/if}
    {#if source !== null}
      <SetupPreferences {source} {destination} />
      <SetupProjects {source} {destination} {sourceName} {destinationName} />
    {/if}
    <SetupSignIn {destination} {destinationName} />
  </div>
  {#snippet footer()}
    <Button variant="primary" size="sm" onclick={closeComputerSetup}>Done</Button>
  {/snippet}
</Modal>
