<script lang="ts">
  // One paired computer on Settings → Updates: what it runs, what is
  // waiting, the flow while it runs, and how the last one ended. Every
  // state-changing action is a button press; the backend owns the flow and
  // this card mirrors its status frames (`stores/serviceUpdate.svelte.ts`).
  // The header holds one action at a time: Update when a newer release is
  // offered, Check for updates otherwise. Release notes load when opened;
  // Other versions is the card's footer.
  import { formatMB } from '../../utils/format';
  import SettingsCallout from './SettingsCallout.svelte';
  import VersionPicker from './VersionPicker.svelte';
  import ReleaseNotes from './ReleaseNotes.svelte';
  import DeviceUpdateCard from './DeviceUpdateCard.svelte';
  import Button from '../primitives/Button.svelte';
  import { PRIMARY_BUTTON_CLASS, SECONDARY_BUTTON_CLASS } from './styles';
  import { attachedBackendEntry, backendDisplayName } from '../../stores/attachedBackends.svelte';
  import {
    checkServiceUpdate,
    isServiceUpdateInFlight,
    loadServiceReleaseNotes,
    loadServiceReleases,
    machineUpdate,
    requestServiceUpdate,
  } from '../../stores/serviceUpdate.svelte';
  import {
    canCloseTerminalsForUpdate,
    canInstallSelectedRelease,
    cancelServiceUpdate,
    closeTerminalsForUpdate,
    selectServiceRelease,
  } from '../../stores/serviceUpdateActions';
  import type { BackendKey } from '../../transport/backendKey';

  interface Props {
    key: BackendKey;
    highlighted?: boolean;
  }

  const { key, highlighted = false }: Props = $props();

  const m = $derived(machineUpdate(key));
  const entry = $derived(attachedBackendEntry(key));
  const name = $derived(entry ? backendDisplayName(entry) : '');

  // Folded here so every template read below is total: the card renders
  // only for a machine whose status answered, but the store's box is
  // nullable and the guard rule (frontend/AGENTS.md) wants the null
  // handled in one place rather than optional-chained in each branch.
  const currentVersion = $derived(m.status?.currentVersion ?? '');
  const unavailable = $derived(m.status?.unavailable ?? '');
  const latestVersion = $derived(m.status?.latestVersion ?? '');
  const latestTag = $derived(m.status?.latestTag ?? '');
  const phase = $derived(m.status?.phase ?? 'idle');
  const flowError = $derived(phase === 'error' ? (m.status?.error ?? '') : '');
  const target = $derived(m.status?.targetVersion || m.status?.targetTag || '');
  const written = $derived(m.status?.written ?? 0);
  const total = $derived(m.status?.total ?? 0);

  const inFlight = $derived(m.requesting || isServiceUpdateInFlight(phase));
  const progressPercent = $derived(
    total > 0 ? Math.min(100, Math.round((written / total) * 100)) : 0,
  );
  // Resolving has nothing to measure yet and reads as empty; the steps
  // after the download are the in-app updater's convention, full.
  const barPercent = $derived(
    phase === 'downloading' ? progressPercent : phase === 'resolving' || m.requesting ? 0 : 100,
  );

  const phaseLabel = $derived.by(() => {
    if (m.requesting) return 'Starting…';
    switch (phase) {
      case 'resolving':
        return 'Resolving the release…';
      case 'downloading':
        return 'Downloading…';
      case 'verifying':
        return 'Verifying…';
      case 'staging':
        return 'Staging…';
      case 'waiting':
        return m.status?.waitingFor || 'Waiting for this computer to finish its work…';
      case 'requested':
        if (m.status?.error) return 'Restarting to check the update result…';
        return target ? `Restarting into version ${target}…` : 'Restarting…';
      default:
        return '';
    }
  });

  // Two versions, because a rollback is the case where they differ: `target`
  // is what the update was aiming at and `version` is what came back, and
  // naming only the second told the person their old version was the one
  // that failed. `target` is absent on a backend older than this bundle, and
  // there the running version is the closest true answer. `failed` is an
  // update that never reached a trial, so nothing was rolled back.
  const outcomeCopy = $derived.by(() => {
    const o = m.outcome;
    if (o === null) return null;
    if (o.outcome === 'committed') {
      return { tone: 'info' as const, text: `Updated to version ${o.version}.` };
    }
    const reason = o.reason ? ` ${o.reason}` : '';
    const target = o.target || o.version;
    const verdict = o.outcome === 'failed' ? 'didn’t apply' : 'was rolled back';
    return {
      tone: 'warn' as const,
      text: `The update to version ${target} ${verdict}. Running ${o.version}.${reason}`,
    };
  });

  const canInstall = $derived(canInstallSelectedRelease(key));
  const canCloseTerminals = $derived(canCloseTerminalsForUpdate(key));

  const offerShown = $derived(latestVersion !== '' && !inFlight && !unavailable);
  const offeredNotes = $derived(
    m.releases.find((release) => release.tag === latestTag)?.notes?.trim() ?? '',
  );
</script>

<DeviceUpdateCard
  {name}
  badge={m.status?.supervised ? 'Server' : 'Desktop'}
  testId="machine-update"
  backend={key}
  {highlighted}
  footer={inFlight || unavailable ? undefined : footer}
