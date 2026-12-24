<script lang="ts">
  import type { ProviderContext } from '../../../../bindings/agent-overflow/internal/app/models';
  import type { Preference } from '../../../../bindings/agent-overflow/internal/provider/contextpolicy/models';
  import type { ProviderDefinition } from '../../providers/catalog';
  import type { Thread } from '../../types/models';
  import { GetThreadContext, SetThreadContext } from '../../stores/bindings';
  import { syncThreadReply } from '../../stores/panes.svelte';
  import { threadRowFrameMark } from '../../stores/threadRowFrames';
  import { threadScopeGrant } from '../../transport/entityScopes';
  import { userFacingError } from '../../utils/userFacingError';
  import { threshold, tokens } from './choices';
  import ContextEditor from './ContextEditor.svelte';

  let {threadId, def}: {threadId:string; def:ProviderDefinition} = $props();
  let view = $state.raw<ProviderContext>();
  let busy = $state(false);
  let loading = $state(false);
  let error = $state('');
  const row = $derived(view?.rows[0]);
  const compactAt = $derived(row ? threshold(row.effective, def.label) : '');
  const locked = $derived(threadScopeGrant('threads:operate',threadId) !== 'granted');

  $effect(() => {
    if (busy) return;
    let active = true;
    loading = true;
    GetThreadContext(threadId).then(result => {
      if (active) view = result;
    }).catch(err => {
      if (active) error = userFacingError(err);
    }).finally(() => {
      if (active) loading = false;
    });
    return () => {active = false;};
  });

  async function save(pref: Preference) {
    if (busy || loading || locked || !row) return;
    error = '';
    busy = true;
    try {
      const mark = threadRowFrameMark();
      const updated = await SetThreadContext(threadId,row.model,pref);
      syncThreadReply(updated as Thread,mark);
    } catch (err) {
      error = userFacingError(err);
    } finally {
      busy = false;
    }
  }
</script>

<div class="mt-3 w-[min(19rem,75vw)] border-t border-border-subtle pt-2">
  {#if error}<p class="text-xs text-error" role="alert">{error}</p>{/if}
  {#if view && row}
    <div class="mb-2 flex justify-between text-xs text-fg-hint">
      <span class="font-medium text-fg">This thread</span>
      <span>{row.pending ? 'Pending next turn' : 'Applies next turn'}</span>
    </div>
    {#if view.warning}<p class="text-xs text-warning">{view.warning}</p>{/if}
    <ContextEditor {def} {view} {row} busy={busy || loading || locked} {save}/>
    {#if row.pending || row.effective.capped}
      <p class="mt-2 text-xs text-fg-muted">{tokens(row.effective.window)} window · Compact at {compactAt}{row.effective.capped ? ' · capped' : ''}</p>
    {/if}
  {:else if !error}
    <p class="text-xs text-fg-hint">Reading settings…</p>
  {/if}
</div>
