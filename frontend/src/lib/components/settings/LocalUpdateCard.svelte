<script lang="ts">
  // Settings → Updates, the computer this desktop window runs on: its
  // in-app updater (`stores/updates.svelte.ts`) and the check / download /
  // restart flow. Every state-changing action is an explicit button press;
  // nothing downloads or installs on its own. Other versions (rollback
  // included) is the card's footer.
  import { formatMB } from '../../utils/format';
  import SettingsCallout from './SettingsCallout.svelte';
  import VersionPicker from './VersionPicker.svelte';
  import ReleaseNotes from './ReleaseNotes.svelte';
  import DeviceUpdateCard from './DeviceUpdateCard.svelte';
  import { PRIMARY_BUTTON_CLASS, SECONDARY_BUTTON_CLASS } from './styles';
  import { attachedBackendEntry, backendDisplayName } from '../../stores/attachedBackends.svelte';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import {
    getUpdateState,
    isDownloadInFlight,
    isUpdateFlowBusy,
    runUpdateCheck,
    startUpdateDownload,
    restartForUpdate,
    cancelRestartForUpdate,
  } from '../../stores/updates.svelte';
  import {
    canCloseTerminalsForUpdate,
    canInstallSelected,
    closeTerminalsForUpdate,
    loadVersions,
    selectVersion,
  } from '../../stores/updateActions';

  const { highlighted = false }: { highlighted?: boolean } = $props();

  const s = getUpdateState();
  const home = $derived(attachedBackendEntry(HOME_BACKEND));
  const name = $derived(home ? backendDisplayName(home) : 'This computer');

  const checking = $derived(s.phase === 'checking');
  const downloading = $derived(isDownloadInFlight(s.phase));
  // The progress / restart block renders for ANY install in flight: the
  // latest flow and a by-tag rollback alike, so it can't hang off the offer
  // (a rollback while up-to-date has no latestVersion).
  const showActive = $derived(
    downloading || s.phase === 'ready' || s.phase === 'waiting' || s.phase === 'restarting',
  );
  const canInstallPicked = $derived(canInstallSelected());
  const canCloseTerminals = $derived(canCloseTerminalsForUpdate());
  const progressPercent = $derived(
    s.total > 0 ? Math.min(100, Math.round((s.written / s.total) * 100)) : 0,
  );

  const phaseLabel = $derived.by(() => {
    switch (s.phase) {
      case 'downloading':
        return 'Downloading update…';
      case 'verifying':
        return 'Verifying…';
      case 'installing':
        return 'Installing…';
      default:
        return '';
    }
  });
</script>

<DeviceUpdateCard
  {name}
  badge="This device"
  testId="local-update"
  backend={HOME_BACKEND}
  {highlighted}
  footer={showActive ? undefined : footer}
