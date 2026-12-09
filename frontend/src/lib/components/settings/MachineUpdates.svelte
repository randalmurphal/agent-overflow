<script lang="ts">
  // Settings → Updates, the paired computers: one card per attached backend
  // this page can update over the wire, a supervised serve host or a
  // desktop that applies its own updates (docs/architecture/serve-mode.md
  // § Updating over the wire; docs/specs/app-update.md § Remote request),
  // then a muted row for every other attached computer. The page's own
  // computer is left out where the card above already shows it.
  //
  // The cards are `updatableMachines()`: a computer joins when its status
  // read says it can be updated, which the store issues on every hello it
  // holds `access:admin` for. Nothing here fires an RPC on mount.
  import MachineUpdateCard from './MachineUpdateCard.svelte';
  import MutedComputerRow from './MutedComputerRow.svelte';
  import { mutedComputers } from '../../stores/fleetUpdates';
  import { updatableMachines } from '../../stores/serviceUpdate.svelte';
  import { getUpdateState } from '../../stores/updates.svelte';
  import type { BackendKey } from '../../transport/backendKey';

  /** The computer the page was opened for, whose card is ringed. */
  const { highlight = null }: { highlight?: BackendKey | null } = $props();

  const local = getUpdateState();
  const machines = $derived(updatableMachines(local.supported));
  const muted = $derived(mutedComputers());
</script>

{#if machines.length > 0 || muted.length > 0}
  <div class="flex flex-col gap-3" data-testid="machine-updates">
    {#each machines as key (key)}
      <MachineUpdateCard {key} highlighted={key === highlight} />
    {/each}
    {#each muted as row (row.key)}
      <MutedComputerRow key={row.key} reason={row.reason} highlighted={row.key === highlight} />
    {/each}
  </div>
{/if}
