<script lang="ts">
  import { provideSettingsComputer } from '../settingsComputer';
  import PasskeysBlock from '../PasskeysBlock.svelte';
  import type { BackendKey } from '../../../transport/backendKey';

  let { backend }: { backend: BackendKey } = $props();
  // svelte-ignore state_referenced_locally
  provideSettingsComputer(backend);
</script>

<PasskeysBlock />
