<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import { onPairedDeviceNamesChanged } from '../../stores/deviceNames';
  import { settingsComputer } from './settingsComputer';
  const { backend, call, scopeGrant } = settingsComputer();

  // Settings → Devices → Access & network: "Devices with access", which
  // devices hold a credential on this backend, the pairing flow that adds
  // one (PairDeviceModal), and the revocations that take one away, plus
  // restore and forget, the two ways out of a revoked row. Then
  // "Security": biometric confirmation, the browser lock, passkeys and
  // recent activity. Wire: the `access:admin` surface
  // (internal/app/app_access.go, and app_passkey.go for passkeys).
  //
  // The local page channel (the backend's own window, whatever relays it)
  // is not listed: the backend refuses to revoke it, and it is not a
  // device someone else holds.
  import Smartphone from '@lucide/svelte/icons/smartphone';
  import Laptop from '@lucide/svelte/icons/laptop';
  import Monitor from '@lucide/svelte/icons/monitor';
  import SquareTerminal from '@lucide/svelte/icons/square-terminal';
  import Server from '@lucide/svelte/icons/server';
  import Button from '../primitives/Button.svelte';
  import {
    GetAccessOverview,
    GetNetworkSettings,
    ListOwnDevices,
    ConfirmDevicePairing,
    CancelDevicePairing,
    RevokeAccessDevice,
    RevokeAccessSession,
    RestoreAccessDevice,
    ForgetAccessDevice,
    type AccessOverview,
    type AccessDevice,
    type AccessSession,
    type DeviceRevocationResult,
    type PendingPairing,
  } from '../../stores/bindings';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { createLifetime } from '../../utils/lifetime';
  import { relativeTime } from '../../utils/format';
  import { isViewOnlyGrantSet } from '../../transport/scopes';
  import { backendReachable } from '../../stores/attachedBackends.svelte';
  import { getTransportHello, getTransportHelloFor } from '../../stores/transportStatus.svelte';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import PairDeviceModal from './PairDeviceModal.svelte';
  import AddDeviceSheet from './AddDeviceSheet.svelte';
  import { computersManagedHere, requestAddDeviceFlow } from '../../stores/addDevice.svelte';
  import PasskeysBlock from './PasskeysBlock.svelte';
  import BiometricConfirmationRow from './BiometricConfirmationRow.svelte';
  import BrowserLockSection from './BrowserLockSection.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import { DISCLOSURE_SUMMARY_CLASS } from './styles';
  import type { NetworkActions } from './NetworkSection.svelte';

  let { computerName = 'this computer', network, pairOnOpen = null }: {
    /** How the page names the computer these devices use. */
    computerName?: string;
    /** The page's network owner, for turning a network on from pairing. */
    network?: NetworkActions;
    /** The device Computers' Add device chose, paired as this section opens. */
    pairOnOpen?: 'phone' | 'computer' | null;
  } = $props();
  import { pairingAlreadyAllowed } from '../../stores/pairingTurns';

  // The other axis, and the one a paired device lands on. Every RPC on
  // this screen carries `//ao:scope access:admin`, which full access holds and
  // view-only does not — so a view-only device's mount fired
  // `GetAccessOverview` and got `Failed to load devices` back, a passive
  // load discovering a refusal it could have asked about (stores/AGENTS.md
  // § A PASSIVE load asks before it fires; found by the harness,
  // 2026-08-31). Asked for the CAPABILITY rather than for view-onlyness:
  // a session can lack `access:admin` without being view-only, and the
  // gate has to be right for that one too.
  let grant = $derived(scopeGrant('access:admin'));
  let ungranted = $derived(grant !== 'granted');
  let unavailable = $derived(ungranted);

  const CLASS_ICONS = {
    phone: Smartphone,
    browser: Laptop,
    desktop: Monitor,
    cli: SquareTerminal,
    'backend-peer': Server,
  } as const;

  let overview = $state<AccessOverview | null>(null);
  let remoteReachable = $state(true);
  let pairOpen = $state(false);
  let sheetOpen = $state(false);
  // The device kind the sheet chose; the modal offers only it.
  let pairKind = $state<'phone' | 'computer'>('phone');
  // SSH and an address connect this window, on Computers.
  let managedHere = $derived(computersManagedHere());
  let passkeysRefresh = $state(0);
  // A passkey whose counter stopped moving opens the passkeys disclosure:
  // a security warning is never folded away. It only opens it: a warning
  // that clears leaves the fold as the person left it.
  let passkeyWarning = $state(false);
  // Two-step revoke: first click arms, second click within the window
  // commits. One armed control at a time; the id names device:<id> or
  // session:<id> so the two kinds cannot arm each other.
  let armedRevoke = $state<string | null>(null);
  let acting = $state(false);
  const armLife = createLifetime();
  onDestroy(armLife.dispose);
  let disarm: (() => void) | undefined;

  let devices = $derived((overview?.devices ?? []).filter((d) => !d.revokedAtMs && d.channel !== 'local'));
  let revokedDevices = $derived((overview?.devices ?? []).filter((d) => !!d.revokedAtMs));
  // A revoked device whose credential outlived the revocation stays in the
  // main list, in red; only the cleanly revoked fold away.
  let standingRevoked = $derived(revokedDevices.filter((d) => survivors(d).length > 0));
  let cleanRevoked = $derived(revokedDevices.filter((d) => survivors(d).length === 0));
  let pending = $derived(overview?.pendingPairings ?? []);
  let audit = $derived(overview?.audit ?? []);

  // A failure is reported to the person who asked for the load; the
  // background poll below asks quietly. One request at a time, and a
  // superseded answer never lands over a later one.
  let loading = false;
  let loadGeneration = 0;

  function load(): Promise<void> {
    return refresh(true);
  }

  async function refresh(report: boolean): Promise<void> {
    if (unavailable) return;
    const request = ++loadGeneration;
    loading = true;
    try {
      const next = await call(() => GetAccessOverview());
      if (request === loadGeneration) overview = next;
    } catch (err) {
      if (report) addErrorToast(`Failed to load devices: ${errString(err)}`, err);
    } finally {
      if (request === loadGeneration) loading = false;
    }
    await loadReachability();
  }

  async function loadReachability(): Promise<void> {
    try {
      const network = await call(() => GetNetworkSettings());
      remoteReachable = network.bindAll || (network.tailnet?.running && !!network.tailnet.dnsName);
    } catch {
      // Unknown reachability must not instruct the owner to change a
      // working network configuration. Minting reports its own failures.
      remoteReachable = true;
    }
  }

  // Whether this surface may mint a "My device" pairing. The backend
  // allows personal enrollment only from its own window or an active
  // member, so a passkey-signed browser or an ordinary full-access device
  // is offered ordinary pairing instead of an option that always fails.
  // Read here, ahead of the modal, so it opens with the answer; unknown
  // (an old backend, a failed read) keeps the modal's default offer.
  let canEnrollOwnDevice = $state<boolean | null>(null);
  const ownDevicesCapable = $derived(
    (backend === HOME_BACKEND ? getTransportHello() : getTransportHelloFor(backend))?.capabilities.includes('own-devices.v1') ?? false,
  );
  async function loadOwnEnrollment(): Promise<void> {
    try {
      canEnrollOwnDevice = (await call(() => ListOwnDevices())).canEnroll ?? null;
    } catch {
      canEnrollOwnDevice = null;
    }
  }

  function openPairing(kind: 'phone' | 'computer'): void {
    // Tailnet may have joined since this section mounted beside Network.
    // Open immediately and withhold a stale warning while refreshing.
    pairKind = kind;
    remoteReachable = true;
    pairOpen = true;
    void loadReachability();
    if (ownDevicesCapable) void loadOwnEnrollment();
  }

  function armOrRun(id: string, run: () => Promise<void>): void {
    if (acting) return;
    if (armedRevoke !== id) {
      armedRevoke = id;
      disarm?.();
      disarm = armLife.timeout(() => {
        armedRevoke = null;
      }, 4_000);
      return;
    }
    disarm?.();
    armedRevoke = null;
    void run();
  }

  async function act(label: string, run: () => Promise<void>): Promise<void> {
    acting = true;
    try {
      await run();
    } catch (err) {
      addErrorToast(`${label}: ${errString(err)}`, err);
    } finally {
      acting = false;
      await load();
    }
  }

  // What a revoke actually did, in the words the backend answered with.
  // "Revoked" and "already revoked, nothing was live" are different
  // outcomes and the second one used to look identical to the first —
  // which is how a device that kept access went unnoticed
  // (docs/specs/remote-access.md §2).
  function revokedSummary(result: DeviceRevocationResult, label: string): string {
    const ended: string[] = [];
    if (result.sessionsEnded > 0) {
      ended.push(`${result.sessionsEnded} session${result.sessionsEnded === 1 ? '' : 's'} ended`);
    }
    if (result.connectionsClosed > 0) {
      ended.push(
        `${result.connectionsClosed} connection${result.connectionsClosed === 1 ? '' : 's'} closed`,
      );
    }
    if (ended.length === 0) {
      return result.deviceMoved
        ? `Revoked ${label}. Nothing was live.`
        : `${label} was already revoked. Nothing was live.`;
    }
    const prefix = result.deviceMoved ? `Revoked ${label}` : `${label} was already revoked`;
    return `${prefix}. ${ended.join(', ')}.`;
  }

  // What a device can DO, from what its sessions were actually granted.
  // Read off the grant set rather than off a device class: the pairing
  // surface mints view-only for a phone and full for a phone alike
  // (docs/specs/remote-access.md §5). A device holding two sessions of
  // different levels is labelled by the widest, because that is what it
  // can reach.
  function accessLabel(sessions: AccessSession[]): string {
    const usable = sessions.filter((s) => !s.awaitingConfirmation && !s.survivedRevocation);
    if (usable.length === 0) return '';
    return usable.every((s) => isViewOnlyGrantSet(s.scopes ?? [])) ? 'View only' : '';
  }

  // The one-line truth about a device: what it can do, whether anything
  // is attached right now, and when it was last here. "Signed out" is a
  // real state — a paired device whose credentials all expired holds
  // nothing until it renews — and it used to read exactly like a device
  // that was connected.
  function deviceMeta(device: AccessDevice): string {
    const sessions = device.sessions ?? [];
    const usable = sessions.filter((s) => !s.awaitingConfirmation && !s.survivedRevocation);
    const connections = usable.reduce((total, s) => total + (s.connections ?? 0), 0);
    const parts = [device.platform, accessLabel(sessions)];
    if (connections > 0) {
      parts.push(connections === 1 ? 'connected now' : `${connections} connections`);
    } else if (usable.length === 0 && sessions.length === 0) {
      parts.push('signed out');
    } else if (device.lastSeenAtMs) {
      parts.push(`seen ${relativeTime(device.lastSeenAtMs)}`);
    }
    return parts.filter(Boolean).join(' · ');
  }

  // A credential that outlived the revocation meant to withdraw it. The
  // backend marks the row rather than filtering it away, because the one
  // thing worse than the state is not being able to see it — and the End
  // control beside it is the way out.
  function survivors(device: AccessDevice): AccessSession[] {
    return (device.sessions ?? []).filter((s) => s.survivedRevocation);
  }

  function revokeDevice(device: AccessDevice): void {
    armOrRun(`device:${device.id}`, () =>
      act('Failed to revoke the device', async () => {
        const result = await call(() => RevokeAccessDevice(device.id));
        addToast('success', revokedSummary(result, device.label));
      }),
    );
  }

  function endSession(sessionId: string): void {
    armOrRun(`session:${sessionId}`, () =>
      act('Failed to end the session', () => call(() => RevokeAccessSession(sessionId))),
    );
  }

  function restoreDevice(device: AccessDevice): void {
    void act('Failed to restore the device', () => call(() => RestoreAccessDevice(device.id)));
  }

  // Two-step, on the same arming path as revoke: the row and its
  // sessions go, and only the credential log remembers the device
  // afterwards.
  function forgetDevice(device: AccessDevice): void {
    armOrRun(`forget:${device.id}`, () =>
      act('Failed to forget the device', () => call(() => ForgetAccessDevice(device.id))),
    );
  }

  function confirmPending(link: PendingPairing): void {
    void act('Failed to allow the device', async () => {
      try {
        await call(() => ConfirmDevicePairing(link.linkId));
      } catch (err) {
        // Another owner view approved it first; the reload below shows it.
        if (!pairingAlreadyAllowed(err)) throw err;
        addToast('info', `${link.deviceLabel || 'This device'} is already allowed.`);
      }
    });
  }

  function cancelPending(link: PendingPairing): void {
    void act('Failed to cancel the link', () => call(() => CancelDevicePairing(link.linkId)));
  }

  // Whole minutes until a future epoch; the 3s pending poll re-renders
  // it, so a live countdown timer would buy nothing here.
  function minutesLeft(atMs: number): number {
    return Math.max(0, Math.ceil((atMs - Date.now()) / 60_000));
  }

  // Opened from Computers' Add device for a phone or another computer.
  untrack(() => {
    if (!unavailable && pairOnOpen !== null) openPairing(pairOnOpen);
  });

  // The capability can land after mount; the verdict follows it.
  $effect(() => {
    if (!unavailable && ownDevicesCapable) untrack(() => void loadOwnEnrollment());
  });

  $effect(() => {
    if (!unavailable) untrack(() => void load());
    const stopNames = unavailable ? () => {} : onPairedDeviceNamesChanged(backend, () => { void load(); });
    return stopNames;
  });

  // A pending link can settle from the OTHER side (the device redeems,
  // or a second screen confirms) while this section is on screen. A
  // short-lived poll runs only while something is pending — the common
  // steady state costs nothing.
  $effect(() => {
    if (unavailable || pending.length === 0) return;
    const life = createLifetime();
    life.interval(() => {
      // A tick joins no request already in flight and asks nothing of a
      // backend that cannot answer: an offline poll only stacks failures.
      if (loading || !backendReachable(backend)) return;
      void refresh(false);
    }, 3_000);
    return life.dispose;
  });
