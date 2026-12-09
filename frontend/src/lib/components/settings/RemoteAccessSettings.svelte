<script lang="ts">
  // Settings → Devices → Access & network: the networks that reach this
  // computer, the devices allowed on it, how changes are confirmed, and the
  // advanced network settings, in that order. Everything but the device
  // name and the browser lock is `access:admin`, which the page says once
  // when this connection lacks it instead of each section repeating it.
  import NetworkSection from './NetworkSection.svelte';
  import DevicesSection from './DevicesSection.svelte';
  import DeviceNameField from './DeviceNameField.svelte';
  import BrowserLockSection from './BrowserLockSection.svelte';
  import SettingsCallout from './SettingsCallout.svelte';
  import { settingsComputer } from './settingsComputer';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import { attachedBackendEntry, backendDisplayName, UNNAMED_HOME } from '../../stores/attachedBackends.svelte';

  const { backend, onHost, scopeGrant } = settingsComputer();
  let grant = $derived(scopeGrant('access:admin'));
  // The page edits the computer it was opened for, which may not be the
  // one this window runs on: it names it.
  let computerName = $derived.by(() => {
    if (onHost()) return 'this computer';
    const entry = attachedBackendEntry(backend);
    const name = entry ? backendDisplayName(entry) : UNNAMED_HOME;
    // Mid-sentence, the unnamed fallback reads as the phrase it is.
    return name === UNNAMED_HOME ? 'this computer' : name;
  });
</script>

<div class="flex flex-col gap-5">
  <DeviceNameField {backend} fieldId="remote.device-name" />
  {#if grant !== 'granted'}
    <div data-testid="access-admin-gate">
      <SettingsCallout tone="info">
        {grant === 'refused'
          ? `This connection cannot manage ${computerName}’s networks or devices. Connect with full access to change them.`
          : grantBlockedTitle(grant)}
      </SettingsCallout>
    </div>
    <!-- This browser's own lock needs no grant on the computer. -->
    <BrowserLockSection />
  {:else}
    <NetworkSection {computerName}>
      {#snippet between(network)}
        <DevicesSection {computerName} {network} />
      {/snippet}
    </NetworkSection>
  {/if}
</div>
