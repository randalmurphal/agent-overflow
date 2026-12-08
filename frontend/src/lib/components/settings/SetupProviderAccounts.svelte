<script lang="ts">
  // A provider's account list pinned to one computer, for computer setup.
  // Sign-in runs on that computer and its secrets stay there; the page
  // context fixes the target for every call the list makes.
  import { untrack } from 'svelte';
  import type { BackendKey } from '../../transport/backendKey';
  import type { SettingsProvider } from './fields';
  import { provideSettingsComputer } from './settingsComputer';
  import ProviderAccountsSettings from './ProviderAccountsSettings.svelte';

  let { backend, provider }: { backend: BackendKey; provider: SettingsProvider } = $props();
  provideSettingsComputer(untrack(() => backend));
</script>

<ProviderAccountsSettings {provider} />