</script>

{#snippet revokedRow(device: AccessDevice)}
  {@const Icon = CLASS_ICONS[device.class as keyof typeof CLASS_ICONS] ?? Monitor}
  {@const standing = survivors(device)}
  <div
    class={standing.length > 0
      ? 'rounded-[var(--radius-field)] border border-error bg-error/10 px-3 py-2'
      : 'rounded-[var(--radius-field)] border border-border-subtle/60 bg-surface-0/50 px-3 py-2'}
    data-testid="revoked-device"
  >
    <div class="flex items-center gap-3">
      <span class={standing.length > 0 ? 'text-error' : 'text-fg-hint opacity-60'}>
        <Icon size={18} strokeWidth={1.75} />
      </span>
      <div class="flex min-w-0 flex-1 flex-col gap-0.5">
        <p
          class={standing.length > 0
            ? 'truncate text-[0.75rem] font-medium text-error'
            : 'truncate text-[0.75rem] font-medium text-fg-muted'}
        >
          {device.label || device.class}
        </p>
        {#if standing.length > 0}
          <p class="text-[0.6875rem] leading-snug text-error" data-testid="revoked-device-standing">
            Access was removed {device.revokedAtMs ? relativeTime(device.revokedAtMs) : ''},
            but {standing.length === 1
              ? 'a credential is still standing'
              : `${standing.length} credentials are still standing`}. End
            {standing.length === 1 ? 'it' : 'them'} below, then revoke this device again.
          </p>
        {:else}
          <p class="text-[0.6875rem] text-fg-hint">
            Access removed {device.revokedAtMs ? relativeTime(device.revokedAtMs) : ''}. Restoring
            lets it pair again with a fresh link. Nothing signs in until you confirm the number.
            Forgetting it removes the device entirely.
          </p>
        {/if}
      </div>
      <Button variant="ghost" size="xs" disabled={acting} onclick={() => restoreDevice(device)}>
        Restore
      </Button>
      <Button
        variant={armedRevoke === `forget:${device.id}` ? 'danger' : 'danger-ghost'}
        size="xs"
        disabled={acting}
        onclick={() => forgetDevice(device)}
      >
        {armedRevoke === `forget:${device.id}` ? 'Confirm forget' : 'Forget'}
      </Button>
    </div>
    {#if standing.length > 0}
      <ul class="mt-2 flex flex-col gap-1 border-t border-error/40 pt-2">
        {#each standing as session (session.id)}
          <li class="flex items-center justify-between gap-3 pl-[1.875rem]">
            <span class="text-[0.6875rem] text-error">
              {session.binding} session
              {#if (session.connections ?? 0) > 0}
                · {session.connections === 1
                  ? 'connected now'
                  : `${session.connections} connections`}
              {:else if session.lastUsedAtMs}
                · last used {relativeTime(session.lastUsedAtMs)}
              {/if}
            </span>
            <Button
              variant={armedRevoke === `session:${session.id}` ? 'danger' : 'danger-ghost'}
              size="xs"
              disabled={acting}
              onclick={() => endSession(session.id)}
            >
              {armedRevoke === `session:${session.id}` ? 'Confirm end' : 'End'}
            </Button>
          </li>
        {/each}
      </ul>
    {/if}
  </div>
{/snippet}

<!-- Without `access:admin` the page says so once (RemoteAccessSettings);
     nothing here renders or loads. -->
{#if !unavailable}
<section class="rounded-xl border border-accent/25 bg-accent/5 p-4" data-testid="devices-with-access">
  <div class="flex flex-wrap items-start justify-between gap-3">
    <SettingsHeader
      title="Devices with access"
      description={`Devices allowed to use ${computerName}. Confirm matching numbers on both screens before granting access.`}
    />
    <Button variant="primary" size="sm" class="shrink-0" onclick={() => { sheetOpen = true; }}>
      Allow a device to connect
    </Button>
  </div>

  {#if overview}
    <div class="flex flex-col gap-1.5">
      {#each pending as link (link.linkId)}
        <div
          class="flex flex-col gap-2 rounded-[var(--radius-field)] border border-accent/30 bg-accent/5 px-3 py-2.5"
          data-testid="pending-pairing"
        >
          {#if link.redeemed}
            <div class="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
              <div class="flex min-w-0 flex-col gap-0.5">
                <p class="text-[0.75rem] font-medium text-fg">
                  {link.deviceLabel || 'A new device'} is waiting on your confirmation
                </p>
                <p class="text-[0.71875rem] leading-snug text-fg-muted">
                  Allow it only if it shows this exact number.
                </p>
                {#if link.allowsDeviceStepUpEnrollment}
                  <p class="text-[0.6875rem] leading-snug text-fg-hint">
                    Allowing this full-access phone pairing also lets the redeeming device enroll a step-up
                    confirmation key to approve protected changes remotely; this computer trusts the app on
                    that phone to enforce biometric or screen-lock verification.
                  </p>
                {/if}
              </div>
              <p
                class="text-2xl font-semibold tracking-[0.2em] tabular-nums text-fg"
                aria-label="Verification number"
              >
                {link.verificationNumber}
              </p>
            </div>
            <div class="flex justify-end gap-2">
              <Button variant="danger-outline" size="xs" disabled={acting} onclick={() => cancelPending(link)}>
                It doesn't match
              </Button>
              <Button variant="primary" size="xs" disabled={acting} onclick={() => confirmPending(link)}>
                It matches — allow
              </Button>
            </div>
          {:else}
            <div class="flex items-center justify-between gap-4">
              <p class="text-[0.75rem] text-fg-muted">
                Pairing link waiting to be opened ·
                {#if minutesLeft(link.expiresAtMs) > 1}
                  expires in {minutesLeft(link.expiresAtMs)}m
                {:else}
                  expires within a minute
                {/if}
              </p>
              <Button variant="danger-outline" size="xs" disabled={acting} onclick={() => cancelPending(link)}>
                Cancel link
              </Button>
            </div>
          {/if}
        </div>
      {/each}

      {#each standingRevoked as device (device.id)}
        {@render revokedRow(device)}
      {/each}

      {#each devices as device (device.id)}
        {@const Icon = CLASS_ICONS[device.class as keyof typeof CLASS_ICONS] ?? Monitor}
        <div
          class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-2.5"
          data-testid="access-device"
        >
          <div class="flex items-center gap-3">
            <span class="text-fg-hint"><Icon size={18} strokeWidth={1.75} /></span>
            <div class="flex min-w-0 flex-1 flex-col gap-0.5">
              <p class="truncate text-[0.75rem] font-medium text-fg">
                {device.label || device.class}
              </p>
              <p class="text-[0.6875rem] text-fg-hint">{deviceMeta(device)}</p>
            </div>
            <Button
              variant={armedRevoke === `device:${device.id}` ? 'danger' : 'danger-ghost'}
              size="xs"
              disabled={acting}
              onclick={() => revokeDevice(device)}
            >
              {armedRevoke === `device:${device.id}` ? 'Confirm revoke' : 'Revoke'}
            </Button>
          </div>
          {#if (device.sessions?.length ?? 0) > 0}
            <details class="mt-2 border-t border-border-subtle/60 pt-2"><summary class="{DISCLOSURE_SUMMARY_CLASS} text-xs">Connection sessions ({device.sessions?.length})</summary>
            <ul class="mt-2 flex flex-col gap-1">
              {#each device.sessions ?? [] as session (session.id)}
                <li class="flex items-center justify-between gap-3 pl-[1.875rem]">
                  <span class="text-[0.6875rem] text-fg-muted">
                    {session.binding} session
                    {#if session.awaitingConfirmation}
                      · waiting on your confirmation
                    {:else if (session.connections ?? 0) > 0}
                      · {session.connections === 1 ? 'connected now' : `${session.connections} connections`}
                    {:else if session.lastUsedAtMs}
                      · last used {relativeTime(session.lastUsedAtMs)}
                    {/if}
                  </span>
                  <Button
                    variant={armedRevoke === `session:${session.id}` ? 'danger' : 'danger-ghost'}
                    size="xs"
                    disabled={acting}
                    onclick={() => endSession(session.id)}
                  >
                    {armedRevoke === `session:${session.id}` ? 'Confirm end' : 'End'}
                  </Button>
                </li>
              {/each}
            </ul>
            </details>
          {/if}
        </div>
      {/each}

      {#if devices.length === 0 && pending.length === 0 && standingRevoked.length === 0}
        <p class="px-0.5 text-[0.71875rem] text-fg-muted" data-testid="devices-empty">
          No other devices paired yet.
        </p>
      {/if}

      {#if cleanRevoked.length > 0}
        <details class="mt-1" data-testid="revoked-devices">
          <summary class="{DISCLOSURE_SUMMARY_CLASS} text-xs">Revoked devices ({cleanRevoked.length})</summary>
          <div class="mt-1.5 flex flex-col gap-1.5">
            {#each cleanRevoked as device (device.id)}
              {@render revokedRow(device)}
            {/each}
          </div>
        </details>
      {/if}
    </div>
  {/if}
</section>

<!-- Inside the granted branch on purpose: the passkeys block's own load is
     `access:admin` like every RPC on this screen, and mounting it only here
     keeps that a structural fact rather than a second copy of the check. -->
<section class="rounded-xl border border-border-subtle bg-surface-0 p-4" data-testid="security-section">
  <SettingsHeader title="Security" description={`How changes to ${computerName} are confirmed from devices away from it.`} />
  <div class="flex flex-col gap-2">
    <BiometricConfirmationRow />
    <BrowserLockSection />
    <details
      class="rounded-[var(--radius-field)] border border-border-subtle px-3 py-2"
      {@attach (node) => { if (passkeyWarning) node.open = true; }}
      data-testid="passkeys-disclosure"
      ontoggle={(e) => {
        if (e.currentTarget.open) passkeysRefresh += 1;
      }}
    >
      <summary class="{DISCLOSURE_SUMMARY_CLASS} text-sm font-medium">Passkeys</summary>
      <div class="mt-3"><PasskeysBlock refreshKey={passkeysRefresh} onChanged={() => void load()} onCloneWarning={(present) => { passkeyWarning = present; }} /></div>
    </details>
    {#if overview && audit.length > 0}
      <details class="rounded-[var(--radius-field)] border border-border-subtle px-3 py-2" data-testid="recent-activity">
        <summary class="{DISCLOSURE_SUMMARY_CLASS} text-sm font-medium">Recent activity ({audit.length})</summary>
        <ul class="mt-1.5 flex max-h-56 flex-col gap-1 overflow-y-auto px-0.5">
          {#each audit as entry, i (i)}
            <li class="flex items-baseline gap-2 text-[0.6875rem] leading-snug">
              <span class="shrink-0 tabular-nums text-fg-hint">{relativeTime(entry.atMs)}</span>
              <span class={entry.outcome === 'ok' ? 'text-fg-muted' : 'text-error'}>
                {entry.event.replaceAll('_', ' ')}{entry.outcome !== 'ok' ? ` — ${entry.outcome}` : ''}
                {#if entry.detail}
                  <span class="text-fg-hint">· {entry.detail}</span>
                {/if}
              </span>
            </li>
          {/each}
        </ul>
      </details>
    {/if}
  </div>
</section>

<AddDeviceSheet
  open={sheetOpen}
  onClose={() => (sheetOpen = false)}
  onPhone={() => openPairing('phone')}
  onComputer={() => openPairing('computer')}
  onSSH={managedHere === 'host' ? () => requestAddDeviceFlow('ssh') : undefined}
  onManual={managedHere !== null ? () => requestAddDeviceFlow('manual') : undefined}
/>
<PairDeviceModal
  open={pairOpen}
  kind={pairKind}
  {remoteReachable}
  {canEnrollOwnDevice}
  onTurnOnLocalNetwork={network?.canTurnOnLocalNetwork ? network.turnOnLocalNetwork : undefined}
  onClose={() => (pairOpen = false)}
  onChanged={() => void load()}
/>
{/if}
