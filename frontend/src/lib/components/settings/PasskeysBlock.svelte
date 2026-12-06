<script lang="ts">
  import { settingsComputer } from './settingsComputer';
  const { backend, call, onHost } = settingsComputer();

  // Settings → Remote access → Devices → Passkeys: the credentials that let a
  // browser sign in with no link, and that let a REMOTE owner satisfy
  // step-up (docs/specs/remote-access.md §4 "Passkeys").
  //
  // A block inside DevicesSection rather than a section of its own,
  // because a passkey is not a device and the neighbouring list is the
  // reason that matters: revoking a device signs it out, removing a
  // passkey does not. The two live together so the difference is read
  // rather than assumed.
  //
  // Mounted only where DevicesSection already resolved `access:admin`, so
  // the passive-load rule is satisfied structurally (stores/AGENTS.md § A
  // PASSIVE load asks before it fires) rather than by a second copy of the
  // same check.
  import { untrack } from 'svelte';
  import Fingerprint from '@lucide/svelte/icons/fingerprint';
  import KeyRound from '@lucide/svelte/icons/key-round';
  import Button from '../primitives/Button.svelte';
  import PairDeviceModal from './PairDeviceModal.svelte';
  import { isNativeShell } from '../../native/platform';
  import {
    enrollBiometricStepUp,
    removeBiometricStepUp,
    syncBiometricStepUpStatus,
  } from '../../native/biometricStepUp';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import { biometricStepUpSnapshot } from '../../transport/biometricStepUpState';
  import {
    BeginPasskeyRegistration,
    FinishPasskeyRegistration,
    ListPasskeys,
    ListPasskeyHosts,
    DeletePasskey,
    type PasskeyHost,
    type PasskeySummary,
  } from '../../stores/bindings';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { relativeTime } from '../../utils/format';
  import {
    answerChallenge,
    PasskeyAbandonedError,
    passkeysSupported,
    passkeysUsable,
  } from '../../transport/passkey';
  import { clientDeviceName } from '../../stores/clientDeviceName.svelte';

  interface Props {
    /** Incremented by the parent disclosure when opened so Tailscale/domain changes are picked up. */
    refreshKey?: number;
    /** Fired when a passkey setup pairing changes the device list behind this block. */
    onChanged?: () => void;
  }

  let { refreshKey = 0, onChanged }: Props = $props();

  let passkeys = $state<PasskeySummary[]>([]);
  let hosts = $state<PasskeyHost[]>([]);
  let hostsLoaded = $state(false);
  let hostsSupported = $state(true);
  let setupOpen = $state(false);
  let acting = $state(false);
  let loadGeneration = 0;
  let refreshOnFocus = $state(false);
  // Two-step remove, the same arming shape the revoke controls beside this
  // block use: one armed control at a time, cleared on a timer.
  let armed = $state<string | null>(null);
  let armTimer: ReturnType<typeof setTimeout> | null = null;

  const BIOMETRIC_ARM_ID = '__biometric_step_up__';
  const nativeShell = isNativeShell();
  const biometricSnap = $derived(biometricStepUpSnapshot(backend));
  const showBiometricBlock = $derived(
    nativeShell &&
      (biometricSnap.enrolledOnBackend || (biometricSnap.synced && biometricSnap.hardwareAvailable)),
  );
  const biometricActive = $derived(
    biometricSnap.hardwareAvailable &&
      biometricSnap.enrolledOnBackend &&
      biometricSnap.localKeyPresent &&
      !biometricSnap.invalidated,
  );
  const biometricStale = $derived(
    biometricSnap.enrolledOnBackend && (!biometricSnap.localKeyPresent || biometricSnap.invalidated),
  );

  // Attached computers are proxied through the home backend without the
  // browser's Origin header, so a remote HTTPS backend evaluates `current` and
  // `usableHere` against its own TLS Host rather than this page's origin. A
  // WebAuthn ceremony can only run against the origin serving this page.
  const onHomeBackend = $derived(backend === HOME_BACKEND);
  const currentHost = $derived(onHomeBackend ? (hosts.find((h) => h.current) ?? null) : null);
  const isHost = $derived(onHost());
  const hasUsableHere = $derived(onHomeBackend && passkeys.some((p) => p.usableHere));
  const webAuthnAvailable = $derived(passkeysSupported());
  const legacyUsable = $derived(passkeysUsable(backend));
  const canEnableBiometric = $derived(
    biometricSnap.hardwareAvailable &&
      (!biometricSnap.enrolledOnBackend || biometricStale) &&
      (biometricSnap.canEnroll || legacyUsable),
  );

  type AddMode = 'direct' | 'setup-modal' | 'need-host' | 'wrong-origin' | 'unsupported' | 'none';
  const addMode = $derived.by((): AddMode => {
    if (!hostsLoaded || !hostsSupported) return legacyUsable ? 'direct' : 'none';
    if (hosts.length === 0) return 'none';
    if (currentHost !== null) {
      if (!webAuthnAvailable) return 'unsupported';
      if (isHost || hasUsableHere) return 'direct';
      return 'need-host';
    }
    if (isHost) return 'setup-modal';
    return 'wrong-origin';
  });
  const canAdd = $derived(addMode === 'direct' || addMode === 'setup-modal');

  async function load(): Promise<void> {
    const request = ++loadGeneration;
    const [listResult, hostsResult] = await Promise.allSettled([
      call(() => ListPasskeys()),
      call(() => ListPasskeyHosts()),
      ...(nativeShell ? [syncBiometricStepUpStatus(backend)] : []),
    ]);
    if (request !== loadGeneration) return;
    if (listResult.status === 'fulfilled') {
      passkeys = listResult.value;
    } else {
      addErrorToast(`Failed to load passkeys: ${errString(listResult.reason)}`, listResult.reason);
    }
    if (hostsResult.status === 'fulfilled') {
      hosts = hostsResult.value;
      hostsSupported = true;
      hostsLoaded = true;
    } else {
      hosts = [];
      hostsSupported = false;
      hostsLoaded = true;
    }
  }

  function addPasskey(): void {
    if (acting || !canAdd) return;
    if (addMode === 'setup-modal') {
      refreshOnFocus = true;
      setupOpen = true;
      return;
    }
    void register();
  }

  // Only the BEGIN is step-up gated, and nothing here says so: the
  // transport runs the ceremony for whatever it refuses
  // (transport/stepUp.ts). On the owner's own screen host presence
  // satisfies the gate and nothing prompts; on a remote device an
  // EXISTING passkey proves it, then the create below asks for the new
  // one. The finish rides the ceremony handle that begin returned, which
  // is single-use and short-lived — one proof per registration is the
  // granularity, and a second would ask the authenticator to assert with
  // the credential it just created and the backend has not stored yet
  // (internal/app/app_passkey.go argues it).
  async function register(): Promise<void> {
    if (acting || addMode !== 'direct') return;
    acting = true;
    try {
      const label = clientDeviceName();
      const challenge = await call(() => BeginPasskeyRegistration(label));
      const response = await answerChallenge(
        { ceremonyId: challenge.ceremonyId, options: challenge.options },
        'create',
      );
      const added = await call(() => FinishPasskeyRegistration(
        challenge.ceremonyId,
        JSON.parse(response) as unknown,
      ));
      addToast('success', `Added a passkey for ${added.label}.`);
      await load();
    } catch (err) {
      // Dismissing the prompt is not a failure and gets no error: nothing
      // went wrong, somebody changed their mind.
      if (!(err instanceof PasskeyAbandonedError)) {
        addErrorToast(`Failed to add a passkey: ${errString(err)}`, err);
      }
    } finally {
      acting = false;
    }
  }

  function removePasskey(passkey: PasskeySummary): void {
    if (acting) return;
    if (armed !== passkey.id) {
      armed = passkey.id;
      if (armTimer) clearTimeout(armTimer);
      armTimer = setTimeout(() => {
        armed = null;
      }, 4_000);
      return;
    }
    if (armTimer) clearTimeout(armTimer);
    armed = null;
    void (async () => {
      acting = true;
      try {
        // No step-up: removing issues nothing, and the device you can
        // still reach has to be able to remove the credential on the one
        // you cannot (internal/app/AGENTS.md).
        await call(() => DeletePasskey(passkey.id));
      } catch (err) {
        addErrorToast(`Failed to remove the passkey: ${errString(err)}`, err);
      } finally {
        acting = false;
        await load();
      }
    })();
  }

  async function enableBiometric(): Promise<void> {
    if (acting || !canEnableBiometric) return;
    acting = true;
    try {
      await enrollBiometricStepUp(backend);
      addToast('success', 'Enabled biometric confirmation on this device.');
      await load();
    } catch (err) {
      if (!(err instanceof PasskeyAbandonedError)) {
        addErrorToast(`Failed to enable biometric confirmation: ${errString(err)}`, err);
      }
    } finally {
      acting = false;
    }
  }

  function removeBiometric(): void {
    if (acting || !biometricSnap.enrolledOnBackend) return;
    if (armed !== BIOMETRIC_ARM_ID) {
      armed = BIOMETRIC_ARM_ID;
      if (armTimer) clearTimeout(armTimer);
      armTimer = setTimeout(() => {
        armed = null;
      }, 4_000);
      return;
    }
    if (armTimer) clearTimeout(armTimer);
    armed = null;
    void (async () => {
      acting = true;
      try {
        await removeBiometricStepUp(backend);
        addToast('success', 'Removed biometric confirmation from this device.');
      } catch (err) {
        addErrorToast(`Failed to remove biometric confirmation: ${errString(err)}`, err);
      } finally {
        acting = false;
        await load();
      }
    })();
  }

  function biometricMeta(): string {
    const parts: string[] = [];
    if (biometricSnap.keyLevel === 'strongbox') parts.push('StrongBox hardware key');
    else if (biometricSnap.keyLevel === 'tee') parts.push('TEE hardware key');
    if (biometricSnap.enrolledAtMs) parts.push(`enabled ${relativeTime(biometricSnap.enrolledAtMs)}`);
    return parts.join(' · ');
  }

  // What a row says about itself under its name. The clone warning is not
  // in here: it is an anomaly and gets its own error-styled line, the way
  // a standing credential does on a revoked device.
  function meta(passkey: PasskeySummary): string {
    const parts: string[] = [];
    if (passkey.relyingPartyId) parts.push(passkey.relyingPartyId);
    if (passkey.backedUp) parts.push('synced');
    if (passkey.lastUsedAtMs) parts.push(`last used ${relativeTime(passkey.lastUsedAtMs)}`);
    else parts.push(`added ${relativeTime(passkey.createdAtMs)}`);
    return parts.join(' · ');
  }

  $effect(() => {
    void refreshKey;
    untrack(() => void load());
  });

  $effect(() => {
    return () => {
      if (armTimer) clearTimeout(armTimer);
    };
  });

  $effect(() => {
    if (!refreshOnFocus) return;
    const onFocus = (): void => {
      // Keep listening while the setup modal is open because passkey setup
      // spans two returns to the desktop window (number confirmation, then
      // passkey save). Unarm on the first focus once the modal has closed.
      if (!setupOpen) refreshOnFocus = false;
      void load();
    };
    window.addEventListener('focus', onFocus);
    return () => {
      window.removeEventListener('focus', onFocus);
    };
  });
