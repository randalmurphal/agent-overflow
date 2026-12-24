<script lang="ts">
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import type { ProviderContext } from '../../../../bindings/agent-overflow/internal/app/models';
  import type { Preference } from '../../../../bindings/agent-overflow/internal/provider/contextpolicy/models';
  import { settingsComputer } from './settingsComputer';
  import { GetProviderContext } from '../../stores/bindings';
  import { getProviderDefinition } from '../../providers/catalog';
  import { userFacingError } from '../../utils/userFacingError';
  import { displayModelLabel } from '../../utils/modelLabels';
  import { providerFieldId, type SettingsProvider } from './fields';
  import ContextEditor from '../context/ContextEditor.svelte';
  import { threshold, tokens } from '../context/choices';
  import Icon from '../primitives/Icon.svelte';
  import type { Settings } from '../../types/settings';

  let { provider }: { provider: SettingsProvider } = $props();
  const { getSettings, updateSettingsPatch, call } = settingsComputer();
  const def = $derived(getProviderDefinition(provider));
  let view = $state.raw<ProviderContext>();
  let expanded = $state('');
  let error = $state('');
  let busy = $state(false);
  let loading = $state(false);
  const legacy = $derived.by(() => {
    const {standardCompactKey,extendedCompactKey} = def.settings;
    const settings = getSettings();
    const standard = standardCompactKey ? settings[standardCompactKey] : 90;
    const extended = extendedCompactKey ? settings[extendedCompactKey] : 90;
    return [standard !== 90 ? 'Standard ' + standard + '%' : '', extended !== 90 ? 'Extended ' + extended + '%' : ''].filter(Boolean).join(' · ');
  });
  const source = $derived(JSON.stringify([legacy, ...Object.entries(getSettings().contextPreferences ?? {})
    .filter(([key]) => key === provider || key.startsWith(provider + '/'))]));

  $effect(() => {
    if (busy) return;
    return readContext(provider, source);
  });

  function readContext(name: SettingsProvider, signature: string) {
    let active = true;
    loading = true;
    const read = call(() => GetProviderContext(name));
    read.then(result => {
      if (active && source === signature) view = result;
    }).catch(err => {
      if (active) error = userFacingError(err);
    }).finally(() => {
      if (active) loading = false;
    });
    return () => {active = false;};
  }

  async function save(pref: Preference, model?: string, compactChanged = false) {
    if (busy || loading || !view) return;
    const key = model ? provider + '/' + model : provider;
    const contextPreferences = {...getSettings().contextPreferences};
    if (pref.compact || pref.window) contextPreferences[key] = pref;
    else delete contextPreferences[key];
    const patch: Partial<Settings> = {contextPreferences};
    const {standardCompactKey, extendedCompactKey} = def.settings;
    if (!model && compactChanged && legacy) {
      if (standardCompactKey) patch[standardCompactKey] = 90;
      if (extendedCompactKey) patch[extendedCompactKey] = 90;
    }
    error = '';
    busy = true;
    try {
      const result = await updateSettingsPatch(patch);
      if (result.status === 'refused') throw result.error;
      if (result.status !== 'saved') throw new Error('Couldn’t save context settings.');
    } catch (err) {
      error = userFacingError(err);
    } finally {
      busy = false;
    }
  }
</script>

<div data-testid="settings-context-{provider}" data-settings-field={providerFieldId(provider,'auto-compact')} data-settings-label="Context management">
  {#if error}<p class="mb-2 text-xs text-error" role="alert">{error}</p>{/if}
  {#if view?.rows.length}
    {#if view.warning}<p class="mb-2 text-xs text-warning">{view.warning}</p>{/if}
    <ContextEditor {def} {view} busy={busy || loading} {legacy} save={(p, compact) => save(p, undefined, compact)} />
    <div class="mt-4 overflow-hidden rounded-[var(--radius-control)] border border-border-subtle text-xs">
      <div class="model-row bg-surface-2/40 text-fg-hint">
        <span class="text-left">By model</span><span>Window</span><span>Compact at</span><span></span>
      </div>
      {#each view.rows as row (row.model)}
        {@const open = expanded === row.model}
        {@const r = row.effective}
        <button type="button" class="model-row w-full cursor-pointer border-t border-border-subtle text-fg-muted hover:bg-surface-2/40"
          aria-expanded={open} onclick={() => expanded = open ? '' : row.model}>
          <span class="truncate text-left text-fg" title={row.model}>
            {displayModelLabel(provider,row.model,row.name)}
            {#if row.preference.window || row.preference.compact}<span class="text-accent" aria-label="Override"> •</span>{/if}
          </span>
          <span title={r.windowSource}>{r.window ? tokens(r.window) : def.label}</span>
          <span title={r.compactSource}>{threshold(r, def.label)}{r.capped ? ' · cap' : ''}</span>
          <span class:rotate-90={open}><Icon icon={ChevronRight} size={13}/></span>
        </button>
        {#if open}
          <div class="bg-surface-2/30 p-3">
            <ContextEditor {def} {view} {row} busy={busy || loading} save={(p) => save(p,row.model)}/>
          </div>
        {/if}
      {/each}
    </div>
  {:else if !error}
    <p class="text-xs text-fg-hint">{view ? 'No models available.' : 'Reading provider settings…'}</p>
  {/if}
</div>

<style>
  .model-row {
    display: grid; grid-template-columns: minmax(0,1fr) minmax(4rem,18%) minmax(5.25rem,22%) .875rem;
    align-items: center; text-align: right; font-variant-numeric: tabular-nums;
    padding: .625rem .75rem; gap: .5rem;
  }
</style>
