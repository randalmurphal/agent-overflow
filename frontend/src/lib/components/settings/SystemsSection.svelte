<script lang="ts" module>
  /** How long an armed Remove waits for its confirming click. */
  export const REMOVE_ARM_MS = 4_000;
</script>

<script lang="ts">
  import { ignoreRejection } from '../../utils/ignoreFailure';
  // Settings → Devices → Computers: the other machines this installation is attached
  // to. Desktop discovery and address entry enroll the same profile as an
  // invitation. The other machine opens pairing and confirms the number.
  //
  // Host-only on the DESKTOP by nature: those profiles live in this
  // machine's own directory, so a `--connect` window sees why rather than
  // a control that would edit the wrong machine. The list load asks for
  // `host` before it fires (the passive-load rule).
  //
  // THE SHELL IS THE OTHER REALIZATION, and it is one branch, here.
  // A phone has no local process to hold a profile, so it redeems the
  // pairing link itself into one more session slot
  // (transport/backendAttach.ts) — and for the same reason its LIST is
  // its own transport registry rather than an RPC. It holds no `host`
  // scope and needs none: nothing below asks this backend about machines
  // that are this client's own business, so a phone spends no refusal
  // opening this screen (the passive-load rule again, from the other
  // side).
  //
  // Reachability here is live on both paths: each row reads its own
  // socket's status from the transport registry, the same answer the
  // composer's machine picker dims on.

  import ComputerActions from './ComputerActions.svelte';
  import ComputerConnection from './ComputerConnection.svelte';
  import ComputerNickname from './ComputerNickname.svelte';
  import ComputerId from './ComputerId.svelte';
  import NearbyComputers from './NearbyComputers.svelte';
  import DeviceNameField from './DeviceNameField.svelte';
  import { ownDeviceConnectionsWaiting } from '../../stores/ownDevices.svelte';
  import SSHConnectModal from './SSHConnectModal.svelte';
  import ComputerSetupModal from './ComputerSetupModal.svelte';
  import {
    canSetUpComputer,
    computerSetupOffer,
    computerSetupTarget,
    dismissComputerSetupOffer,
    offerComputerSetup,
    openComputerSetup,
    setupComputerName,
  } from '../../stores/computerSetup.svelte';
  import { HOME_BACKEND, type BackendKey } from '../../transport/backendKey';
  import { backendDisplayName } from '../../stores/attachedBackends.svelte';
  import { onDestroy, onMount } from 'svelte';
  import { createLifetime } from '../../utils/lifetime';
  import AgentComputersSection from './AgentComputersSection.svelte';
  import ComputerSelect from '../primitives/ComputerSelect.svelte';
  import { settingsBreadcrumb } from '../../stores/settingsSections';
  import MonitorIcon from '@lucide/svelte/icons/monitor';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import { DISCLOSURE_SUMMARY_CLASS, INPUT_CLASS } from './styles';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { isClientMode, isFrontendOnly } from '../../transport/runMode';
  import { hasScope } from '../../transport/scopes';
  import { backendHasCapability } from '../../stores/transportStatus.svelte';
  import { isNativeShell } from '../../native/platform';
  import {
    enrollBiometricStepUp,
    syncBiometricStepUpStatus,
  } from '../../native/biometricStepUp';
  import { PasskeyAbandonedError } from '../../transport/passkey';
  import {
    attachBackendFromLink,
    awaitAttachedActivation,
    detachAttachedBackend,
    onPendingAttachmentsChanged,
    pendingAttachments,
    type PendingAttachedBackend,
  } from '../../transport/backendAttach';
  import { scanPairingQr } from '../../native/qr';
  import { clientDeviceName } from '../../stores/clientDeviceName.svelte';
  import { backendOfflineLabel, backendReachable, getAttachedBackends } from '../../stores/attachedBackends.svelte';
  import {
    addSystem,
    getPendingAttachments,
    loadSystems,
    removeSystem,
    systemsLoaded,
    systemStatus,
  } from '../../stores/systems.svelte';

  let { scanQr = scanPairingQr }: {
    /** The camera read; a test answers it with the text a code carries. */
    scanQr?: () => Promise<string | null>;
  } = $props();

  const clientMode = isClientMode();
  // A phone and a frontend-only desktop each manage their own connections.
  // The legacy token relay still has no local management service.
  const nativeShell = isNativeShell() && !clientMode;
  let offHost = $derived(!hasScope('host'));
  // The desktop's own profile list, which is what `host` gates.
  let hostList = $derived((!clientMode || isFrontendOnly()) && !offHost);
  let unavailable = $derived(!hostList && !nativeShell);
  let canAdd = $derived(hostList || nativeShell);
  // Computers belongs to the local controller, which is not an execution
  // backend entry in frontend-only mode.
  let nearbyPairing = $derived(hostList && backendHasCapability('pairing.nearby.v1'));
  let ownDevices = $derived(hostList && backendHasCapability('own-devices.v1'));

  let home = $derived(getAttachedBackends().find((entry) => entry.home));
  let pending = $derived(getPendingAttachments());
  let loaded = $derived(systemsLoaded());

  // ONE list for both realizations: the transport registry, which is what
  // every mutation path here already writes (the desktop's store publishes
  // each `ListBackends` answer into it, the shell's transport attaches and
  // detaches it directly). The registry keeps attach order; the desktop
  // list has always rendered in `ListBackends` order, which is id-sorted
  // (deviceclient sorts sessions by BackendID), so the desktop branch
  // sorts a copy to keep the rows where they were.
  let computers = $derived.by(() => {
    const others = getAttachedBackends().filter((entry) => !entry.home);
    return nativeShell ? others : [...others].sort((a, b) => (a.id < b.id ? -1 : 1));
  });

  // The pending map has no rune of its own and gets one here, fed by the
  // transport's change listener.
  let shellPending = $state.raw<readonly PendingAttachedBackend[]>([]);

  let link = $state('');
  let sshOpen = $state(false);
  let adding = $state(false);
  let connectionError = $state('');
  let acting = $state(false);
  let armedRemove: string | null = $state(null);
  // The computer the host refused to forget until confirmed: agent thread
  // requests are still open there, or finished jobs held for archived
  // conversations would be discarded. The refusal toast says what confirming
  // costs, so the next click carries the abandon the host asked for.
  let armedAbandon: string | null = $state(null);
  // An armed Remove disarms after REMOVE_ARM_MS, the way Revoke does, so a
  // destructive button never stays one click away. Forget anyway does not:
  // it follows a refusal that says what forgetting discards, and the
  // person reads that without racing a timer.
  const life = createLifetime();
  onDestroy(life.dispose);
  let disarm: (() => void) | null = null;
  function arm(id: string): void {
    armedRemove = id;
    disarm?.();
    disarm = life.timeout(() => {
      armedRemove = null;
      armedAbandon = null;
    }, REMOVE_ARM_MS);
  }
  function disarmRemove(): void {
    disarm?.();
    disarm = null;
    armedRemove = null;
    armedAbandon = null;
  }
  let biometricOffer: { backendId: string; name: string } | null = $state(null);
  let biometricEnrolling = $state(false);
  let setupOffer = $derived(computerSetupOffer());
  let setupTarget = $derived(computerSetupTarget());

  onMount(() => {
    if (hostList) void loadSystems().catch((err) => addErrorToast(errString(err), err));
    if (!nativeShell) return;
    shellPending = pendingAttachments();
    return onPendingAttachmentsChanged(() => {
      shellPending = pendingAttachments();
    });
  });

  async function submitLink(address = link): Promise<void> {
    const raw = address.trim();
    if (!raw || adding) return;
    adding = true;
    connectionError = '';
    try {
      if (nativeShell) {
        const attached = await attachBackendFromLink(raw, clientDeviceName());
        link = '';
        // The form is free the moment the REDEMPTION lands, and the
        // pending row below carries the rest. Holding `adding` for the
        // confirmation window would disable the field for up to ten
        // minutes while somebody walks to another machine, and the number
        // to compare is on the row rather than in a toast that scrolls
        // away before they get there.
        void awaitAttachedActivation(attached.id)
          .then(async (outcome) => {
            // A pairing withdrawn from this page (Cancel below, or a
            // second link for the same computer) ended by a choice, and a
            // choice gets no warning.
            if (outcome === 'withdrawn') return;
            addToast(
              outcome === 'attached' ? 'success' : 'warning',
              outcome === 'attached'
                ? `${attached.name} is attached.`
                : `${attached.name} was not confirmed in time. Ask for a new pairing link.`,
            );
            if (outcome === 'attached') {
              offerComputerSetup(attached.id);
              await ignoreRejection(async () => {
                const snap = await syncBiometricStepUpStatus(attached.id);
                if (
                  snap.hardwareAvailable &&
                  snap.canEnroll &&
                  (!snap.enrolledOnBackend || snap.invalidated)
                ) {
                  biometricOffer = { backendId: attached.id, name: attached.name };
                }
              }, 'best-effort');
            }
          })
          // Outside the try below, which has already returned: a failure
          // to open the socket after the confirmation still has somebody
          // waiting to be told.
          .catch((err) => addErrorToast(errString(err), err));
        return;
      }
      await addSystem(raw);
      link = '';
    } catch (err) {
      connectionError = errString(err);
    } finally {
      adding = false;
    }
  }

  // The camera is the phone's paste. What it reads is the same string the
  // field takes, so it fills the field and goes through the same submit:
  // there is one way to attach a machine here, and scanning is a second
  // way to reach it rather than a second copy of it. A scan is the person
  // choosing that computer, so it connects without a second tap; a code
  // that is not a pairing link stays in the field with the submit's error.
  async function scan(): Promise<void> {
    const text = await scanQr();
    // Null is a cancelled scan, which is not a failure and gets no
    // message: the person is exactly where they were.
    if (text === null) return;
    link = text;
    await submitLink(text);
  }

  async function remove(id: string): Promise<void> {
    if (armedRemove !== id) {
      armedAbandon = null;
      arm(id);
      return;
    }
    disarm?.();
    acting = true;
    try {
      await removeSystem(id, armedAbandon === id);
      disarmRemove();
    } catch (err) {
      addErrorToast(errString(err), err);
      if (forgetNeedsConfirmation(err)) {
        disarm?.();
        disarm = null;
        armedRemove = id;
        armedAbandon = id;
      } else {
        disarmRemove();
      }
    } finally {
      acting = false;
    }
  }

  /** The refusals a second confirm can answer. */
  const FORGET_CONFIRMATIONS: ReadonlySet<unknown> = new Set(['thread_requests_open', 'remote_completions_held']);
  function forgetNeedsConfirmation(err: unknown): boolean {
    return !!err && typeof err === 'object' && FORGET_CONFIRMATIONS.has((err as { code?: unknown }).code);
  }

  /**
   * The shell's removal. Armed in two steps like the desktop's, and one
   * call: the socket, the credential and the stored address all belong to
   * the transport, and it closes them in the order that keeps a session
   * from ever outliving the address it is presented at
   * (transport/backendAttach.ts).
   *
   * Synchronous, so there is no in-flight state to disable rows for.
   */
  function detachMachine(id: string): void {
    if (armedRemove !== id) {
      arm(id);
      return;
    }
    disarmRemove();
    detachAttachedBackend(id);
    // The legacy singleton is closed permanently; a new document drops its
    // old endpoint and boots from the remaining independent pairings.
    if (id === HOME_BACKEND || getAttachedBackends().length === 0) location.reload();
  }

  /**
   * A pairing nobody is going to confirm. No arming step: nothing has
   * been granted yet, so a slip costs nothing. The desktop's row is a
   * profile the host already holds (`RemoveBackend` takes a pending one
   * and the store retires the row); the shell's is a slot the transport
   * opened, and the same detach that removes a computer closes it.
   */
  async function cancelPending(id: string): Promise<void> {
    if (nativeShell) {
      detachAttachedBackend(id);
      return;
    }
    acting = true;
    try {
      await removeSystem(id);
    } catch (err) {
      addErrorToast(errString(err), err);
    } finally {
      acting = false;
    }
  }

  async function enableOfferedBiometric(): Promise<void> {
    if (!biometricOffer || biometricEnrolling) return;
    const offer = biometricOffer;
    biometricEnrolling = true;
    try {
      await enrollBiometricStepUp(offer.backendId);
      addToast('success', `Enabled biometric confirmation for ${offer.name}.`);
      if (biometricOffer?.backendId === offer.backendId) biometricOffer = null;
    } catch (err) {
      if (!(err instanceof PasskeyAbandonedError)) {
        addErrorToast(`Failed to enable biometric confirmation: ${errString(err)}`, err);
      }
    } finally {
      biometricEnrolling = false;
    }
  }

  function statusText(id: string, lastReachedMs = 0): string {
    return backendReachable(id) ? 'Connected' : backendOfflineLabel(id, lastReachedMs);
  }

  // One row shape for both realizations. The desktop's pending pairing
  // comes off the host list and the shell's off the transport, but what a
  // person has to see is the same number either way, so the markup is
  // written once and the source is the branch.
  // The computer whose agents get remote tools. Every attached computer can
  // be one; the picker shows only when there is a choice to make.
  let agentSources = $derived(getAttachedBackends());
  let pickedAgentSource = $state<BackendKey | null>(null);
  let agentSource = $derived.by(() => {
    if (pickedAgentSource !== null && agentSources.some((entry) => entry.id === pickedAgentSource)) return pickedAgentSource;
    return (agentSources.find((entry) => entry.id === HOME_BACKEND) ?? agentSources[0])?.id ?? null;
  });
  const accessPage = settingsBreadcrumb('remote');

  let pendingRows = $derived(nativeShell ? shellPending : pending);
  let nothingAttached = $derived(
    nativeShell ? computers.length === 0 : loaded && computers.length === 0,
  );
