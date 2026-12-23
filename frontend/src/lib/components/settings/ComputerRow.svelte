<script lang="ts">
  // One computer on Settings → Devices → Computers. Collapsed it says who
  // the computer is, whether it is reachable, what it runs and, only while
  // it is offline, the one action most likely to help. Expanded it holds
  // the connection details, the actions on that computer and, folded
  // under Details, what a person rarely changes.
  //
  // Opened for this computer (`openSettingsOverlay('systems', key)`, or
  // the offline strip's Connection details) it starts expanded and brings
  // itself into view; a toggle by the person holds until another computer
  // is asked for. Removal is armed by the page, which keeps one computer
  // armed at a time.
  import { untrack } from 'svelte';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import MonitorIcon from '@lucide/svelte/icons/monitor';
  import type { BackendEntry } from '../../transport/backends';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import { hasScope } from '../../transport/scopes';
  import { isNativeShell } from '../../native/platform';
  import {
    backendConnecting,
    backendDisplayName,
    backendOfflineLabel,
    backendReachable,
    backendStarting,
  } from '../../stores/attachedBackends.svelte';
  import { getProtocolMismatchFor, getTransportHelloFor, getTransportStatusFor } from '../../stores/transportStatus.svelte';
  import { isTerminalConnectionStatus } from '../../transport/connectionRefusal';
  import { computerConnectionDetailsAvailable } from '../../stores/computerConnectionDetails';
  import { computerSSH } from '../../stores/computerSSH.svelte';
  import { canSetUpComputer, openComputerSetup } from '../../stores/computerSetup.svelte';
  import { getSettingsComputer, openSettingsOverlay } from '../../stores/settingsOverlay.svelte';
  import { machineUpdate, machineUpdateOffer } from '../../stores/serviceUpdate.svelte';
  import { openComputerUpdates } from '../../stores/settingsOverlay.svelte';
  import { getUpdateState } from '../../stores/updates.svelte';
  import type { SystemStatus } from '../../stores/systems.svelte';
  import { StartSSHComputer } from '../../stores/bindings';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';
  import ComputerTransfers from '../transfers/ComputerTransfers.svelte';
  import ComputerAddress from './ComputerAddress.svelte';
  import ComputerConnection from './ComputerConnection.svelte';
  import ComputerId from './ComputerId.svelte';
  import ComputerNickname from './ComputerNickname.svelte';
  import { DISCLOSURE_SUMMARY_CLASS } from './styles';

  let {
    entry,
    status,
    here = false,
    testId,
    removeLabel,
    removeArmed = false,
    removeDisabled = false,
    onRemove,
  }: {
    entry: BackendEntry;
    /** What the desktop's profile list recorded for it, when it has one. */
    status?: SystemStatus;
    /** The computer this window runs on (desktop): no Remove, its own updater. */
    here?: boolean;
    testId: string;
    /** The Remove button's label; absent when the computer cannot be removed here. */
    removeLabel?: string;
    removeArmed?: boolean;
    removeDisabled?: boolean;
    onRemove?: () => void;
  } = $props();

  let backend = $derived(entry.id);
  let reachable = $derived(backendReachable(backend));
  let starting = $derived(backendStarting(backend));
  let connecting = $derived(backendConnecting(backend));
  let mismatch = $derived(getProtocolMismatchFor(backend));
  // A refused credential or a pairing to redo is not an outage: no
  // address check or service start helps it, so the row offers neither.
  let refused = $derived(isTerminalConnectionStatus(getTransportStatusFor(backend).status));
  let offline = $derived(!reachable && !starting && !connecting && !refused);
  let statusText = $derived(
    reachable && mismatch !== null
      ? (mismatch.compatibility === 'peer-outdated' ? 'Update required' : 'App update required')
      : reachable
        ? 'Connected'
        : starting
          ? 'Starting…'
          : connecting
            ? 'Connecting…'
            : refused
              ? 'Not connected'
              : backendOfflineLabel(backend, status?.lastReachedMs ?? 0),
  );
  let dotClass = $derived(reachable && mismatch === null ? 'bg-success' : offline || refused || mismatch !== null ? 'bg-warning' : 'bg-fg-hint');

  // The computer's own updater answers for the window it runs on; every
  // other computer answers over the wire.
  let local = $derived(here && getUpdateState().supported ? getUpdateState() : null);
  let version = $derived(local?.currentVersion || machineUpdate(backend).status?.currentVersion || getTransportHelloFor(backend)?.bundleVersion || '');
  // What Settings → Updates offers for this computer, so the pill always
  // lands on its card. A peer-outdated computer that can update over the
  // wire shows the pill even before its latestVersion finishes checking.
  let update = $derived(local ? local.latestVersion : machineUpdateOffer(backend));
  let mismatchUpdateBridge = $derived(
    mismatch?.compatibility === 'peer-outdated'
      && (() => {
        const s = machineUpdate(backend).status;
        return s !== null && (s.supervised || s.remoteUpdatable === true);
      })(),
  );

  let profile = $derived(computerSSH(backend));
  let canStartSSH = $derived(offline && backend !== HOME_BACKEND && hasScope('host') && profile !== undefined);
  let canCheck = $derived(offline && computerConnectionDetailsAvailable(backend));
  let canRepair = $derived(!reachable && (isNativeShell() || (backend !== HOME_BACKEND && hasScope('host'))));
  let name = $derived(backendDisplayName(entry));
  // The computer's own name, shown only where a nickname replaced it.
  let deviceName = $derived(getTransportHelloFor(backend)?.backendName || entry.name);

  // Open when this computer was asked for; the person's toggle holds
  // until another one is.
  let expanded = $derived(getSettingsComputer() === backend);
  // The collapsed row's one action, offline only. It takes the place of
  // the update pill so the name keeps its room on a phone.
  let quickAction = $derived(expanded ? null : canStartSSH ? 'ssh' : canCheck ? 'check' : null);
  // A Check now pressed on the collapsed row runs in the connection
  // details it opens, which clear it once they have.
  let checkOnOpen = $state(false);
  let detailsOpen = $state(false);
  let sshStarting = $state(false);

  function toggle(): void {
    expanded = !expanded;
  }

  function checkNow(): void {
    checkOnOpen = true;
    expanded = true;
  }

  async function startSSH(): Promise<void> {
    if (!profile || sshStarting) return;
    sshStarting = true;
    try {
      await StartSSHComputer({ target: profile.target, binary: profile.binary });
      addToast('success', 'Service started. Reconnecting when it is ready.');
    } catch (err) {
      addErrorToast(errString(err), err);
    } finally {
      sshStarting = false;
    }
  }

  function versionLabel(value: string): string {
    return value.startsWith('v') ? value : `v${value}`;
  }

  // A computer asked for by a deep link is brought into view. Only the
  // request is tracked.
  function revealRequested(node: HTMLElement): void {
    if (getSettingsComputer() !== backend) return;
    untrack(() => node.scrollIntoView({ block: 'nearest' }));
  }
