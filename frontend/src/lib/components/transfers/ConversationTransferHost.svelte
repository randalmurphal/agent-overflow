<script lang="ts">
  import { closeConversationTransfer, pendingConversationTransfer } from '../../stores/conversationTransfers.svelte';
  import { retryingLoad } from '../../utils/retryingLoad';
  import { errString } from '../../utils/errors';

  const loadTransfer = retryingLoad(() => import('./ConversationTransferDialog.svelte'));
  let request = $derived(pendingConversationTransfer());
</script>

{#if request?.open}
  {#key request.operationID}
    {#await loadTransfer() then { default: ConversationTransferDialog }}
      <ConversationTransferDialog {request} />
    {:catch err}
      <button class="fixed inset-0 z-50 bg-surface-1 text-error" onclick={closeConversationTransfer}>
        Could not load transfer. {errString(err)}
      </button>
    {/await}
  {/key}
{/if}
