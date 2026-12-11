<script lang="ts">
  import { clientDeviceName } from '../../stores/clientDeviceName.svelte';
  // Overlay banner pinned to the top of the app shell that surfaces the
  // connection and recovery state. A verified connection with completed
  // recovery reserves no space above the chat header. Compact layout uses
  // a row instead of an overlay so the Back control remains reachable.
  //
  // The reconnecting state can carry a scheduled-attempt timestamp
  // (`nextAttemptAt`) when the wsClient has queued a backoff timer; we
  // show a coarse "Reconnecting in Ns" countdown driven off a 1Hz
  // interval. While an attempt is in-flight (`nextAttemptAt === null`)
  // we drop the countdown and show "Reconnecting…" so the user knows
  // the client is actively trying.
  //
  // The Retry button is a manual escape hatch for the rare case where
  // the backoff loop has settled into a long delay and the user wants
  // to force an attempt sooner. It calls wsClient.triggerReconnect via
  // the store, which resets the backoff counter.
  //
  // Two states the automatic loop cannot resolve, and the wsClient stops
  // retrying on both, so this banner is the whole recovery story for
  // each and has to name the action that actually works — otherwise the
  // user watches "Reconnecting…" forever on a client that is no longer
  // even trying. 'unauthorized' is a refused credential, which is what a
  // remote/LAN client sees after the backend restarts (credentials are
  // minted per launch); 'pairing-required' is a networked page this
  // backend will not open a socket for until the device is paired. The
  // sentence for either comes from transport/connectionRefusal.ts, the
  // one module that phrases them. Retry stays because triggerReconnect
  // un-latches (one attempt, user-initiated); the countdown does not,
  // because no attempt is scheduled.

  // A passkey is the one recovery either terminal state has that does not
  // need somebody at the other computer, so this banner is where it is
  // offered — a browser that has never paired, or one whose session family
  // ended, both arrive here and both are exactly who a registered
  // credential is for (docs/specs/remote-access.md §4 "Passkeys"). It
  // re-attaches through the SAME redial pairing uses rather than a second
  // recovery path; nothing about the ladder changes.
  import { fade } from 'svelte/transition';
  import { HOME_BACKEND, type BackendKey } from '../../transport/backendKey';
  import { backendById, attachedBackendCount } from '../../transport/backends';
  import { isNativeShell } from '../../native/platform';
  import { openComputerConnectionDetails, openSettingsOverlay } from '../../stores/settingsOverlay.svelte';
  import { handleExternalURL } from '../../stores/externalLinks';
  import { computerConnectionDetailsAvailable } from '../../stores/computerConnectionDetails';
  import { attachedBackendEntry, backendDisplayName } from '../../stores/attachedBackends.svelte';
  let { backend }: { backend: BackendKey } = $props();
  import {
    connectionRefusalMessage,
    isTerminalConnectionStatus,
  } from '../../transport/connectionRefusal';
  import { PasskeyAbandonedError, passkeysUsable } from '../../transport/passkey';
  import { signInWithPasskey, unpairHome } from '../../transport/deviceSession';
  import { hasHomeEndpoint } from '../../transport/homeEndpoint';
  import { errString } from '../../utils/errors';
  import { startupMetaText, startupStatusText } from '../../transport/startupProgress';
  import { formatTimeWithDate, relativeTime } from '../../utils/format';
  import {
    backendUnreachableSettled,
    getProtocolMismatchFor,
    getTransportStatus,
    getTransportStatusFor,
    redialAfterSignIn,
    retryTransport,
  } from '../../stores/transportStatus.svelte';
  // The phone shell's update channel says at most two things, and this
  // strip is where they are said: it is already the place this client
  // states facts about its relationship with its backend, and "your desk
  // has a newer app than your phone" is one of those
  // (stores/bundleNotice.svelte.ts). Empty on every other client, which
  // is every client that cannot install a bundle.
  import { dismissBundleNotice, getBundleNotice, isBundleNoticeTooOld } from '../../stores/bundleNotice.svelte';
  // Beside "this app is too old", the APK a paired computer's release
  // published, when there is one: the remedy the sentence names, one tap
  // away (stores/apkUpdate.svelte.ts). The tap starts it and opens the
  // Updates page, where its progress and any confirmation show.
  import { apkOffer, apkUpdatePhase, installApkUpdate } from '../../stores/apkUpdate.svelte';
  // A backend whose boot went on past a failed phase, such as a sweep of
  // the previous instance's residue, says so in every hello. It outranks
  // the bundle notice: it is about the data this backend serves now.
  import { dismissBootFailureNotice, getBootFailureNotice } from '../../stores/bootFailureNotice.svelte';
  import type { ProtocolMismatchBanner } from '../../stores/protocolMismatchBanner';
  import { isBackendResyncing, onBackendRecovery } from '../../stores/transportRecovery';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { installTapHold } from '../../utils/tapHold';
  import { createLifetime } from '../../utils/lifetime';
  import { transportBannerReason } from './transportBannerReason';
  import { createSharedNowClock } from '../chat/useRunningElapsed.svelte';

  let snapshot = $derived(backend === HOME_BACKEND ? getTransportStatus() : getTransportStatusFor(backend));
  let computerName = $derived.by(() => {
    const entry = attachedBackendEntry(backend);
    return entry && attachedBackendCount() > 1 ? backendDisplayName(entry) : '';
  });

  // Boot-time flash suppression. The wsClient starts in `disconnected`
  // (see transport/wsClient.ts), so on every SPA mount the banner would
  // briefly render a red "Disconnected from the agent backend." card
  // for the few hundred ms between this component mounting and the
  // initial WebSocket handshake completing. That looks like an error,
  // not a normal boot. Track two state flags to gate visibility:
  //
  //   - hasEverConnected — flips true once the WS has connected at
  //     least once. Subsequent disconnects in the same session are
  //     real and worth showing immediately, with no grace.
  //   - bootGraceExpired — flips true 1 s after mount if we haven't
  //     connected yet. Catches the legitimate failure case where the
  //     initial handshake never lands and the user would otherwise
  //     stare at a UI with no feedback.
  let hasEverConnected = $state(false);
  let bootGraceExpired = $state(false);

  // A latch, from its own value: a derived of the status would clear it on
  // the next disconnect.
  $effect(() => {
    hasEverConnected = hasEverConnected || snapshot.status === 'connected';
  });

  $effect(() => {
    if (hasEverConnected) return;
    const life = createLifetime();
    life.timeout(() => {
      bootGraceExpired = true;
    }, 1000);
    return life.dispose;
  });

  let bundleNotice = $derived(getBundleNotice());
  let bootFailure = $derived(getBootFailureNotice(backend));
  let rawProtocolMismatch = $derived(getProtocolMismatchFor(backend));
  let bannerResolver = $state.raw<((b: BackendKey) => ProtocolMismatchBanner | null) | null>(null);
  $effect(() => {
    if (rawProtocolMismatch === null || bannerResolver !== null) return;
    let cancelled = false;
    void import('../../stores/protocolMismatchBanner').then((mod) => {
      if (!cancelled) bannerResolver = mod.getProtocolMismatchBannerFor;
    });
    return () => { cancelled = true; };
  });
  let protocolMismatch = $derived.by((): ProtocolMismatchBanner | null => {
    if (rawProtocolMismatch === null) return null;
    if (bannerResolver !== null) return bannerResolver(backend);
    return {
      kind: rawProtocolMismatch.compatibility === 'peer-outdated' ? 'peer-outdated' : 'self-outdated',
      message: rawProtocolMismatch.compatibility === 'peer-outdated'
        ? 'This computer runs an older incompatible version of Agent Overflow.'
        : 'This computer runs a newer incompatible version of Agent Overflow.',
      unsavedDrafts: false,
      action: null,
    };
  });
  let connectedNotice = $derived(bootFailure || bundleNotice);
  // Only a connection that replaced one this page used has anything to
  // resync. A first connection's recovery is its boot, which the startup
  // screen and the sidebar's catalog rows already show. On compact the
  // strip is a row above the list, so its leaving moves a row under a tap.
  let resyncing = $state(false);
  $effect(() => {
    const target = backend;
    resyncing = isBackendResyncing(target);
    return onBackendRecovery((id) => {
      if (id === target) resyncing = isBackendResyncing(target);
    });
  });
  // Whether the strip shows, and why, is `transportBannerReason`'s rule
  // alone: a paired computer's connection problems wait for the settle
  // time that dims its thread rows, this computer's do not. A connection
  // problem outranks a connected notice (a failed boot phase or a bundle
  // notice): it is happening now. The notice keeps the strip up on its own
  // once the transport is healthy again.
  let starting = $derived(snapshot.status === 'starting');
  let reason = $derived(transportBannerReason({
    paired: backend !== HOME_BACKEND,
    status: snapshot.status,
    protocolMismatch: protocolMismatch !== null,
    checking: snapshot.checkingConnection === true,
    resyncing,
    unreachableSettled: backendUnreachableSettled(backend),
    hasEverConnected,
    bootGraceExpired,
    notice: connectedNotice !== '',
  }));
  let visible = $derived(reason !== null);
  let checking = $derived(reason === 'checking');
  let syncing = $derived(reason === 'syncing');
  let showingMismatch = $derived(reason === 'protocol-mismatch' && protocolMismatch !== null);
  let showingBootFailure = $derived(reason === 'notice' && bootFailure !== '');
  // Every action button on the strip, spelled once.
  const STRIP_BUTTON =
    'text-xs px-2 py-0.5 compact:px-3 compact:py-2 rounded border border-current/30 hover:bg-fg/10 cursor-pointer shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50';
  let apkUpdateOffered = $derived(
    reason === 'notice' && !showingBootFailure && isBundleNoticeTooOld() && apkOffer() !== null
      && (apkUpdatePhase() === 'idle' || apkUpdatePhase() === 'error'),
  );

  function handleUpdateApp(): void {
    installApkUpdate();
    openSettingsOverlay('updates');
  }

  function handleMismatchAction(): void {
    const action = protocolMismatch?.action;
    if (!action) return;
    switch (action.kind) {
      case 'reload':
        location.reload();
        return;
      case 'update-peer':
        openSettingsOverlay('updates', backend);
        return;
      case 'open-browser':
        void handleExternalURL(action.url);
        return;
      case 'update-app':
        handleUpdateApp();
        return;
      case 'check-local-update':
        openSettingsOverlay('updates');
        return;
    }
  }

  // A page that mounted while the transport was TERMINAL loaded nothing.
  // Every store's first fetch was refused by the latched client, and only
  // entity-keyed stores re-acquire when a connection arrives
  // (stores/entityStore.svelte.ts) — the sidebar's projects and threads,
  // settings, keybindings, the pane layout and the persisted app storage
  // each load once on mount and never again. So leaving a terminal state
  // from this banner attached the socket and left an EMPTY app (found by
  // e2e/tests/harness-passkey-lifecycle.spec.ts).
  //
  // Booting again is what the pairing-link path gets by construction:
  // main.ts mounts App only AFTER the redial, so its fan-out runs once,
  // attached. This is that same thing for a page that was already
  // mounted, and it covers every way out of a terminal state rather than
  // the sign-in button alone.
  //
  // The guard is what makes it cost nothing: it fires only on the FIRST
  // connection of a page that has been terminal, where there is no loaded
  // state and nothing anybody typed to discard. A session that dies
  // mid-use and is signed back in keeps its page. Plain `let`, not
  // `$state`: these are the effect's own memory and nothing renders from
  // them, so making them reactive would only add a dependency that can
  // re-run it.
  let sawTerminal = false;
  let connectedOnce = false;

  $effect(() => {
    const status = snapshot.status;
    if (isTerminalConnectionStatus(status)) {
      sawTerminal = true;
      return;
    }
    if (status !== 'connected') return;
    const first = !connectedOnce;
    connectedOnce = true;
    if (first && sawTerminal && backend === HOME_BACKEND && !isNativeShell() && attachedBackendCount() === 1) location.reload();
  });

  // A paired computer's strip says one still sentence while it is down
  // (`pairedOffline`), so only this page's own computer needs the 1Hz tick.
  const clock = createSharedNowClock(() => visible && backend === HOME_BACKEND);

  let countdown = $derived.by(() => {
    if (snapshot.status !== 'reconnecting') return null;
    if (snapshot.nextAttemptAt === null) return null;
    const remainingMs = snapshot.nextAttemptAt - clock.now;
    if (remainingMs <= 0) return null;
    return Math.ceil(remainingMs / 1000);
  });

  let bannerClasses = $derived.by(() => {
    if (showingMismatch) {
      return 'bg-warning/15 border-warning/30 text-warning';
    }
    if (showingBootFailure) {
      return 'bg-error/15 border-error/30 text-error';
    }
    if (snapshot.status === 'connected' || starting) {
      return 'bg-fg/10 border-fg/20 text-fg-muted';
    }
    if (snapshot.status === 'reconnecting') {
      return 'bg-warning/15 border-warning/30 text-warning';
    }
    return 'bg-error/15 border-error/30 text-error';
  });

  // A ladder that has been reconnecting for minutes goes dormant: one probe
  // every five minutes and nothing else on the network (transport/wsClient.ts).
  // The countdown is the wrong sentence there — a number ticking down from 300
  // reads as "nearly back" every five minutes forever — so the banner states
  // the fact instead, and says when the connection was last alive, which is the
  // one thing that tells a person whether this started just now or overnight.
  //
  // `lastConnectedAt` is this device's own clock reading, so `relativeTime` is
  // called with no backend id: correcting it by a backend's skew would be
  // measuring one clock against another's offset. The 1Hz tick is read so the
  // sentence ages with the banner rather than freezing at whatever it said when
  // dormancy began.
  //
  // Null when this client has NEVER connected — a page that opened against a
  // backend that was already gone. The dormant sentence still applies (the
  // cadence is the same fact), it simply drops the clause it has no answer
  // for. It does NOT fall back to the countdown: the ladder really is at one
  // probe per five minutes, and a number ticking down would misdescribe it.
  let lastSeen = $derived.by(() => {
    if (snapshot.status !== 'reconnecting') return null;
    if (!snapshot.dormant) return null;
    const at = snapshot.lastConnectedAt ?? null;
    if (at === null) return null;
    void clock.now;
    return relativeTime(at);
  });

  let dormant = $derived(snapshot.status === 'reconnecting' && snapshot.dormant === true);

  // A paired computer that is down is a fact about that computer, not a
  // countdown: its ladder keeps dialing for as long as it is off, and a
  // number counting down to each attempt, repeated by the alert region,
  // is noise the person can do nothing about. The strip names when it was
  // last reached as a clock time, which stays true without ticking.
  let pairedOffline = $derived.by(() => {
    if (backend === HOME_BACKEND || snapshot.status !== 'reconnecting') return null;
    const at = snapshot.lastConnectedAt ?? null;
    return at === null ? 'Offline.' : `Offline since ${formatTimeWithDate(at)}.`;
  });

  let message = $derived.by(() => {
    if (showingMismatch && protocolMismatch) return protocolMismatch.message;
    if (checking) return 'Checking connection…';
    if (syncing) return 'Syncing…';
    if (snapshot.status === 'connected') return connectedNotice;
    if (snapshot.status === 'starting') {
      const startup = snapshot.startup;
      if (!startup) return 'Starting…';
      const meta = startupMetaText(startup);
      return meta ? `${startupStatusText(startup)} (${meta})` : startupStatusText(startup);
    }
    if (pairedOffline !== null) return pairedOffline;
    if (snapshot.status === 'reconnecting') {
      if (dormant) {
        return lastSeen === null
          ? 'Offline. Checking every 5 minutes.'
          : `Offline. Last seen ${lastSeen}. Checking every 5 minutes.`;
      }
      if (countdown !== null) {
        return `Reconnecting in ${countdown}s…`;
      }
      return 'Reconnecting…';
    }
    if (isTerminalConnectionStatus(snapshot.status)) {
      return connectionRefusalMessage(snapshot.status);
    }
    return 'Disconnected from the agent backend.';
  });

  function handleRetry(): void {
    if (backend === HOME_BACKEND) retryTransport();
    else backendById(backend)?.client.triggerReconnect();
  }

  // Offered only where it can work: a terminal state (the ladder has
  // stopped, so there is something to recover FROM), a backend with a
  // domain, and a page that can hold a credential. A page whose origin is
  // not its backend's (the phone shell) is excluded: a passkey is bound
  // to the backend's domain, and the browser refuses the ceremony from
  // any other origin, so the button could only fail.
  // The persistent, healthy-transport things this strip says. Unlike
  // every connection state they never resolve on their own: the
  // resolution is a restart. So they are the messages that get a dismiss.
  // Without it, on a phone the strip sat over the compact thread header
  // for the rest of the session, eating its taps (found on the first
  // real-phone run, 2026-09-04). Dismissing a boot failure leaves any
  // bundle notice it outranked.
  let dismissable = $derived(reason === 'notice');

  function handleDismiss(): void {
    if (bootFailure !== '') dismissBootFailureNotice(backend);
    else dismissBundleNotice();
  }

  let terminal = $derived(isTerminalConnectionStatus(snapshot.status));
  let signInOffered = $derived(terminal && backend === HOME_BACKEND && !isNativeShell() && !hasHomeEndpoint() && passkeysUsable());
  // The shell's recovery instead. A browser is one navigation away from a
  // new pairing link; a fixed-origin page has nothing to navigate to, so
  // it forgets home and boots into "scan a code" again.
  let pairAgainOffered = $derived(terminal && (isNativeShell() || hasHomeEndpoint()));
  // An offline computer this page holds the pairing for: its addresses and
  // their checks are one click away, in Settings on that computer's card.
  let detailsOffered = $derived(
    !terminal && !starting && snapshot.status !== 'connected' && computerConnectionDetailsAvailable(backend),
  );
  let signingIn = $state(false);
  let signInError = $state('');

  function handlePairAgain(): void {
    if (isNativeShell()) {
      openSettingsOverlay('systems', backend);
      return;
    }
    unpairHome();
    location.reload();
  }

  // Compact holds the banner in the layout, so a fade-out would keep its
  // row for the length of the fade after the state it showed has ended. The
  // content under it is live by then: a sync ends as the sidebar's rows
  // arrive, and the late collapse moved a row out from under a tap already
  // pressed on it. Compact shows and drops the row at once; the desktop
  // overlay moves nothing and keeps its fade.
  function bannerFade(node: Element) {
    return isCompactLayout() ? {} : fade(node, { duration: 150 });
  }

  // The state can also end during a tap: between the press and the click,
  // which the engine hit-tests against the layout as it is by then. A press
  // on what the row's collapse would move (the compact list, the compact
  // thread header: `data-transport-tap-hold`) keeps the row at its height
  // until the tap completes or cannot (utils/tapHold.ts).
  let bannerRow: HTMLElement | null = $state(null);
  let heldHeight = $state(0);
  $effect(() => {
    if (!isCompactLayout()) return;
    const stop = installTapHold(
      (target) => bannerRow !== null && target.closest('[data-transport-tap-hold]') !== null,
      (held) => {
        heldHeight = held && bannerRow ? bannerRow.offsetHeight : 0;
      },
    );
    return () => {
      stop();
      heldHeight = 0;
    };
  });

  async function handleSignIn(): Promise<void> {
    if (signingIn) return;
    signingIn = true;
    signInError = '';
    try {
      await signInWithPasskey(clientDeviceName());
      // Awaited, for the reason main.ts awaits it after pairing: the app
      // is already mounted here, and its stores re-acquire on the
      // reconnect this settles.
      await redialAfterSignIn();
    } catch (err) {
      // A dismissed prompt is not a failure; the banner simply stays.
      if (!(err instanceof PasskeyAbandonedError)) signInError = errString(err);
    } finally {
      signingIn = false;
    }
  }
