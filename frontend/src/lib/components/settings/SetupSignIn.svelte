<script lang="ts">
  // Sign in and tools on the destination: refresh what it has installed,
  // then sign in to a provider there. Both act on the destination alone.
  import Button from '../primitives/Button.svelte';
  import type { BackendKey } from '../../transport/backendKey';
  import { PROVIDER_DEFINITIONS } from '../../providers/catalog';
  import { errString } from '../../utils/errors';
  import { SETTINGS_PROVIDERS, type SettingsProvider } from './fields';
  import SetupProviderAccounts from './SetupProviderAccounts.svelte';
  import { refreshSetupTools } from '../../stores/computerSetup.svelte';
  import { refreshedToolsText } from './setupText';

  let { destination, destinationName }: { destination: BackendKey; destinationName: string } = $props();

  const providers = SETTINGS_PROVIDERS.filter((id) => PROVIDER_DEFINITIONS[id].features.accounts);
  let provider = $state<SettingsProvider | null>(null);
  let refreshing = $state(false);
  let error = $state('');
  let outcome = $state('');

  async function refresh(): Promise<void> {
    const on = destination;
    refreshing = true;
    error = '';
    outcome = '';
    try {
      outcome = refreshedToolsText(await refreshSetupTools(on), destinationName);
    } catch (err) {
      error = errString(err);
    } finally {
      refreshing = false;
    }
  }
</script>

<section class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-3" data-testid="setup-sign-in">
  <div class="flex flex-wrap items-center justify-between gap-2">
    <div class="min-w-0">
      <h3 class="text-sm font-medium text-fg">Sign in and tools</h3>
      <p class="text-xs text-fg-muted">
        Sign-ins happen on {destinationName} and stay there. After installing a tool there, refresh so new
        conversations find it.
      </p>
    </div>
    <Button variant="secondary" size="xs" disabled={refreshing} onclick={() => void refresh()}>
      {refreshing ? 'Refreshing…' : 'Refresh installed tools'}
    </Button>
  </div>
  {#if outcome}<p class="mt-2 text-xs text-fg" role="status" data-testid="setup-tools-outcome">{outcome}</p>{/if}
  {#if error}<p class="mt-2 text-xs text-error" role="alert">{error}</p>{/if}
  <div class="mt-3 flex flex-wrap gap-1.5" role="group" aria-label="Sign in to a provider">
    {#each providers as id (id)}
      <Button
        variant={provider === id ? 'primary' : 'ghost'}
        size="xs"
        pressed={provider === id}
        onclick={() => { provider = provider === id ? null : id; }}
      >
        {PROVIDER_DEFINITIONS[id].label}
      </Button>
    {/each}
  </div>
  {#if provider}
    {#key provider}
      <div class="mt-3" data-testid="setup-provider-accounts" data-provider={provider}>
        <SetupProviderAccounts backend={destination} {provider} />
      </div>
    {/key}
  {/if}
</section>
