<script lang="ts">
  import type { ContextRow, ProviderContext } from '../../../../bindings/agent-overflow/internal/app/models';
  import type { Preference } from '../../../../bindings/agent-overflow/internal/provider/contextpolicy/models';
  import type { ProviderDefinition } from '../../providers/catalog';
  import { isLocalEnter } from '../../utils/localEnter';
  import ChoiceField from './ChoiceField.svelte';
  import { choices, tokens } from './choices';

  let { def, view, row, busy, save, legacy = '' }: {
    def: ProviderDefinition;
    view: ProviderContext;
    row?: ContextRow;
    busy: boolean;
    legacy?: string;
    save: (pref: Preference, compactChanged?: boolean) => void;
  } = $props();
  const pref = $derived(row?.preference ?? view.preference);
  const control = $derived(def.contextControl);
  const options = $derived(choices(def, view.rows, row, pref, !view.warning));
  const legacyActive = $derived(Boolean(legacy && !pref.compact));
  const compactOptions = $derived(legacyActive ? [...options.compact,{id:'legacy',label:'Saved thresholds'}] : options.compact);
  const size = $derived(pref.size ?? 0);
  let custom = $derived(pref.window === 'tokens' && ![200000,1000000].includes(size));
  const windowValue = $derived(custom ? 'custom' : pref.window === 'tokens' ? String(size) : pref.window ?? '');
  let compact = $derived(pref.compact ?? (legacyActive ? 'legacy' : ''));
  const percent = $derived(compact === 'percent');
  const maxPercent = $derived(control === 'capacity' ? 90 : 100);
  const windowLabel = $derived(control === 'compactWindow' ? 'Auto-compact window' : 'Context window');
  const usable = $derived(row && row.limits.usablePercent && row.limits.usablePercent < 100
    ? Math.floor(row.effective.window * row.limits.usablePercent / 100) : 0);
  const sizeMax = $derived(row?.limits.max || 1000000);
  let error = $state('');

  function setWindow(id: string) {
    error = '';
    custom = id === 'custom';
    if (custom) return;
    const {compact, value} = pref;
    if (!id) save({compact, value});
    else if (control === 'capacity') save({compact, value, window: id});
    else save({compact, value, window: 'tokens', size: Number(id)});
  }
  function setCompact(id: string) {
    error = '';
    compact = id;
    if (!id) save({window:pref.window,size:pref.size},true);
  }
  function commit(input: HTMLInputElement, isSize: boolean) {
    if (!input.validity.valid || !Number.isInteger(input.valueAsNumber)) {
      error = input.validationMessage || 'Enter a whole number within the range.';
      return;
    }
    error = '';
    if (isSize) save({...pref, window:'tokens', size:input.valueAsNumber});
    else save({...pref, compact, value:input.valueAsNumber},true);
  }
</script>

{#snippet numeric(label: string, value: number | undefined, unit: string, min: number, max: number, isSize = false)}
  <label class="ml-auto flex items-center gap-2 rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-2 text-xs text-fg-hint focus-within:ring-2 focus-within:ring-accent">
    <input type="number" inputmode="numeric" aria-label={label} required placeholder="Enter value" {value} {min} {max} step="1"
      class="min-h-8 compact:min-h-10 w-24 bg-transparent text-right text-fg tabular-nums outline-none"
      onchange={(event) => commit(event.currentTarget, isSize)}
      onkeydown={(event) => {if (isLocalEnter(event) && !event.isComposing) {
        event.preventDefault();
        event.currentTarget.blur();
      }}} />
    {unit}
  </label>
{/snippet}

<fieldset disabled={busy} class="min-w-0 space-y-3 text-[0.8125rem] disabled:opacity-70">
  <div class="field">
    <div><span class="font-medium text-fg">{windowLabel}</span>
      {#if control === 'fixed'}<div class="hint">Set by the model</div>
      {:else if row && !pref.window}<div class="hint">{row.inherited.windowSource || def.label}</div>{/if}
    </div>
    {#if control === 'fixed'}
      <span class="text-right tabular-nums">{tokens((row ?? view.rows[0]).effective.window)}</span>
    {:else}
      <ChoiceField label={windowLabel} options={options.window} value={windowValue} onchange={setWindow}/>
    {/if}
  </div>
  {#if usable}
    <div class="hint text-right">{tokens(usable)} usable · {row?.limits.usablePercent}% of the window</div>
  {/if}
  {#if custom}
    <div class="flex items-center gap-1"><span class="hint">100k to {tokens(sizeMax)}</span>
      {@render numeric('Window tokens', pref.window === 'tokens' && ![200000,1000000].includes(size) ? size : undefined, 'tokens', 100000, sizeMax, true)}
    </div>
  {/if}
  <div class="field">
    <div><span class="font-medium text-fg">Auto-compact</span>
      {#if row && !pref.compact}<div class="hint">{row.inherited.compactSource || def.label}</div>{/if}
    </div>
    {#if view.disabled}<span class="hint text-right">{view.disabled}</span>
    {:else}<ChoiceField label="Auto-compact" options={compactOptions} value={compact} onchange={setCompact}/>{/if}
  </div>
  {#if compact === 'legacy'}
    <p class="hint text-right">{legacy}</p>
  {:else if compact && !view.disabled}
    <div class="flex items-center gap-1">
      <span class="hint">{percent ? '1–' + maxPercent + '%' : 'Limited by each model’s window'}</span>
      {@render numeric(percent ? 'Auto-compact percentage' : 'Auto-compact tokens', pref.compact === compact ? pref.value : undefined, percent ? '%' : 'tokens', 1, percent ? maxPercent : 2147483647)}
    </div>
  {/if}
  {#if control === 'fixed' && compact && !view.disabled}
    <p class="hint">Leave enough room for instructions, tools and your message.</p>
  {/if}
  {#if pref.window || pref.compact || legacyActive}
    <button type="button" class="cursor-pointer text-xs text-accent hover:underline" onclick={() => save({}, true)}>Reset to defaults</button>
  {/if}
  {#if error}<p role="alert" class="text-xs text-error">{error}</p>{/if}
</fieldset>

<style>
  fieldset { container-type: inline-size; }
  .field { display: grid; align-items: center; gap: .4rem; }
  .hint { font-size: .71875rem; color: var(--color-fg-hint); }
  @container (min-width: 28rem) {
    .field { grid-template-columns: minmax(8rem, 1fr) minmax(16rem, 1.7fr); }
  }
</style>
