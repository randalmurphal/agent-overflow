<script lang="ts">
  import { ClearBrowserSiteData } from '../../stores/bindings';
  import { HOST_TIER_REASON, settingsComputer } from './settingsComputer';
  const { backend, getSettings, updateSetting, call, hostTierWritable, scopeGrant } = settingsComputer();
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import SettingsField from './SettingsField.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import { DANGER_BUTTON_CLASS, INPUT_CLASS, SECONDARY_BUTTON_CLASS } from './styles';
  import Button from '../primitives/Button.svelte';
  import { backendHasBrowser } from '../../stores/browserTools';
  import { refreshSetupTools } from '../../stores/computerSetup.svelte';
  import { settingsComputerName } from '../../stores/settings.svelte';
  import { errString } from '../../utils/errors';
  import { refreshedToolsText } from './setupText';

  let settings = $derived(getSettings());
  // Every browser key is host tier: each grants a provider session an
  // authority over THIS machine (internal/settings/tier.go).
  let hostWritable = $derived(hostTierWritable());
  let hostReason = $derived(hostWritable ? undefined : HOST_TIER_REASON);
  // A headless computer whose boot found no Chromium looks again on a
  // refresh, after Chromium is installed there.
  let noBrowser = $derived(!backendHasBrowser(backend) && scopeGrant('access:admin') === 'granted');
  let refreshing = $state(false);
  let refreshOutcome = $state('');
  let refreshError = $state('');
  let browserFound = $state(false);
  async function refreshTools(): Promise<void> {
    refreshing = true;
    refreshOutcome = '';
    refreshError = '';
    try {
      const result = await refreshSetupTools(backend);
      browserFound = result.browserAvailable;
      refreshOutcome = refreshedToolsText(result, settingsComputerName(backend) || 'This computer');
    } catch (err) {
      refreshError = errString(err);
    } finally {
      refreshing = false;
    }
  }
  let clearArmed = $state(false);
  let clearing = $state(false);

  async function clearSiteData() {
    if (!clearArmed) {
      clearArmed = true;
      return;
    }
    clearing = true;
    try {
      await call(() => ClearBrowserSiteData());
      addToast('success', 'Browser site data cleared');
    } catch (err) {
      console.error('Failed to clear browser site data:', err);
      addErrorToast('Failed to clear browser site data', err);
    } finally {
      clearArmed = false;
      clearing = false;
    }
  }
</script>

<div class="settings-sections" data-testid="settings-browser">
  <section>
    {#if noBrowser || refreshOutcome || refreshError}
      <div class="mb-3 flex flex-wrap items-center gap-2 text-xs text-fg-muted" data-testid="settings-browser-refresh-tools">
        {#if !browserFound}
          <span>{settingsComputerName(backend) || 'This computer'} has no browser for agents yet. Installed Chromium there?</span>
          <Button variant="secondary" size="xs" disabled={refreshing} onclick={() => void refreshTools()}>
            {refreshing ? 'Refreshing…' : 'Refresh installed tools'}
          </Button>
        {/if}
        {#if refreshOutcome}<span class="text-fg" role="status">{refreshOutcome}</span>{/if}
        {#if refreshError}<span class="text-error" role="alert">{refreshError}</span>{/if}
      </div>
    {/if}
    <div class="flex flex-col gap-1">
      <SettingsField id="browser.enabled" label="Built-in browser tools" hint="Give agents a browser in a companion pane.">
        <ToggleSwitch checked={settings.browserEnabled} disabled={!hostWritable} title={hostReason} ariaLabel="Toggle Built-in Browser Tools" onToggle={(value) => updateSetting('browserEnabled', value)} />
      </SettingsField>
      <SettingsField id="browser.persist-site-data" label="Remember site data" hint="Keep encrypted cookies and local storage separately for each workspace.">
        <ToggleSwitch checked={settings.browserPersistSiteData} disabled={!settings.browserEnabled || !hostWritable} title={hostReason} ariaLabel="Toggle Browser Site Data" onToggle={(value) => updateSetting('browserPersistSiteData', value)} />
      </SettingsField>
      <SettingsField id="browser.outside-workspace" label="Files outside workspace" hint="Let agents open any regular file your OS account can read. Files you open yourself do not need it.">
        <ToggleSwitch checked={settings.browserAllowOutsideWorkspace} disabled={!settings.browserEnabled || !hostWritable} title={hostReason} ariaLabel="Toggle Outside Workspace Browser Files" onToggle={(value) => updateSetting('browserAllowOutsideWorkspace', value)} />
      </SettingsField>
      <SettingsField
        id="browser.chromium-path"
        label="Chromium path"
        hint="Only used by a serve host, which launches its own browser. Must be an absolute path."
        htmlFor="browser-chromium-path"
      >
        <input
          id="browser-chromium-path"
          type="text"
          data-testid="settings-browser-chromium-path"
          value={settings.browserChromiumPath}
          disabled={!hostWritable}
          title={hostReason}
          onchange={(e) => updateSetting('browserChromiumPath', (e.target as HTMLInputElement).value)}
          placeholder="Found on PATH when empty"
          class="{INPUT_CLASS} max-w-[16rem]"
        />
      </SettingsField>
    </div>
  </section>

  <section>
    <SettingsHeader title="Site data" />
    <div
      class="flex items-center justify-between gap-4 rounded-[var(--radius-field)] border border-border-subtle bg-surface-0/40 px-4 py-3"
      data-settings-field="browser.clear-site-data"
      data-settings-label="Clear site data"
    >
      <p class="text-[0.75rem] text-fg-muted">Closes open browser pages and removes saved cookies and local storage.</p>
      <button class={clearArmed ? DANGER_BUTTON_CLASS : SECONDARY_BUTTON_CLASS} disabled={clearing} onclick={() => void clearSiteData()} onblur={() => (clearArmed = false)}>
        {clearing ? 'Clearing…' : clearArmed ? 'Clear now' : 'Clear site data'}
      </button>
    </div>
  </section>
</div>
