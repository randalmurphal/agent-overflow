<script lang="ts" module>
  export interface AssistantModelChoice {
    provider: string;
    model: string;
    reasoningEffort: string;
  }
</script>

<script lang="ts">
  // New Assistant's provider, model and effort: what the assistant's thread
  // starts on, which its opening message then locks. The dialog owns the
  // choice and seeds it with a new thread's defaults (GetThreadDefaults);
  // choosing a provider or a model reads them again for it.
  import type { BackendKey } from '../../transport/backendKey';
  import type { ModelInfo, ReasoningEffortOption } from '../../types/settings';
  import {
    asProviderID,
    getProviderDefinition,
    providerAllowedForAgentDelegation,
    providerIsEnabled,
    PROVIDER_MODEL_MENU_ORDER,
  } from '../../providers/catalog';
  import { ensureProviderModels, getProviderModels, providerModelsPending } from '../../stores/providerModels.svelte';
  import { providerBinaryInstalled } from '../../stores/providerStatus.svelte';
  import { computerHasSetting, getSettings } from '../../stores/settings.svelte';
  import { pickerVisibleModels } from '../../utils/hiddenModels';
  import { displayModelLabel } from '../../utils/modelLabels';
  import { effortLabel, FALLBACK_EFFORTS } from '../../utils/effortLabels';
  import { addErrorToast } from '../../stores/toast.svelte';

  interface Props {
    backend: BackendKey;
    choice: AssistantModelChoice;
    disabled?: boolean;
    /** A provider was chosen: the dialog reads its defaults. */
    onProvider: (provider: string) => void;
    /** A model was chosen: the dialog reads the effort a new thread on it takes. */
    onModel: (model: string) => void;
    onEffort: (effort: string) => void;
  }

  let { backend, choice, disabled = false, onProvider, onModel, onEffort }: Props = $props();

  const SELECT_CLASS = 'min-w-0 flex-1 rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-2 py-1.5 text-sm text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:opacity-60';

  let settings = $derived(getSettings(backend));
  let providers = $derived(
    PROVIDER_MODEL_MENU_ORDER.filter(
      (id) =>
        (computerHasSetting(getProviderDefinition(id).settings.enabledKey, backend) &&
          providerIsEnabled(settings, id) &&
          providerBinaryInstalled(id, backend) &&
          providerAllowedForAgentDelegation(settings, id)) ||
        id === choice.provider,
    ),
  );
  let provider = $derived(asProviderID(choice.provider));
  let models = $derived<ModelInfo[]>(
    provider ? pickerVisibleModels(settings, provider, getProviderModels(provider, backend), choice.model) : [],
  );
  let modelInfo = $derived(models.find((model) => model.slug === choice.model));
  // A model the catalog lists with no efforts has none; one not loaded yet
  // gets the generic list, as the composer's effort menu does.
  let efforts = $derived<readonly ReasoningEffortOption[]>(modelInfo ? (modelInfo.reasoningEfforts ?? []) : FALLBACK_EFFORTS);

  $effect(() => {
    const id = provider;
    if (!id) return;
    ensureProviderModels(id, backend).catch((err) => {
      addErrorToast(`Failed to load ${getProviderDefinition(id).label} models`, err);
    });
  });
</script>

<label class="flex min-w-0 items-center gap-3">
  <span class="w-20 shrink-0">Provider</span>
  <select
    class={SELECT_CLASS}
    value={choice.provider}
    {disabled}
    aria-label="Provider"
    data-testid="new-assistant-provider"
    onchange={(e) => onProvider((e.target as HTMLSelectElement).value)}
  >
    {#each providers as id (id)}
      <option value={id}>{getProviderDefinition(id).label}</option>
    {/each}
  </select>
</label>
<label class="flex min-w-0 items-center gap-3">
  <span class="w-20 shrink-0">Model</span>
  <select
    class={SELECT_CLASS}
    value={choice.model}
    disabled={disabled || models.length === 0}
    aria-label="Model"
    data-testid="new-assistant-model"
    onchange={(e) => onModel((e.target as HTMLSelectElement).value)}
  >
    {#if !modelInfo}
      <!-- The default before its provider's list loads, or one the list no longer offers. -->
      <option value={choice.model}>{choice.model ? displayModelLabel(choice.provider, choice.model) : (provider && providerModelsPending(provider, backend) ? 'Loading…' : 'Provider default')}</option>
    {/if}
    {#each models as model (model.slug)}
      <option value={model.slug}>{displayModelLabel(choice.provider, model.slug, model.name)}</option>
    {/each}
  </select>
</label>
{#if efforts.length > 0}
  <label class="flex min-w-0 items-center gap-3">
    <span class="w-20 shrink-0">Effort</span>
    <select
      class={SELECT_CLASS}
      value={choice.reasoningEffort}
      {disabled}
      aria-label="Effort"
      data-testid="new-assistant-effort"
      onchange={(e) => onEffort((e.target as HTMLSelectElement).value)}
    >
      {#if !efforts.some((option) => option.slug === choice.reasoningEffort)}
        <option value={choice.reasoningEffort}>{choice.reasoningEffort ? effortLabel(choice.reasoningEffort) : 'Default'}</option>
      {/if}
      {#each efforts as option (option.slug)}
        <option value={option.slug}>{effortLabel(option.slug, option.label)}</option>
      {/each}
    </select>
  </label>
{/if}