</script>

<div class="mt-4 flex flex-col gap-1.5" data-testid="passkeys-block">
  {#if showBiometricBlock}
    <div
      class="mb-2 rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
      data-testid="biometric-step-up-block"
    >
      <div class="flex items-center gap-3">
        <span class="text-fg-hint"><Fingerprint size={18} strokeWidth={1.75} /></span>
        <div class="flex min-w-0 flex-1 flex-col gap-0.5">
          <p class="text-[0.75rem] font-medium text-fg">Biometric confirmation (this device)</p>
          <p class="text-[0.6875rem] leading-snug text-fg-muted">
            {#if biometricActive}
              Active on this device{biometricMeta() ? ` · ${biometricMeta()}` : ''}.
            {:else if biometricStale}
              Hardware key unavailable on this device. {canEnableBiometric
                ? 'Re-enable or remove it.'
                : 'Remove it or pair this device again to enroll a new one.'}
            {:else if canEnableBiometric}
              Confirm protected changes on this device with a hardware-backed biometric key.
            {:else}
              Pair this device again to enable hardware biometric confirmation.
            {/if}
          </p>
        </div>
        <div class="flex shrink-0 items-center gap-1.5">
          {#if canEnableBiometric}
            <Button
              variant="ghost"
              size="xs"
              disabled={acting}
              onclick={() => void enableBiometric()}
            >
              {biometricStale ? 'Re-enable' : 'Enable'}
            </Button>
          {/if}
          {#if biometricSnap.enrolledOnBackend}
            <Button
              variant={armed === BIOMETRIC_ARM_ID ? 'danger' : 'danger-ghost'}
              size="xs"
              disabled={acting}
              onclick={removeBiometric}
            >
              {armed === BIOMETRIC_ARM_ID ? 'Confirm remove' : 'Remove'}
            </Button>
          {/if}
        </div>
      </div>
    </div>
  {/if}

  <div class="flex items-start justify-between gap-4 px-0.5">
    <div class="flex min-w-0 flex-col gap-0.5">
      <p class="text-[0.75rem] font-medium text-fg">Passkeys</p>
      <p class="text-[0.71875rem] leading-snug text-fg-muted">
        {#if canAdd}
          A passkey signs a browser in without a pairing link, and confirms changes that
          otherwise need you at the computer running Agent Overflow. Removing one does not
          sign any device out. Revoke the device for that.
        {:else if addMode === 'need-host' && currentHost}
          Add the first passkey for {currentHost.rpId} from the computer running Agent Overflow.
        {:else if addMode === 'wrong-origin' && hosts[0]}
          Passkeys work over HTTPS. Open {hosts[0].url} to use or add passkeys.
        {:else if addMode === 'unsupported'}
          This browser cannot use passkeys here. Open this address over HTTPS in a supported browser.
        {:else}
          Passkeys need Tailscale with HTTPS or a custom domain in Remote access settings.
        {/if}
      </p>
    </div>
    <Button
      variant="ghost"
      size="sm"
      class="shrink-0"
      disabled={acting || !canAdd}
      onclick={addPasskey}
    >
      Add a passkey
    </Button>
  </div>

  {#each passkeys as passkey (passkey.id)}
    <div
      class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
      data-testid="passkey-row"
    >
      <div class="flex items-center gap-3">
        <span class="text-fg-hint"><KeyRound size={18} strokeWidth={1.75} /></span>
        <div class="flex min-w-0 flex-1 flex-col gap-0.5">
          <p class="truncate text-[0.75rem] font-medium text-fg">{passkey.label}</p>
          <p class="text-[0.6875rem] text-fg-hint">{meta(passkey)}</p>
        </div>
        <Button
          variant={armed === passkey.id ? 'danger' : 'danger-ghost'}
          size="xs"
          disabled={acting}
          onclick={() => removePasskey(passkey)}
        >
          {armed === passkey.id ? 'Confirm remove' : 'Remove'}
        </Button>
      </div>
      {#if !passkey.usable}
        <p class="mt-1.5 pl-[1.875rem] text-[0.6875rem] leading-snug text-fg-muted">
          Registered for {passkey.relyingPartyId}. Available when that address is active.
        </p>
      {:else if currentHost !== null && !passkey.usableHere}
        <p class="mt-1.5 pl-[1.875rem] text-[0.6875rem] leading-snug text-fg-muted">
          Works on {passkey.relyingPartyId}, not on this address.
        </p>
      {/if}
      {#if passkey.cloneWarning}
        <p
          class="mt-1.5 pl-[1.875rem] text-[0.6875rem] leading-snug text-error"
          data-testid="passkey-clone-warning"
        >
          This passkey's use counter stopped moving, which can mean a copy of it exists
          somewhere. It still works; remove it and add a new one if you did not expect that.
        </p>
      {/if}
    </div>
  {/each}

  {#if passkeys.length === 0 && addMode !== 'none'}
    <p class="px-0.5 text-[0.71875rem] text-fg-muted">No passkey is registered for this backend.</p>
  {/if}
</div>

{#if setupOpen && hosts.length > 0}
  <PairDeviceModal
    open={setupOpen}
    remoteReachable={true}
    canEnrollOwnDevice={null}
    passkeyHosts={hosts}
    onClose={() => {
      setupOpen = false;
      void load();
    }}
    onChanged={() => {
      void load();
      onChanged?.();
    }}
  />
{/if}
