<script lang="ts">
  // Settings → Updates, the paired computers: one card per attached backend
  // this page can update over the wire, a supervised serve host or a
  // desktop that applies its own updates (docs/architecture/serve-mode.md
  // § Updating over the wire; docs/specs/app-update.md § Remote request).
  // The page's own computer is left out where the section above already
  // shows it, so a desktop with nothing else paired renders nothing here.
  //
  // The list is `updatableMachines()`: a computer joins when its status
  // read says it can be updated, which the store issues on every hello it
  // holds `access:admin` for. Nothing here fires an RPC on mount.
  import MachineUpdateCard from './MachineUpdateCard.svelte';
  import { updatableMachines } from '../../stores/serviceUpdate.svelte';
  import { getUpdateState } from '../../stores/updates.svelte';

  const local = getUpdateState();
  const machines = $derived(updatableMachines(local.supported));
</script>

{#if machines.length > 0}
  <section class="flex flex-col gap-3" data-testid="machine-updates">
    <div class="flex flex-col gap-0.5">
      <span class="text-[0.8125rem] font-semibold text-fg">Computers</span>
      <p class="text-[0.71875rem] text-fg-muted">
        Paired computers install the version you pick and restart into it. One that fails to come
        back up is rolled back.
      </p>
    </div>
    {#each machines as key (key)}
      <MachineUpdateCard {key} />
    {/each}
  </section>
{/if}
