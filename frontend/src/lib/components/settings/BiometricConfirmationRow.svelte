<script lang="ts">
  // Settings → Devices → Access & network → Security: the phone's own
  // hardware key that confirms protected changes on this computer, so a
  // step-up needs no passkey. Phone app only; renders nothing elsewhere and
  // nothing until the hardware and the computer's status are known.
  import { onDestroy, onMount } from 'svelte';
  import Fingerprint from '@lucide/svelte/icons/fingerprint';
  import Button from '../primitives/Button.svelte';
  import { settingsComputer } from './settingsComputer';
  import { isNativeShell } from '../../native/platform';
  import {
    enrollBiometricStepUp,
    removeBiometricStepUp,
    syncBiometricStepUpStatus,
  } from '../../native/biometricStepUp';
  import { biometricStepUpSnapshot } from '../../transport/biometricStepUpState';
  import { PasskeyAbandonedError, passkeysUsable } from '../../transport/passkey';
  import { addToast } from '../../stores/toast.svelte';
  import { reportedAction } from '../../stores/reportedAction';
  import { relativeTime } from '../../utils/format';
  import { createLifetime } from '../../utils/lifetime';

  /** How long an armed Remove waits for its confirming click. */
  const ARM_MS = 4_000;

  const { backend } = settingsComputer();
  const nativeShell = isNativeShell();
  const snap = $derived(biometricStepUpSnapshot(backend));
  const shown = $derived(nativeShell && (snap.enrolledOnBackend || (snap.synced && snap.hardwareAvailable)));
  const active = $derived(snap.hardwareAvailable && snap.enrolledOnBackend && snap.localKeyPresent && !snap.invalidated);
  const stale = $derived(snap.enrolledOnBackend && (!snap.localKeyPresent || snap.invalidated));
  const canEnable = $derived(
    snap.hardwareAvailable && (!snap.enrolledOnBackend || stale) && (snap.canEnroll || passkeysUsable(backend)),
  );

  let acting = $state(false);
  let armed = $state(false);
  const life = createLifetime();
  onDestroy(life.dispose);
  let disarm: (() => void) | null = null;

  async function sync(): Promise<void> {
    // The snapshot carries what the computer answered, including that it
    // could not answer (`synced` stays false): nothing to report here.
    await syncBiometricStepUpStatus(backend);
  }
  onMount(() => {
    if (nativeShell) void sync();
  });

  // Dismissing the biometric prompt is not a failure and gets no error.
  const abandoned = (err: unknown): boolean => err instanceof PasskeyAbandonedError;

  async function enable(): Promise<void> {
    if (acting || !canEnable) return;
    acting = true;
    await reportedAction('Failed to enable biometric confirmation', async () => {
      await enrollBiometricStepUp(backend);
      addToast('success', 'Enabled biometric confirmation on this device.');
      await sync();
    }, { expected: abandoned });
    acting = false;
  }

  async function remove(): Promise<void> {
    if (acting || !snap.enrolledOnBackend) return;
    if (!armed) {
      armed = true;
      disarm?.();
      disarm = life.timeout(() => { armed = false; }, ARM_MS);
      return;
    }
    disarm?.();
    armed = false;
    acting = true;
    await reportedAction('Failed to remove biometric confirmation', async () => {
      await removeBiometricStepUp(backend);
      addToast('success', 'Removed biometric confirmation from this device.');
    });
    acting = false;
    await sync();
  }

  function meta(): string {
    const parts: string[] = [];
    if (snap.keyLevel === 'strongbox') parts.push('StrongBox hardware key');
    else if (snap.keyLevel === 'tee') parts.push('TEE hardware key');
    if (snap.enrolledAtMs) parts.push(`enabled ${relativeTime(snap.enrolledAtMs)}`);
    return parts.join(' · ');
  }
</script>

{#if shown}
  <div
    class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
    data-testid="biometric-step-up-block"
  >
    <div class="flex items-center gap-3">
      <span class="text-fg-hint"><Fingerprint size={18} strokeWidth={1.75} /></span>
      <div class="flex min-w-0 flex-1 flex-col gap-0.5">
        <p class="text-[0.75rem] font-medium text-fg">Biometric confirmation (this device)</p>
        <p class="text-[0.6875rem] leading-snug text-fg-muted">
          {#if active}
            Active on this device{meta() ? ` · ${meta()}` : ''}.
          {:else if stale}
            Hardware key unavailable on this device. {canEnable
              ? 'Re-enable or remove it.'
              : 'Remove it or pair this device again to enroll a new one.'}
          {:else if canEnable}
            Confirm protected changes on this device with a hardware-backed biometric key.
          {:else}
            Pair this device again to enable hardware biometric confirmation.
          {/if}
        </p>
      </div>
      <div class="flex shrink-0 items-center gap-1.5">
        {#if canEnable}
          <Button variant="ghost" size="xs" disabled={acting} onclick={() => void enable()}>
            {stale ? 'Re-enable' : 'Enable'}
          </Button>
        {/if}
        {#if snap.enrolledOnBackend}
          <Button variant={armed ? 'danger' : 'danger-ghost'} size="xs" disabled={acting} onclick={() => void remove()}>
            {armed ? 'Confirm remove' : 'Remove'}
          </Button>
        {/if}
      </div>
    </div>
  </div>
{/if}