</script>

<div
  class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
  data-testid={testId}
  {@attach revealRequested}
>
  <div class="flex min-w-0 items-center gap-2">
    <button
      type="button"
      class="flex min-w-0 flex-1 cursor-pointer items-center gap-3 rounded-md text-left focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 compact:min-h-9 compact:select-none"
      aria-expanded={expanded}
      data-testid="computer-row-toggle"
      onclick={toggle}
    >
      <span class="text-fg-hint"><Icon icon={MonitorIcon} size={18} strokeWidth={1.75} /></span>
      <span class="flex min-w-0 flex-1 flex-col gap-0.5">
        <span class="truncate text-[0.75rem] font-medium text-fg" data-testid="computer-row-name">{name}</span>
        <span class="flex min-w-0 items-center gap-1.5 text-[0.6875rem] text-fg-hint">
          <span class="h-1.5 w-1.5 shrink-0 rounded-full {dotClass}" aria-hidden="true"></span>
          <span class="truncate" data-testid="computer-row-status">{statusText}{here ? ' · This computer' : ''}</span>
          {#if version && !update}<span class="shrink-0 tabular-nums">· {versionLabel(version)}</span>{/if}
        </span>
      </span>
      <span class="shrink-0 text-fg-hint transition-transform {expanded ? 'rotate-90' : ''}">
        <Icon icon={ChevronRight} size={14} strokeWidth={2} />
      </span>
    </button>
    {#if (update || mismatchUpdateBridge) && quickAction === null}
      <button
        type="button"
        class="inline-flex shrink-0 cursor-pointer items-center whitespace-nowrap rounded-full bg-accent/10 px-2 py-0.5 text-[0.6875rem] font-medium text-accent hover:bg-accent/20 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 compact:min-h-9"
        data-testid="computer-row-update"
        onclick={() => openComputerUpdates(backend)}
      >
        {update ? `Update ${versionLabel(update)} →` : 'Update →'}
      </button>
    {/if}
    {#if quickAction === 'ssh'}
      <Button variant="primary" size="xs" class="shrink-0" disabled={sshStarting} onclick={() => void startSSH()}>
        {sshStarting ? 'Starting…' : 'Start over SSH'}
      </Button>
    {:else if quickAction === 'check'}
      <Button variant="secondary" size="xs" class="shrink-0" onclick={checkNow}>Check now</Button>
    {/if}
  </div>

  {#if expanded}
    <div class="mt-2 flex flex-col gap-2" data-testid="computer-row-body">
      {#if status?.deviceNameSyncError}
        <p class="text-xs text-fg-muted">Device name update pending: {status.deviceNameSyncError}</p>
      {/if}
      {#if status?.ownDeviceSyncError}
        <p class="text-xs text-fg-muted" role="status">Device connections pending: {status.ownDeviceSyncError}</p>
      {/if}
      <ComputerConnection {backend} check={checkOnOpen} onChecked={() => { checkOnOpen = false; }} />
      <div class="flex flex-wrap items-start gap-2">
        {#if canStartSSH}
          <Button variant="primary" size="xs" disabled={sshStarting} onclick={() => void startSSH()}>
            {sshStarting ? 'Starting…' : 'Start over SSH'}
          </Button>
        {/if}
        {#if canSetUpComputer(backend)}
          <Button variant="secondary" size="xs" onclick={() => openComputerSetup(backend)}>Set up…</Button>
        {/if}
        <Button variant="ghost" size="xs" onclick={() => openSettingsOverlay('remote', backend)}>Access & network →</Button>
        {#if canRepair}<ComputerAddress {backend} />{/if}
      </div>
      <details class="text-[0.71875rem] text-fg-muted" bind:open={detailsOpen} data-testid="computer-row-details">
        <summary class={DISCLOSURE_SUMMARY_CLASS}>More options</summary>
        {#if detailsOpen}
          <div class="mt-1 flex flex-col">
            {#if deviceName && deviceName !== name}
              <p class="mt-1 flex min-w-0 gap-1 text-[0.6875rem] text-fg-hint">
                <span class="shrink-0">Device name</span>
                <span class="truncate text-fg-muted">{deviceName}</span>
              </p>
            {/if}
            <ComputerId {backend} />
            <ComputerNickname {backend} />
            <ComputerTransfers {backend} />
            {#if removeLabel !== undefined && onRemove}
              <div class="mt-2">
                <Button variant={removeArmed ? 'danger' : 'danger-ghost'} size="xs" disabled={removeDisabled} onclick={onRemove}>
                  {removeLabel}
                </Button>
              </div>
            {/if}
          </div>
        {/if}
      </details>
    </div>
  {/if}
</div>