</script>

<section data-testid={unavailable ? 'systems-section-unavailable' : 'systems-section'}>
  <div class="mb-4"><DeviceNameField /></div>
  {#if nativeShell && biometricOffer}
    <div
      data-testid="systems-biometric-offer"
      class="mb-4 flex items-center justify-between gap-3 rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
    >
      <div class="min-w-0 flex-1">
        <p class="text-xs font-medium text-fg">Enable biometric confirmation for {biometricOffer.name}?</p>
        <p class="mt-0.5 text-[0.6875rem] text-fg-muted">
          Approve protected changes on {biometricOffer.name} from this device without returning to your computer.
        </p>
      </div>
      <div class="flex shrink-0 items-center gap-1.5">
        <Button
          variant="primary"
          size="xs"
          disabled={biometricEnrolling}
          onclick={() => void enableOfferedBiometric()}
        >
          {biometricEnrolling ? 'Enabling…' : 'Enable'}
        </Button>
        <Button
          variant="ghost"
          size="xs"
          disabled={biometricEnrolling}
          onclick={() => { biometricOffer = null; }}
        >
          Not now
        </Button>
      </div>
    </div>
  {/if}
  {#if setupOffer !== null && canSetUpComputer(setupOffer)}
    <div
      data-testid="computer-setup-offer"
      class="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-[var(--radius-field)] border border-accent/30 bg-accent/5 px-3 py-2.5"
    >
      <div class="min-w-0 flex-1">
        <p class="text-xs font-medium text-fg">Set up {setupComputerName(setupOffer)}?</p>
        <p class="mt-0.5 text-[0.6875rem] text-fg-muted">
          Copy preferences, clone projects and sign in to providers there. Each step is optional.
        </p>
      </div>
      <div class="flex shrink-0 items-center gap-1.5">
        <Button variant="primary" size="xs" onclick={() => { if (setupOffer !== null) openComputerSetup(setupOffer); }}>Set up</Button>
        <Button variant="ghost" size="xs" onclick={dismissComputerSetupOffer}>Not now</Button>
      </div>
    </div>
  {/if}
  {#if nativeShell && ownDeviceConnectionsWaiting().length}
    <p class="mb-4 text-xs text-fg-muted" role="status">Waiting to connect your devices: {ownDeviceConnectionsWaiting().join(', ')}. Retrying automatically.</p>
  {/if}
  {#if home}
    <div data-testid="home-computer" class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-3 mb-4">
      <div class="flex min-w-0 items-center gap-3">
        <p class="min-w-0 flex-1 truncate text-sm font-medium text-fg">{backendDisplayName(home)}</p>
        {#if nativeShell}
          <Button variant={armedRemove === HOME_BACKEND ? 'danger' : 'danger-ghost'} size="xs" onclick={() => detachMachine(HOME_BACKEND)}>
            {armedRemove === HOME_BACKEND ? 'Confirm remove' : 'Remove'}
          </Button>
        {/if}
      </div>
      <p class="text-xs text-fg-muted">{statusText(HOME_BACKEND)}{hostList ? ' · This computer' : ''}</p>
      <ComputerId backend={HOME_BACKEND} />
      <ComputerNickname backend={HOME_BACKEND} />
      <ComputerActions backend={HOME_BACKEND} />
      <ComputerConnection backend={HOME_BACKEND} />
    </div>
  {/if}
  {#if !unavailable}
    <div class="mt-3 flex flex-col gap-1.5">
      {#each pendingRows as row (row.id)}
        <div
          class="flex flex-col gap-2 rounded-[var(--radius-field)] border border-accent/30 bg-accent/5 px-3 py-2.5"
          data-testid="pending-attachment"
        >
          <div class="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
            <div class="flex min-w-0 flex-col gap-0.5">
              <p class="text-[0.75rem] font-medium text-fg">
                Waiting for {row.name || row.endpoint} to confirm
              </p>
              <p class="text-[0.71875rem] leading-snug text-fg-muted">
                On that computer, allow this device only if it shows this exact number.
              </p>
            </div>
            <div class="flex items-center gap-3">
              <p
                class="text-2xl font-semibold tracking-[0.2em] tabular-nums text-fg"
                aria-label="Verification number"
              >
                {row.verificationNumber}
              </p>
              <Button variant="ghost" size="xs" disabled={acting} onclick={() => void cancelPending(row.id)}>
                Cancel
              </Button>
            </div>
          </div>
        </div>
      {/each}

      {#each computers as computer (computer.id)}
        {@const status = systemStatus(computer.id)}
        <div
          class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
          data-testid={nativeShell ? 'attached-machine' : 'attached-system'}
        >
          <div class="flex items-center gap-3">
            <span class="text-fg-hint"><Icon icon={MonitorIcon} size={18} strokeWidth={1.75} /></span>
            <div class="flex min-w-0 flex-1 flex-col gap-0.5">
              <p class="truncate text-[0.75rem] font-medium text-fg">{backendDisplayName(computer)}</p>
              <p class="truncate text-[0.6875rem] text-fg-hint">
                {statusText(computer.id, status?.lastReachedMs ?? 0)}
              </p>
            </div>
            <Button
              variant={armedRemove === computer.id ? 'danger' : 'danger-ghost'}
              size="xs"
              disabled={!nativeShell && acting}
              onclick={() => (nativeShell ? detachMachine(computer.id) : void remove(computer.id))}
            >
              {armedAbandon === computer.id
                ? 'Forget anyway'
                : armedRemove === computer.id
                  ? 'Confirm remove'
                  : 'Remove'}
            </Button>
          </div>
          <ComputerId backend={computer.id} />
          <ComputerNickname backend={computer.id} />
          {#if status?.deviceNameSyncError}
            <p class="mt-2 text-xs text-fg-muted">Device name update pending: {status?.deviceNameSyncError ?? ''}</p>
          {/if}
          {#if status?.ownDeviceSyncError}
            <p class="mt-2 text-xs text-fg-muted" role="status">Device connections pending: {status?.ownDeviceSyncError ?? ''}</p>
          {/if}
          <ComputerActions backend={computer.id} />
          <ComputerConnection backend={computer.id} />
        </div>
      {/each}

      {#if nothingAttached && pendingRows.length === 0}
        <p class="px-0.5 text-[0.71875rem] text-fg-muted" data-testid="systems-empty">
          No other computers connected.
        </p>
      {/if}
    </div>
  {/if}
  <div class="mt-5 rounded-xl border border-border-subtle bg-surface-0 p-4">
    <SettingsHeader title="Connect another computer" description={nativeShell
      ? `On that computer, open ${accessPage} and choose Allow a device to connect → Phone or tablet. Scan its QR code here.`
      : nearbyPairing
        ? `On that computer, open ${accessPage} and choose Allow a device to connect → Another computer.`
        : `On that computer, open ${accessPage} and choose Allow a device to connect. Paste its pairing link here.`} />

    {#if canAdd}
      {#if nearbyPairing}<NearbyComputers connecting={adding} onConnect={submitLink} />{/if}
      {#if ownDevices}<p class="mb-3 text-xs text-fg-muted">Pair your own computers once to connect them in both directions. Their existing devices join too.</p>{/if}
      <form
        class="mt-3 flex flex-wrap items-center gap-2"
        onsubmit={(e) => {
          e.preventDefault();
          void submitLink();
        }}
      >
        <input
          type="text"
          class="{INPUT_CLASS} min-w-0 flex-1 compact:basis-full"
          placeholder={nearbyPairing ? 'Computer address or pairing link' : 'Pairing link'}
          aria-label={nearbyPairing ? 'Computer address or pairing link' : 'Pairing link'}
          bind:value={link}
          disabled={adding}
          autocomplete="off"
          spellcheck={false}
        />
        {#if nativeShell}
          <Button
            variant="secondary"
            size="sm"
            class="shrink-0"
            disabled={adding}
            onclick={() => void scan()}
          >
            Scan
          </Button>
        {/if}
        <Button type="submit" variant="primary" size="sm" class="shrink-0" disabled={adding || !link.trim()}>
          Connect
        </Button>
      </form>
      {#if nearbyPairing}
        <p class="mt-2 text-xs text-fg-muted">An address works while that computer has Allow a device to connect open. A pairing link works any time.</p>
      {/if}
      {#if connectionError}<p class="mt-2 text-xs text-error" role="alert">{connectionError}</p>{/if}
      {#if hostList}
        <Button variant="ghost" size="sm" class="mt-2" onclick={() => { sshOpen = true; }}>Connect over SSH…</Button>
      {/if}
    {:else}
      <p class="text-xs text-fg-muted">Open the desktop app to add another computer to this window.</p>
    {/if}
    <details class="mt-3 text-xs text-fg-muted">
      <summary class="{DISCLOSURE_SUMMARY_CLASS} font-medium">Set up a headless computer</summary>
      <p class="mt-2">Install Agent Overflow on that computer (on Linux, <code>install.sh --headless</code>), then run:</p>
      <pre class="mt-2 overflow-x-auto rounded-lg bg-surface-1 p-3 text-xs"><code>agent-overflow service install
agent-overflow pair --lan</code></pre>
      <p class="mt-2">Open the printed link on your phone or paste it here. Confirm the matching number in the terminal.</p>
      <p class="mt-2" data-testid="headless-lifetime">On Linux the service stops when you log out unless lingering is on: run <code>loginctl enable-linger $USER</code> there once (it may need an administrator). On macOS it runs while you are logged in.</p>
    </details>
  </div>
  {#if agentSource !== null}
    <div class="mt-5 rounded-xl border border-border-subtle bg-surface-0 p-4">
      {#if agentSources.length > 1}
        <div class="mb-3 max-w-sm">
          <ComputerSelect label="Agents on" value={agentSource} onchange={(next) => { pickedAgentSource = next; }} />
        </div>
      {/if}
      {#key agentSource}<AgentComputersSection backend={agentSource} />{/key}
    </div>
  {/if}
</section>

{#if sshOpen}<SSHConnectModal onClose={() => { sshOpen = false; }} />{/if}
{#if setupTarget !== null}{#key setupTarget}<ComputerSetupModal destination={setupTarget} />{/key}{/if}
