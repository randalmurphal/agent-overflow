<script lang="ts">
  // The redeeming half of device pairing (docs/specs/remote-access.md §4):
  // what a pairing link opens on the NEW device. Mounted by main.ts in
  // place of the app when the URL carries a `#pair=` fragment; the app
  // shell boots only after this screen finishes or the person abandons it.
  //
  // The flow the screen walks: name the device → spend the link
  // (deviceSession.redeemPairing) → show the verification number the
  // owner compares on their own screen → probe until the owner confirms
  // → hand back to main.ts. Refusals speak through authReason, the one
  // module that turns a refusal code into a sentence.
  import { onDestroy } from 'svelte';
  import Button from '../primitives/Button.svelte';
  import MicroLabel from '../primitives/MicroLabel.svelte';
  import SteppedSpinner from '../primitives/SteppedSpinner.svelte';
  import {
    PasskeyAbandonedError,
    answerChallenge,
    passkeyOfferAnswered,
    passkeysSupported,
    passkeysUsable,
    probePasskeyOffer,
  } from '../../transport/passkey';
  import {
    BeginPairedPasskeyRegistration,
    FinishPasskeyRegistration,
    PasskeyEnrollmentOffered,
  } from '../../stores/bindings';
  import { hasHomeEndpoint } from '../../transport/homeEndpoint';
  import { userFacingError } from '../../utils/userFacingError';
  import { clientDeviceName, saveClientDeviceName } from '../../stores/clientDeviceName.svelte';
  import { HOME_BACKEND, type BackendKey } from '../../transport/backendKey';
  import { networkFetch } from '../../transport/networkFetch';
  import { isNativeShell } from '../../native/platform';
  import {
    enrollBiometricStepUp,
    syncBiometricStepUpStatus,
  } from '../../native/biometricStepUp';
  import { detachAttachedBackend } from '../../transport/backendAttach';
  import {
    PairingRefusedError,
    acceptPairingEndpoint,
    hasPairedSession,
    probeActivation,
    redeemPairing,
    signInWithPasskey,
    type PairingPayload,
  } from '../../transport/deviceSession';

  interface Props {
    /** Null when the fragment could not be read; `parseError` then says why. */
    payload: PairingPayload | null;
    parseError?: string;
    backend?: BackendKey;
    /** Connects the transport under the newly paired session before optional post-pairing RPCs.
     *  Returns true when connected (or void for tests that assume connected). */
    connect?: () => Promise<boolean | void>;
    /** Called once the pairing is confirmed and the app should boot. */
    onDone: () => void;
  }

  let { payload, parseError, connect, onDone, backend = HOME_BACKEND }: Props = $props();

  // How often the waiting state asks whether the owner confirmed, and
  // for how long. The confirm window on the other side is ten minutes
  // (identity.PairingConfirmWindow); probing a beat past it just yields
  // the timeout message a little late.
  const PROBE_INTERVAL_MS = 3_000;
  const PROBE_DEADLINE_MS = 10 * 60_000;

  type Stage =
    | { at: 'intro' }
    | { at: 'redeeming' }
    | { at: 'waiting'; verificationNumber: string }
    | { at: 'passkey-offer'; saving: boolean; error: string }
    | { at: 'biometric-offer'; saving: boolean; error: string }
    | { at: 'ready' }
    // `retryable` is whether the same link can still work: a request that
    // never reached the computer can be sent again, a link that was spent,
    // expired, unreadable or never confirmed needs a new one.
    | { at: 'failed'; title: string; hint: string; retryable: boolean };

  // The props are set once by main.ts and never change; capturing their
  // initial value is the point.
  // svelte-ignore state_referenced_locally
  let stage = $state<Stage>(
    payload === null
      ? {
          at: 'failed',
          title: parseError || 'This pairing link could not be read.',
          hint: 'Ask for a new pairing link from the app on your computer.',
          retryable: false,
        }
      : { at: 'intro' },
  );
  // The shell's way out of a link that cannot work: back to the scan
  // screen. A slot this attempt opened is closed first so the next boot
  // does not attach a computer that never confirmed; a computer already
  // paired before this screen keeps its credential, which the failure
  // never touched. A browser has no scan screen to go back to.
  const startOverOffered = isNativeShell();
  // svelte-ignore state_referenced_locally
  const pairedBefore = hasPairedSession(backend);
  let label = $state(clientDeviceName());
  let probeTimer: ReturnType<typeof setTimeout> | null = null;
  let doneTimer: ReturnType<typeof setTimeout> | null = null;
  let destroyed = false;

  function endpointHost(endpoint: string): string {
    try {
      return new URL(endpoint).host;
    } catch {
      return '';
    }
  }

  const backendName = $derived(
    payload === null ? '' : payload.backendName || endpointHost(payload.endpoint),
  );

  async function pair(): Promise<void> {
    if (stage.at !== 'intro' || payload === null) return;
    // A browser checks the payload against the origin it is on; a shell
    // page, which can never be its backend's origin, ADOPTS what the
    // payload names. One call, because it is one decision about where
    // this redemption is going (transport/deviceSession.ts).
    if (!acceptPairingEndpoint(payload, location.origin, backend)) {
      stage = {
        at: 'failed',
        title: 'This link belongs to a different address.',
        hint: 'Open the pairing link exactly as it was shared, without editing it.',
        retryable: false,
      };
      return;
    }
    stage = { at: 'redeeming' };
    try {
      saveClientDeviceName(label);
      const outcome = await redeemPairing(payload, clientDeviceName(), networkFetch, backend);
      if (destroyed) return;
      stage = { at: 'waiting', verificationNumber: outcome.verificationNumber };
      scheduleProbe(Date.now() + PROBE_DEADLINE_MS);
    } catch (err) {
      if (destroyed) return;
      if (err instanceof PairingRefusedError) {
        const { shown } = err;
        stage = { at: 'failed', title: shown.title, hint: shown.hint, retryable: shown.retryable };
      } else {
        // Nothing was spent: the request never got an answer.
        stage = {
          at: 'failed',
          title: 'Pairing did not go through.',
          hint: userFacingError(err) || 'Check that this device is on the same network, then try again.',
          retryable: true,
        };
      }
    }
  }

  // The other way in, when this backend has a passkey to offer: no link
  // to open, no number to compare, no waiting. A valid assertion is a
  // signature by a key the owner registered from a surface that already
  // held admin, so the session it mints is live on arrival and the screen
  // goes straight to `ready` — the same hand-off pairing takes, so the
  // redial main.ts awaits is not forked.
  const passkeyOffered = $derived(passkeysUsable());
  $effect(() => {
    if (!passkeyOfferAnswered() && !isNativeShell() && !hasHomeEndpoint() && passkeysSupported()) {
      void probePasskeyOffer();
    }
  });
  // Which way in succeeded, for the one word the ready state shows. The
  // two outcomes are genuinely different — one enrolled a device the owner
  // confirmed, the other signed in as the owner — and calling both
  // "Paired" would describe the second one wrongly.
  let signedInWithPasskey = $state(false);
  let passkeySaved = $state(false);
  let biometricSaved = $state(false);

  function finishReady(): void {
    stage = { at: 'ready' };
    // A short beat so the confirmation lands visually before the
    // screen is replaced by the app booting.
    doneTimer = setTimeout(onDone, 700);
  }

  async function signIn(): Promise<void> {
    if (stage.at !== 'intro') return;
    stage = { at: 'redeeming' };
    try {
      saveClientDeviceName(label);
      await signInWithPasskey(clientDeviceName());
      if (destroyed) return;
      signedInWithPasskey = true;
      finishReady();
    } catch (err) {
      if (destroyed) return;
      if (err instanceof PasskeyAbandonedError) {
        // Nothing went wrong. Back to where they were, with no message.
        stage = { at: 'intro' };
        return;
      }
      if (err instanceof PairingRefusedError) {
        const { shown } = err;
        stage = { at: 'failed', title: shown.title, hint: shown.hint, retryable: shown.retryable };
        return;
      }
      stage = {
        at: 'failed',
        title: 'Signing in did not go through.',
        hint: userFacingError(err) || 'Check that this device is on the same network, then try again.',
        retryable: true,
      };
    }
  }

  async function enrollPasskey(): Promise<void> {
    if (stage.at !== 'passkey-offer' || stage.saving) return;
    stage = { at: 'passkey-offer', saving: true, error: '' };
    try {
      const challenge = await BeginPairedPasskeyRegistration(clientDeviceName());
      const response = await answerChallenge(
        { ceremonyId: challenge.ceremonyId, options: challenge.options },
        'create',
      );
      await FinishPasskeyRegistration(challenge.ceremonyId, JSON.parse(response) as unknown);
      if (destroyed) return;
      passkeySaved = true;
      finishReady();
    } catch (err) {
      if (destroyed) return;
      if (err instanceof PasskeyAbandonedError) {
        stage = { at: 'passkey-offer', saving: false, error: '' };
        return;
      }
      if (err instanceof DOMException && err.name === 'InvalidStateError') {
        // The authenticator already holds a passkey for this account on this host.
        finishReady();
        return;
      }
      stage = {
        at: 'passkey-offer',
        saving: false,
        error: userFacingError(err) || 'Could not save a passkey.',
      };
    }
  }

  function skipPasskey(): void {
    if (stage.at !== 'passkey-offer' || stage.saving) return;
    finishReady();
  }

  async function enrollBiometric(): Promise<void> {
    if (stage.at !== 'biometric-offer' || stage.saving) return;
    stage = { at: 'biometric-offer', saving: true, error: '' };
    try {
      await enrollBiometricStepUp(backend);
      if (destroyed) return;
      biometricSaved = true;
      finishReady();
    } catch (err) {
      if (destroyed) return;
      if (err instanceof PasskeyAbandonedError) {
        stage = { at: 'biometric-offer', saving: false, error: '' };
        return;
      }
      stage = {
        at: 'biometric-offer',
        saving: false,
        error: userFacingError(err) || 'Could not enable biometric confirmation.',
      };
    }
  }

  function skipBiometric(): void {
    if (stage.at !== 'biometric-offer' || stage.saving) return;
    finishReady();
  }

  // Maximum time to wait on the optional post-pairing enrollment offer RPC
  // before entering the app anyway.
  const OFFER_LOOKUP_TIMEOUT_MS = 3_000;

  async function lookupPasskeyOffer(): Promise<boolean> {
    let timer: ReturnType<typeof setTimeout> | null = null;
    try {
      const connected = connect ? await connect() : true;
      if (destroyed || connected === false || !passkeysUsable()) return false;
      const result = await Promise.race<boolean>([
        PasskeyEnrollmentOffered().catch(() => false),
        new Promise<boolean>((resolve) => {
          timer = setTimeout(() => resolve(false), OFFER_LOOKUP_TIMEOUT_MS);
        }),
      ]);
      return !destroyed && result === true;
    } catch {
      return false;
    } finally {
      if (timer !== null) clearTimeout(timer);
    }
  }

  async function lookupBiometricOffer(): Promise<boolean> {
    let timer: ReturnType<typeof setTimeout> | null = null;
    try {
      const connected = connect ? await connect() : true;
      if (destroyed || connected === false) return false;
      const result = await Promise.race<boolean>([
        syncBiometricStepUpStatus(backend)
          .then(
            (snap) =>
              snap.hardwareAvailable &&
              snap.canEnroll &&
              (!snap.enrolledOnBackend || snap.invalidated),
          )
          .catch(() => false),
        new Promise<boolean>((resolve) => {
          timer = setTimeout(() => resolve(false), OFFER_LOOKUP_TIMEOUT_MS);
        }),
      ]);
      return !destroyed && result === true;
    } catch {
      return false;
    } finally {
      if (timer !== null) clearTimeout(timer);
    }
  }

  function scheduleProbe(deadline: number): void {
    probeTimer = setTimeout(async () => {
      probeTimer = null;
      const admitted = await probeActivation(networkFetch, backend);
      if (destroyed) return;
      if (admitted) {
        if (isNativeShell()) {
          const offered = await lookupBiometricOffer();
          if (destroyed) return;
          if (offered) {
            stage = { at: 'biometric-offer', saving: false, error: '' };
            return;
          }
        } else if (!hasHomeEndpoint() && passkeysSupported()) {
          const offered = await lookupPasskeyOffer();
          if (destroyed) return;
          if (offered) {
            stage = { at: 'passkey-offer', saving: false, error: '' };
            return;
          }
        }
        finishReady();
        return;
      }
      if (stage.at !== 'waiting') return;
      if (Date.now() >= deadline) {
        stage = {
          at: 'failed',
          title: 'This pairing was not confirmed in time.',
          hint: 'Ask for a new pairing link from the app on your computer.',
          retryable: false,
        };
        return;
      }
      scheduleProbe(deadline);
    }, PROBE_INTERVAL_MS);
  }

  // Back to the intro with the same payload: the link is still good, and
  // the name field keeps what was typed.
  function tryAgain(): void {
    if (stage.at === 'failed' && stage.retryable) stage = { at: 'intro' };
  }

  function startOver(): void {
    if (!pairedBefore) detachAttachedBackend(backend);
    history.replaceState(null, '', location.pathname + location.search);
    location.reload();
  }

  onDestroy(() => {
    destroyed = true;
    if (probeTimer !== null) clearTimeout(probeTimer);
    if (doneTimer !== null) clearTimeout(doneTimer);
  });
