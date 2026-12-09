<script lang="ts">
  // Settings → Updates on the phone app: what this phone runs, and the APK a
  // paired computer's release published when it is newer
  // (stores/apkUpdate.svelte.ts). Every step is a tap; Android installs.
  // Each phase that has something to do shows its control, so a session
  // Android is waiting on can always be confirmed or cancelled.
  import SettingsCallout from './SettingsCallout.svelte';
  import { PRIMARY_BUTTON_CLASS, SECONDARY_BUTTON_CLASS } from './styles';
  import { PAGE_VERSION } from '../../pageVersion';
  import { formatMB } from '../../utils/format';
  import { handleExternalURL } from '../../stores/externalLinks';
  import {
    allowApkInstalls,
    apkBuildAdvertised,
    apkOffer,
    apkUpdateError,
    apkUpdatePhase,
    apkUpdateProgress,
    cancelApkUpdate,
    confirmApkUpdate,
    installApkUpdate,
    installedApk,
  } from '../../stores/apkUpdate.svelte';

  // Where a phone whose APK cannot update itself gets a newer one.
  const APK_RELEASES_URL = 'https://github.com/randalmurphal/agent-overflow/releases/latest';

  const installed = $derived(installedApk());
  const offer = $derived(apkOffer());
  const phase = $derived(apkUpdatePhase());
  const progress = $derived(apkUpdateProgress());
  const percent = $derived(progress.total > 0 ? Math.min(100, Math.round((progress.written / progress.total) * 100)) : 0);
  const appLine = $derived(installed
    ? `App ${installed.versionName || 'unknown'} (build ${installed.versionCode || 'unknown'})`
    : 'App version unknown');
</script>

<section
  data-testid="phone-update-card"
  class="flex flex-col gap-3 rounded-[var(--radius-field)] border border-border-subtle bg-surface-0/40 px-4 py-3"
>
  <div class="flex items-center justify-between gap-4">
    <div class="flex min-w-0 flex-col gap-0.5">
      <span class="text-[0.8125rem] font-medium text-fg">This phone</span>
      <span class="text-[0.75rem] tabular-nums text-fg-muted">{appLine}</span>
      <span class="text-[0.75rem] tabular-nums text-fg-muted">Web bundle {PAGE_VERSION}</span>
    </div>
    <div class="flex shrink-0 flex-wrap justify-end gap-2">
      {#if !installed}
        <button
          class={SECONDARY_BUTTON_CLASS}
          data-testid="phone-update-releases"
          onclick={() => void handleExternalURL(APK_RELEASES_URL)}
        >
          Open releases
        </button>
      {:else if offer && (phase === 'idle' || phase === 'error')}
        <button class={PRIMARY_BUTTON_CLASS} data-testid="phone-update-install" onclick={installApkUpdate}>
          Update to v{offer.version}
        </button>
      {:else if phase === 'permission-needed'}
        <button class={PRIMARY_BUTTON_CLASS} data-testid="phone-update-allow" onclick={allowApkInstalls}>
          Allow installs
        </button>
      {:else if phase === 'confirm'}
        <button class={SECONDARY_BUTTON_CLASS} data-testid="phone-update-cancel" onclick={cancelApkUpdate}>
          Cancel
        </button>
        <button class={PRIMARY_BUTTON_CLASS} data-testid="phone-update-confirm" onclick={confirmApkUpdate}>
          Confirm update
        </button>
      {:else if phase === 'downloading'}
        <button class={SECONDARY_BUTTON_CLASS} data-testid="phone-update-cancel" onclick={cancelApkUpdate}>
          Cancel
        </button>
      {/if}
    </div>
  </div>

  {#if !installed}
    <p class="text-[0.75rem] text-fg-muted">
      This app cannot update itself. Install the latest Agent Overflow APK from its release page.
    </p>
  {:else if phase === 'permission-needed'}
    <p class="text-[0.75rem] text-fg-muted">
      Android needs permission to install updates from Agent Overflow. Allow it, then come back to continue.
    </p>
  {:else if phase === 'downloading'}
    <div class="flex flex-col gap-1.5">
      <div class="flex items-center justify-between text-[0.6875rem] text-fg-muted">
        <span>Downloading update…</span>
        {#if progress.total > 0}
          <span class="tabular-nums">{formatMB(progress.written)} / {formatMB(progress.total)} MB</span>
        {:else if progress.written > 0}
          <span class="tabular-nums">{formatMB(progress.written)} MB</span>
        {/if}
      </div>
      <div class="h-1.5 w-full overflow-hidden rounded-full bg-surface-2">
        <div
          data-testid="phone-update-progress"
          class="h-full rounded-full bg-accent transition-[width] duration-150"
          style="width: {percent}%"
        ></div>
      </div>
      <p class="text-[0.6875rem] text-fg-muted">The app closes during installation. Tap its notification to reopen.</p>
    </div>
  {:else if phase === 'installing'}
    <p class="text-[0.75rem] text-fg-muted" data-testid="phone-update-installing">
      Installing… The app closes during installation. Tap its notification to reopen.
    </p>
  {:else if phase === 'confirm'}
    <p class="text-[0.75rem] text-fg-muted" data-testid="phone-update-confirming">
      Android needs you to confirm the update. The app closes during installation. Tap its notification to reopen.
    </p>
  {:else if offer}
    <p class="text-[0.75rem] text-fg-muted">
      {offer.backendName} runs Agent Overflow {offer.version}, which has a newer phone app (build {offer.shellBuild}).
    </p>
  {:else if apkBuildAdvertised()}
    <p class="text-[0.75rem] text-fg-muted">The phone app is up to date with your paired computers.</p>
  {:else}
    <p class="text-[0.75rem] text-fg-muted">
      A newer phone app shows here when a paired computer runs a newer Agent Overflow release.
    </p>
  {/if}

  {#if phase === 'error'}
    <SettingsCallout tone="error">{apkUpdateError()}</SettingsCallout>
  {/if}
</section>