>
  {#snippet detail()}
    <span class="text-[0.75rem] tabular-nums text-fg-muted">
      {s.currentVersion ? `Running ${s.currentVersion}` : 'Version unknown'}
    </span>
  {/snippet}
  {#snippet actions()}
    <button
      class={SECONDARY_BUTTON_CLASS}
      onclick={() => void runUpdateCheck()}
      disabled={isUpdateFlowBusy(s.phase)}
    >
      {checking ? 'Checking…' : 'Check for updates'}
    </button>
  {/snippet}

  <!-- First because it describes the version the header reports: the
       previous session staged an update that never got applied, so this
       build is not the one the user asked for. Backend-owned and re-returned
       by every check, so it persists through the whole session. -->
  {#if s.lastApplyFailure}
    <SettingsCallout tone="error">{s.lastApplyFailure}</SettingsCallout>
  {/if}

  {#if s.phase === 'up-to-date'}
    <p class="text-[0.75rem] text-fg-muted">You’re on the latest version.</p>
  {/if}

  {#if s.phase === 'error' && s.error}
    <SettingsCallout tone="error">{s.error}</SettingsCallout>
  {/if}

  {#if s.latestVersion}
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex min-w-0 flex-col gap-0.5">
        <span class="text-[0.8125rem] font-semibold text-fg">
          Version {s.latestVersion} available
        </span>
        {#if s.releaseName && s.releaseName !== s.latestVersion}
          <span class="text-[0.71875rem] text-fg-muted">{s.releaseName}</span>
        {/if}
      </div>
      {#if s.phase === 'available'}
        <button class={PRIMARY_BUTTON_CLASS} onclick={() => void startUpdateDownload()}>
          Download
        </button>
      {/if}
    </div>

    {#if s.releaseNotes}
      <ReleaseNotes label="Release notes" notes={s.releaseNotes} />
    {/if}
  {/if}

  {#if downloading}
    <div class="flex flex-col gap-1.5">
      <div class="flex items-center justify-between text-[0.6875rem] text-fg-muted">
        <span>{phaseLabel}</span>
        {#if s.phase === 'downloading' && s.total > 0}
          <span class="tabular-nums">{formatMB(s.written)} / {formatMB(s.total)} MB</span>
        {:else if s.phase === 'downloading' && s.written > 0}
          <!-- A release feed that names no size (GitLab) still shows the bytes received. -->
          <span class="tabular-nums">{formatMB(s.written)} MB</span>
        {/if}
      </div>
      <div class="h-1.5 w-full overflow-hidden rounded-full bg-surface-2">
        <div
          class="h-full rounded-full bg-accent transition-[width] duration-150"
          style="width: {s.phase === 'downloading' ? progressPercent : 100}%"
        ></div>
      </div>
    </div>
  {/if}

  {#if s.phase === 'ready'}
    <div class="flex flex-wrap items-center justify-between gap-3">
      <p class="min-w-0 flex-[1_1_12rem] text-[0.6875rem] text-fg-muted">
        The update is ready. Agent Overflow will restart to finish installing.
      </p>
      <button class={PRIMARY_BUTTON_CLASS} onclick={() => void restartForUpdate()}>
        Restart to update
      </button>
    </div>
  {/if}

  {#if s.phase === 'waiting'}
    <!-- A restart never stops running work: the backend holds it until
         this host is idle and names what it is waiting for. The actions
         wrap below the words on a narrow pane rather than squeezing them. -->
    <div class="flex flex-wrap items-center justify-between gap-3" data-testid="update-restart-waiting">
      <div class="flex min-w-0 flex-[1_1_12rem] flex-col gap-0.5">
        <p class="text-[0.6875rem] text-fg">{s.waitingFor || 'Waiting for running work to finish…'}</p>
        <p class="text-[0.6875rem] text-fg-muted">Agent Overflow restarts to update once it is done.</p>
        {#if canCloseTerminals}
          <p class="text-[0.6875rem] text-fg-muted" data-testid="close-terminals-impact">
            Closes every open terminal on this computer and ends anything running in them.
          </p>
        {/if}
      </div>
      <div class="flex flex-wrap items-center gap-2">
        {#if canCloseTerminals}
          <!-- Offered only while open terminals are all the restart waits for. -->
          <button
            class={SECONDARY_BUTTON_CLASS}
            disabled={s.closingTerminals}
            onclick={() => void closeTerminalsForUpdate()}
          >
            {s.closingTerminals ? 'Closing terminals…' : 'Close terminals'}
          </button>
        {/if}
        <button
          class={SECONDARY_BUTTON_CLASS}
          disabled={s.canceling}
          onclick={() => void cancelRestartForUpdate()}
        >
          {s.canceling ? 'Canceling…' : 'Cancel restart'}
        </button>
      </div>
    </div>
    {#if s.closeTerminalsError}
      <SettingsCallout tone="error">{s.closeTerminalsError}</SettingsCallout>
    {/if}
    {#if s.cancelError}
      <SettingsCallout tone="error">{s.cancelError}</SettingsCallout>
    {/if}
  {/if}

  {#if s.phase === 'restarting'}
    <!-- On the WSL build the Windows launcher owns the swap and may take
         a couple of minutes verifying before it restarts the app; the
         button stays gone so a second handoff can't be requested. -->
    <p class="text-[0.6875rem] text-fg-muted">Restarting to apply the update…</p>
  {/if}
</DeviceUpdateCard>

<!-- Absent during an active install so a second, conflicting install can't
     be started; canInstallSelected() is the in-flight guard otherwise. -->
{#snippet footer()}
  <VersionPicker
    versions={s.availableVersions}
    loaded={s.versionsLoaded}
    loading={s.versionsLoading}
    error={s.versionsError}
    selectedTag={s.selectedTag}
    canInstall={canInstallPicked}
    onOpen={() => void loadVersions()}
    onSelect={selectVersion}
    onInstall={(tag) => void startUpdateDownload(tag)}
  />
{/snippet}