</script>

<!-- Desktop overlays avoid resizing panes during reconnect. Compact must
     keep its only Back control reachable, so the banner occupies a row
     while visible; the timeline's normal viewport-resize handling owns that
     height change. Neither layout reserves space while connected. -->
{#if visible}
  <!-- An opaque ground keeps the tint readable over desktop pane content. -->
  <div
    bind:this={bannerRow}
    transition:bannerFade
    class="absolute inset-x-0 top-0 z-30 bg-surface-1 compact:static compact:shrink-0"
  >
  <div
    role="alert"
    aria-live="polite"
    data-testid={showingMismatch ? 'protocol-mismatch-banner' : 'transport-status-banner'}
    data-status={showingMismatch ? 'protocol-mismatch' : snapshot.status}
    class="border-b {bannerClasses} px-4 py-1.5 flex items-center gap-2 text-xs compact:flex-wrap"
  >
    <!-- Wraps as far as it needs to: on a phone there is no hover to
         reveal a title tooltip, so a clamped sentence is simply
         unreadable (the two-line clamp still cut the bundle notice on a
         real phone, 2026-09-04). A backend's hostname can be one
         unbreakable token, hence the wrap anywhere. -->
    <p class="flex-1 min-w-0 [overflow-wrap:anywhere] compact:basis-auto">{computerName && !showingMismatch && (snapshot.status !== 'connected' || checking || syncing || showingBootFailure) ? `${computerName}: ` : ''}{signInError || message}</p>
    {#if showingMismatch && protocolMismatch?.action}
      <button
        type="button"
        onclick={handleMismatchAction}
        data-testid="protocol-mismatch-action"
        data-action={protocolMismatch.action.kind}
        class={STRIP_BUTTON}
      >
        {protocolMismatch.action.label}
      </button>
    {/if}
    {#if signInOffered}
      <button
        type="button"
        onclick={() => void handleSignIn()}
        disabled={signingIn}
        data-testid="transport-status-passkey"
        class="{STRIP_BUTTON} disabled:cursor-default disabled:opacity-60"
      >
        Sign in with a passkey
      </button>
    {/if}
    {#if detailsOffered}
      <button
        type="button"
        onclick={() => openComputerConnectionDetails(backend)}
        data-testid="transport-status-connection-details"
        class={STRIP_BUTTON}
      >
        Connection details
      </button>
    {/if}
    {#if pairAgainOffered}
      <button
        type="button"
        onclick={handlePairAgain}
        data-testid="transport-status-pair-again"
        class={STRIP_BUTTON}
      >
        Pair again
      </button>
    {/if}
    <!-- No Retry while starting: the client already asks every half second. -->
    {#if (snapshot.status !== 'connected' || checking) && !starting}
      <button
        type="button"
        onclick={handleRetry}
        data-testid="transport-status-retry"
        class={STRIP_BUTTON}
      >
        Retry
      </button>
    {/if}
    {#if apkUpdateOffered}
      <button
        type="button"
        onclick={handleUpdateApp}
        data-testid="transport-status-update-app"
        class={STRIP_BUTTON}
      >
        Update app
      </button>
    {/if}
    {#if dismissable}
      <button
        type="button"
        onclick={handleDismiss}
        aria-label="Dismiss"
        data-testid="transport-status-dismiss"
        class="text-xs px-1.5 py-0.5 rounded border border-current/30 hover:bg-fg/10 cursor-pointer shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
      >
        ✕
      </button>
    {/if}
  </div>
  </div>
{:else if heldHeight}
  <div aria-hidden="true" data-testid="transport-status-held-row" class="shrink-0 bg-surface-1" style:height="{heldHeight}px"></div>
{/if}