>
  {#snippet detail()}
    <span class="text-[0.75rem] tabular-nums text-fg-muted">
      {currentVersion ? `Running ${currentVersion}` : 'Version unknown'}
    </span>
  {/snippet}
  {#snippet actions()}
    {#if offerShown}
      <button
        class={PRIMARY_BUTTON_CLASS}
        onclick={() => void requestServiceUpdate(key, latestTag)}
      >
        Update to {latestVersion}
      </button>
    {:else if !unavailable && !m.checkUnavailable}
      <button
        class={SECONDARY_BUTTON_CLASS}
        disabled={m.checking || inFlight}
        onclick={() => void checkServiceUpdate(key)}
      >
        {m.checking ? 'Checking…' : 'Check for updates'}
      </button>
    {/if}
  {/snippet}

  {#if offerShown}
    <ReleaseNotes
      label={`Release notes for ${latestVersion}`}
      notes={offeredNotes}
      onOpen={() => loadServiceReleaseNotes(key, latestTag)}
      testId="machine-update-notes"
    >
      {#if m.releasesLoading}
        <p>Loading release notes…</p>
      {:else if m.releasesError}
        <SettingsCallout tone="error">{m.releasesError}</SettingsCallout>
      {:else if m.releasesLoaded}
        <p>No release notes were published for this version.</p>
      {/if}
    </ReleaseNotes>
  {/if}

  {#if m.loadError}
    <SettingsCallout tone="error">{m.loadError}</SettingsCallout>
  {/if}

  {#if unavailable}
    <p class="text-[0.75rem] text-fg-muted">{unavailable}</p>
  {:else}
    {#if m.checkError}
      <SettingsCallout tone="error">Couldn’t check for updates. {m.checkError}</SettingsCallout>
    {/if}

    {#if m.checkUnavailable}
      <p class="text-[0.75rem] text-fg-muted">
        This computer’s version checks for updates on its own, at startup and every hour.
      </p>
    {/if}

    {#if m.requestError}
      <SettingsCallout tone="error">{m.requestError}</SettingsCallout>
    {/if}

    {#if flowError && !m.requesting}
      <SettingsCallout tone="error">{flowError}</SettingsCallout>
    {/if}

    {#if outcomeCopy !== null}
      <SettingsCallout tone={outcomeCopy.tone}>{outcomeCopy.text}</SettingsCallout>
    {/if}

    {#if phase === 'canceled'}
      <p class="text-sm text-fg-muted">Update canceled. This computer is still running {currentVersion}.</p>
    {/if}

    {#if inFlight}
      <div class="flex flex-col gap-1.5" data-testid="machine-update-progress">
        <div class="flex items-center justify-between text-[0.6875rem] text-fg-muted">
          <span>{phaseLabel}</span>
          {#if phase === 'downloading' && total > 0}
            <span class="tabular-nums">{formatMB(written)} / {formatMB(total)} MB</span>
          {/if}
        </div>
        <div class="h-1.5 w-full overflow-hidden rounded-full bg-surface-2">
          <div
            class="h-full rounded-full bg-accent transition-[width] duration-150"
            style="width: {barPercent}%"
          ></div>
        </div>
      </div>
      {#if canCloseTerminals}
        <p class="text-[0.75rem] text-fg-muted" data-testid="close-terminals-impact">
          Closes every open terminal on this computer and ends anything running in them.
        </p>
      {/if}
      {#if canCloseTerminals || m.status?.cancelable}
        <div class="flex flex-wrap items-center gap-2">
          {#if canCloseTerminals}
            <!-- Offered only while open terminals are all the update waits for. -->
            <button
              class={SECONDARY_BUTTON_CLASS}
              disabled={m.closingTerminals}
              onclick={() => void closeTerminalsForUpdate(key)}
            >
              {m.closingTerminals ? 'Closing terminals…' : 'Close terminals'}
            </button>
          {/if}
          {#if m.status?.cancelable}
            <Button size="sm" variant="ghost" disabled={m.canceling} onclick={() => void cancelServiceUpdate(key)}>{m.canceling ? 'Canceling…' : 'Cancel update'}</Button>
          {/if}
        </div>
      {/if}
    {:else if !latestVersion && phase !== 'error' && phase !== 'canceled'}
      <p class="text-[0.75rem] text-fg-muted">
        {m.checkedUpToDate ? 'Up to date. Checked just now.' : 'Up to date.'}
      </p>
    {/if}
  {/if}
</DeviceUpdateCard>

<!-- Absent during a flow so a second, conflicting install can't be
     started; canInstallSelectedRelease() is the guard otherwise. -->
{#snippet footer()}
  <VersionPicker
    versions={m.releases}
    loaded={m.releasesLoaded}
    loading={m.releasesLoading}
    error={m.releasesError}
    selectedTag={m.selectedTag}
    {canInstall}
    onOpen={() => void loadServiceReleases(key)}
    onSelect={(tag) => selectServiceRelease(key, tag)}
    onInstall={(tag) => void requestServiceUpdate(key, tag)}
  />
{/snippet}