</script>

<div class="flex min-h-screen items-center justify-center bg-surface-0 p-6">
  <div class="flex w-full max-w-88 flex-col items-center gap-6 text-center">
    <div class="flex flex-col items-center gap-2">
      <MicroLabel as="p" class="text-fg-hint">Agent Overflow</MicroLabel>
      <h1 class="text-lg font-semibold text-text-primary">
        {#if stage.at === 'ready'}
          {biometricSaved
            ? 'Biometric confirmation enabled'
            : passkeySaved
              ? 'Passkey saved'
              : signedInWithPasskey
                ? 'Signed in'
                : 'Paired'}
        {:else if stage.at === 'biometric-offer'}
          Enable biometric confirmation?
        {:else if stage.at === 'passkey-offer'}
          Save a passkey?
        {:else if stage.at === 'failed'}
          {stage.title}
        {:else if stage.at === 'waiting'}
          Confirm on your computer
        {:else}
          Pair this device
        {/if}
      </h1>
      {#if stage.at === 'intro'}
        <p class="text-sm text-text-secondary">
          {#if payload?.purpose === 'own-device'}
            Join your devices through <span class="font-medium">{backendName}</span>.
            Your devices will connect to each other automatically, including computers already in the group.
          {:else}
            This device will get its own access to <span class="font-medium">{backendName}</span>,
            which you can review or revoke there at any time.
          {/if}
        </p>
      {/if}
    </div>

    {#if stage.at === 'intro'}
      <form
        class="flex w-full flex-col gap-3"
        onsubmit={(e) => {
          e.preventDefault();
          void pair();
        }}
      >
        <label class="flex flex-col gap-1.5 text-left">
          <span class="text-xs font-medium text-text-secondary">Device name</span>
          <!-- svelte-ignore a11y_autofocus -->
          <input
            class="rounded-md border border-border bg-surface-1 px-3 py-2 text-sm text-text-primary outline-none focus:border-accent"
            type="text"
            bind:value={label}
            maxlength={64}
            autofocus
          />
        </label>
        <Button type="submit" variant="primary" size="md">Pair</Button>
        {#if passkeyOffered}
          <!-- The other way in, for a person who already registered a
               passkey: no number to compare, because the assertion is the
               confirmation. Offered beside pairing rather than instead of
               it — a first device has no passkey yet, and that is the case
               a link exists for. -->
          <Button variant="ghost" size="md" onclick={() => void signIn()}>
            Sign in with a passkey
          </Button>
        {/if}
      </form>
    {:else if stage.at === 'redeeming'}
      <SteppedSpinner size={16} />
    {:else if stage.at === 'waiting'}
      <div class="flex flex-col items-center gap-4">
        <p
          class="text-4xl font-semibold tracking-[0.25em] text-text-primary tabular-nums"
          aria-label="Verification number"
        >
          {stage.verificationNumber}
        </p>
        <p class="max-w-72 text-sm text-text-secondary">
          Make sure this number matches the one shown on your computer, then allow the
          pairing there.
        </p>
        <div class="flex items-center gap-2 text-xs text-fg-muted">
          <SteppedSpinner size={11} />
          <span>Waiting for confirmation</span>
        </div>
      </div>
    {:else if stage.at === 'biometric-offer'}
      <div class="flex w-full flex-col items-center gap-4">
        <p class="max-w-72 text-sm text-text-secondary">
          Use biometrics on this device to approve protected changes on
          <span class="font-medium">{backendName}</span> without returning to your computer.
        </p>
        {#if stage.error}
          <p class="max-w-72 text-xs text-error" role="alert">{stage.error}</p>
        {/if}
        <div class="flex w-full flex-col gap-2">
          <Button
            variant="primary"
            size="md"
            disabled={stage.saving}
            onclick={() => void enrollBiometric()}
          >
            {stage.saving ? 'Enabling…' : 'Enable biometric confirmation'}
          </Button>
          <Button
            variant="ghost"
            size="md"
            disabled={stage.saving}
            onclick={skipBiometric}
          >
            Not now
          </Button>
        </div>
      </div>
    {:else if stage.at === 'passkey-offer'}
      <div class="flex w-full flex-col items-center gap-4">
        <p class="max-w-72 text-sm text-text-secondary">
          Sign in to <span class="font-medium">{backendName}</span> on this browser without
          pairing links, and approve protected changes from here.
        </p>
        {#if stage.error}
          <p class="max-w-72 text-xs text-error" role="alert">{stage.error}</p>
        {/if}
        <div class="flex w-full flex-col gap-2">
          <Button
            variant="primary"
            size="md"
            disabled={stage.saving}
            onclick={() => void enrollPasskey()}
          >
            {stage.saving ? 'Saving…' : 'Save a passkey'}
          </Button>
          <Button
            variant="ghost"
            size="md"
            disabled={stage.saving}
            onclick={skipPasskey}
          >
            Not now
          </Button>
        </div>
      </div>
    {:else if stage.at === 'ready'}
      <p class="text-sm text-text-secondary">Opening…</p>
    {:else if stage.at === 'failed'}
      <div class="flex w-full flex-col items-center gap-4">
        <p class="max-w-72 text-sm text-text-secondary">{stage.hint}</p>
        {#if stage.retryable}
          <Button variant="primary" size="md" onclick={tryAgain}>Try again</Button>
        {:else if startOverOffered}
          <Button variant="primary" size="md" onclick={startOver}>Start over</Button>
        {/if}
      </div>
    {/if}
  </div>
</div>
