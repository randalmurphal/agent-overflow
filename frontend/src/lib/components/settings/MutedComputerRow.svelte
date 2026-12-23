<script lang="ts">
  // An attached computer Settings → Updates cannot update from here
  // (`stores/fleetUpdates.ts#mutedComputers`): not connected, without this
  // session's admin grant, on a build without remote updates, or not
  // answered yet. A calm row that says which in the words its Computers
  // row uses, never an error, with the way to its connection details
  // while it is offline.
  import { untrack } from 'svelte';
  import Button from '../primitives/Button.svelte';
  import { attachedBackendEntry, backendDisplayName, backendOfflineLabel } from '../../stores/attachedBackends.svelte';
  import { computerConnectionDetailsAvailable } from '../../stores/computerConnectionDetails';
  import type { MutedReason } from '../../stores/fleetUpdates';
  import { machineUpdate } from '../../stores/serviceUpdate.svelte';
  import { openComputerConnectionDetails } from '../../stores/settingsOverlay.svelte';
  import { getTransportHelloFor } from '../../stores/transportStatus.svelte';
  import type { BackendKey } from '../../transport/backendKey';

  const { key, reason, highlighted = false }: { key: BackendKey; reason: MutedReason; highlighted?: boolean } = $props();

  const entry = $derived(attachedBackendEntry(key));
  const name = $derived(entry ? backendDisplayName(entry) : '');
  const m = $derived(machineUpdate(key));
  const version = $derived(
    reason === 'self-outdated'
      ? (getTransportHelloFor(key)?.bundleVersion || '')
      : (m.status?.currentVersion || getTransportHelloFor(key)?.bundleVersion || ''),
  );
  const why = $derived.by(() => {
    switch (reason) {
      case 'refused':
        return 'Not connected';
      case 'offline':
        return backendOfflineLabel(key);
      case 'self-outdated':
        return 'App update required';
      case 'admin':
        return 'Admin access required to manage updates';
      case 'connecting':
        return 'Connecting…';
      case 'checking':
        return 'Checking…';
      default:
        return m.loadError || 'Remote updates unavailable';
    }
  });
  const details = $derived(reason === 'offline' && computerConnectionDetailsAvailable(key));

  function reveal(node: HTMLElement): void {
    if (highlighted) untrack(() => node.scrollIntoView({ block: 'nearest' }));
  }
</script>

<div
  class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 rounded-[var(--radius-field)] border px-4 py-2 {highlighted ? 'border-accent/40 ring-2 ring-accent/40' : 'border-border-subtle'}"
  data-testid="muted-computer"
  data-backend={key}
  data-reason={reason}
  data-highlighted={highlighted || undefined}
  {@attach reveal}
>
  <div class="flex min-w-0 flex-col gap-0.5">
    <span class="truncate text-[0.75rem] font-medium text-fg-muted">{name}</span>
    {#if version}<span class="text-[0.6875rem] tabular-nums text-fg-hint">Running {version}</span>{/if}
    <span class="text-[0.6875rem] text-fg-hint" data-testid="muted-computer-reason">{why}</span>
  </div>
  {#if details}
    <Button variant="ghost" size="xs" onclick={() => openComputerConnectionDetails(key)}>Connection details →</Button>
  {/if}
</div>
