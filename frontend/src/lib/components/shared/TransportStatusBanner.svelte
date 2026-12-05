<script lang="ts">
  import { selectedBackend } from '../../stores/selectedBackend.svelte';
  import { attachedBackendEntry } from '../../stores/attachedBackends.svelte';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import ComputerTransportStatus from './ComputerTransportStatus.svelte';
  // The strip is about a computer this frontend has. A choice that names
  // none, such as a remembered one before the catalog is known at boot, has
  // no connection of its own to report, so the page's own is shown.
  const backend = $derived.by(() => {
    const selected = selectedBackend();
    return attachedBackendEntry(selected) ? selected : HOME_BACKEND;
  });
</script>

{#key backend}
  <ComputerTransportStatus {backend} />
{/key}
