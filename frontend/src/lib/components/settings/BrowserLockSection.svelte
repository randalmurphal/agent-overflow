<script lang="ts">
  // Settings → Devices → Access & network → Security: the passkey lock on
  // this browser. A paired remote browser only; the host's own window and
  // the phone app have nothing to lock here.
  import { browserLock, enableBrowserLock, disableBrowserLock } from '../../stores/browserLock.svelte';
  import { grantedScopes } from '../../transport/scopes';
  import { passkeysUsable } from '../../transport/passkey';
  import { isNativeShell } from '../../native/platform';
  import SettingsField from './SettingsField.svelte';
  import SettingsCallout from './SettingsCallout.svelte';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';

  const native = isNativeShell();
  const remoteBrowser = $derived(!native && grantedScopes().source === 'paired-session');
  const usable = $derived(remoteBrowser && passkeysUsable());
  const badge = $derived(browserLock.enabled ? 'On' : usable ? 'Off' : 'Unavailable');
</script>

{#if remoteBrowser}
  <div
    class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
    data-testid="browser-lock-settings"
  >
    <div class="mb-1 flex items-center gap-2">
      <p class="text-[0.75rem] font-medium text-fg">Browser lock</p>
      <span
        class="rounded-full px-1.5 py-px text-[0.625rem] font-medium {browserLock.enabled ? 'bg-success/15 text-success' : 'bg-surface-2 text-fg-muted'}"
        data-testid="browser-lock-badge"
      >{badge}</span>
    </div>
    <SettingsField id="remote.browser-lock" label="Require a passkey to open" hint="Lock on opening a tab and after five minutes in the background. Applies to this browser at this address; each tab unlocks separately." align="start">
      <ToggleSwitch checked={browserLock.enabled} disabled={browserLock.busy || (!browserLock.enabled && !usable)}
        ariaLabel="Require a passkey to open" onToggle={(enabled) => enabled ? void enableBrowserLock() : disableBrowserLock()} />
    </SettingsField>
    <p class="mt-1 text-[0.6875rem] leading-snug text-fg-muted">
      {#if usable}
        Enabling verifies an existing passkey first. To set up your first passkey, use Passkeys on the host at its configured HTTPS address.
      {:else}
        Open this computer at its configured HTTPS passkey domain. Register a passkey from the host before enabling the lock.
      {/if}
    </p>
    {#if browserLock.error}<SettingsCallout tone="error">{browserLock.error}</SettingsCallout>{/if}
  </div>
{/if}
