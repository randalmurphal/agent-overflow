<script lang="ts">
  // A computer's stable ID, the one a workflow's `computer:` names it by.
  // Quiet and copyable: people paste it into a definition rather than read it.
  import CopyButton from '../primitives/CopyButton.svelte';
  import type { BackendKey } from '../../transport/backendKey';
  import { backendComputerId } from '../../stores/attachedBackends.svelte';
  import { addToast } from '../../stores/toast.svelte';

  let { backend }: { backend: BackendKey } = $props();
  let id = $derived(backendComputerId(backend));
</script>

{#if id}
  <div class="mt-1 flex min-w-0 items-center gap-1 text-[0.6875rem] text-fg-hint" data-testid="computer-id">
    <span class="shrink-0">ID</span>
    <code class="min-w-0 select-all font-mono" title="Workflows place work on this computer with computer: and this ID">{id}</code>
    <CopyButton text={id} label="Copy computer ID" size="xs" iconSize={12} onError={() => addToast('error', 'Failed to copy')} />
  </div>
{/if}
