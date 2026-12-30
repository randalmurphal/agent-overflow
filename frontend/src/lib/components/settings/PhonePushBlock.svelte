<script lang="ts">
  import { settingsComputer } from './settingsComputer';
  const { call, scopeGrant } = settingsComputer();

  // Settings → General → Notifications → Phone push: reports hosted push relay
  // status and how many paired phones are enrolled on this computer.
  //
  // The load is passive and gated on `access:admin` so ungranted sessions
  // render nothing and issue no RPC.
  import { GetPushSenderStatus, type PushSenderStatus } from '../../stores/bindings';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';

  import SettingsField from './SettingsField.svelte';
  import { settingsFieldHint } from './fields';

  const COPY = {
    label: 'Phone push',
    hint: settingsFieldHint('notifications.phone-push') ?? '',
    gatedByToggles: "Each phone's own notification toggles decide what it is woken for.",
    disabled: 'Unavailable on this host.',
    loadFailed: 'Could not read the push status',
  } as const;

  let ungranted = $derived(scopeGrant('access:admin') !== 'granted');
  let status = $state<PushSenderStatus | null>(null);

  $effect(() => {
    void load();
  });

  async function load(): Promise<void> {
    if (ungranted) return;
    try {
      status = await call(() => GetPushSenderStatus());
    } catch (err) {
      addErrorToast(`${COPY.loadFailed}: ${errString(err)}`, err);
    }
  }

  let summary = $derived.by(() => {
    if (status === null) return '';
    if (!status.enabled) return COPY.disabled;
    const phones =
      status.registeredDevices === 1
        ? '1 phone registered'
        : `${status.registeredDevices} phones registered`;
    const parts = [phones];
    if (status.relayHost !== '') parts.unshift(status.relayHost);
    if (status.lastError !== '') parts.push(`Last error: ${status.lastError}`);
    return parts.join(' · ');
  });
</script>

{#if !ungranted}
  <div data-testid="settings-phone-push">
    <SettingsField id="notifications.phone-push" label={COPY.label} hint={COPY.hint} stacked>
      <p class="text-[0.71875rem] leading-snug text-fg-muted" data-testid="phone-push-status">
        {summary}
      </p>
    </SettingsField>

    <p class="pb-1 text-[0.71875rem] leading-snug text-fg-muted">
      {COPY.gatedByToggles}
    </p>
  </div>
{/if}
