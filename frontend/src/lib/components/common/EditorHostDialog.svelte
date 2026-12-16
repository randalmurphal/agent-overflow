<script lang="ts">
  import { editorHostChoice } from '../../stores/editorHost.svelte';
  import { ListSSHConfigHosts } from '../../stores/bindings';
  import { attachedBackendNameNow } from '../../stores/attachedBackends.svelte';
  import { errString } from '../../utils/errors';
  import Modal from '../primitives/Modal.svelte';
  import Button from '../primitives/Button.svelte';
  import { INPUT_CLASS } from '../settings/styles';

  const choice = $derived(editorHostChoice());
  const id = $props.id();
</script>

{#if choice}
  {#key choice}
    {@const request = choice}
    <Modal open title="Editor SSH host" width="sm" onClose={() => request.finish()}>
      <form class="flex flex-col gap-3" onsubmit={(event) => {
        event.preventDefault();
        const value = new FormData(event.currentTarget).get('alias');
        if (typeof value === 'string') request.finish(value);
      }}>
        <label for={id}>SSH host for {attachedBackendNameNow(request.backend) ?? request.backend}</label>
        <input id={id} list="{id}-hosts" name="alias" required maxlength="255" pattern="[a-zA-Z0-9_][a-zA-Z0-9_.\-]*"
          placeholder="SSH config alias or hostname" class={INPUT_CLASS} value={request.previous} />
        {#await ListSSHConfigHosts() then hosts}
          <datalist id="{id}-hosts">{#each hosts as host (host)}<option value={host}></option>{/each}</datalist>
        {:catch err}
          <p class="text-xs text-error">{errString(err)}</p>
        {/await}
        <div class="flex justify-end gap-2">
          <Button onclick={() => request.finish()}>Cancel</Button>
          <Button type="submit">{request.previous ? 'Save' : 'Save and open'}</Button>
        </div>
      </form>
    </Modal>
  {/key}
{/if}
