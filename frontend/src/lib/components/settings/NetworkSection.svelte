<script lang="ts" module>
  /** What the content between Networks and Advanced network may ask of the network owner. */
  export interface NetworkActions {
    /** Whether this page can turn the local network on (loaded, and a write it can confirm). */
    readonly canTurnOnLocalNetwork: boolean;
    /** Turns the local network on; resolves whether it is on afterwards. Failures toast here. */
    turnOnLocalNetwork(): Promise<boolean>;
  }
</script>

<script lang="ts">
  import { untrack, type Snippet } from 'svelte';
  import { settingsComputer } from './settingsComputer';
  const { call, scopeGrant, hostTierWritable } = settingsComputer();

  import {
    GetNetworkSettings,
    SetNetworkSettings,
    RenewCanonicalDomainCert,
    ForgetTailnetNode,
    NetworkSettings,
  } from '../../stores/bindings';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { tokenizeCommandLine } from '../../utils/shellArgv';

  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import Button from '../primitives/Button.svelte';
  import NetworkDomainEditor from './NetworkDomainEditor.svelte';
  import NetworkPortEditor from './NetworkPortEditor.svelte';
  import NetworkPreviewPorts from './NetworkPreviewPorts.svelte';
  import NetworkTailnetEditor from './NetworkTailnetEditor.svelte';
  import NetworkCoordinationServerEditor from './NetworkCoordinationServerEditor.svelte';
  import SteppedSpinner from '../primitives/SteppedSpinner.svelte';
  import SettingsCallout from './SettingsCallout.svelte';
  import SettingsField from './SettingsField.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import { DISCLOSURE_SUMMARY_CLASS, INPUT_CLASS, SECONDARY_BUTTON_CLASS, SECTION_PROSE_CLASS } from './styles';

  let { computerName = 'this computer', between }: {
    /** How the page names the computer whose networks these are. */
    computerName?: string;
    /** Rendered between Networks and Advanced network, with what it may ask of this section. */
    between?: Snippet<[NetworkActions]>;
  } = $props();

  // Two independent axes, resolved the way EditorSection resolves the same
  // pair — a surface that needs both asks both (transport/AGENTS.md).
  //
  // `access:admin` is authorization, and it is the ONE thing that decides
  // whether this section loads. Managing how a backend is exposed is what
  // a paired admin device is for: `GetNetworkSettings` answers that grant,
  // and its step-up-gated write answers a passkey assertion, so a phone the
  // owner paired with full access reads and edits this. Without the grant
  // this renders and loads nothing (the page says why once) instead of
  // drawing a refusal: the load is PASSIVE, fired because a pane mounted,
  // so it has nobody to report a refusal to (stores/AGENTS.md § A PASSIVE load asks before it fires;
  // the burst was found by the harness, 2026-08-31).
  //
  // `clientMode` is a process-boot fact and is NOT a load gate. In
  // `--connect` mode the SPA is attached to another backend, and managing
  // that backend's exposure from here is the point of the mode rather than
  // a mistake; all it changes is that the copy names whose settings these
  // are (`computerName`).
  //
  // `host` is neither. Launch credentials stay strictly on the host; share
  // URLs carry no page tickets and are readable by any access:admin caller.
  let adminGrant = $derived(scopeGrant('access:admin'));
  let noAdmin = $derived(adminGrant !== 'granted');
  // Network writes need host presence or a step-up proof. A plain HTTP page
  // on a computer with no browser has neither, so the page names the local
  // command that changes the same toggle from a terminal on that computer.
  let consoleOnly = $derived(!hostTierWritable());

  let settings = $state<NetworkSettings | null>(null);
  let loadError = $state('');
  let saving = $state(false);
  // Which switch's write is in flight, for its spinner. A Tailscale write
  // can wait on a step-up confirmation; the row says it is working.
  let pending = $state<'lan' | 'tailnet' | null>(null);
  let copyState = $state<'idle' | 'copied' | 'failed'>('idle');
  let copyTimeout: ReturnType<typeof setTimeout> | null = null;

  // How often the screen re-reads while the backend says it is working
  // on a certificate or tracks the Windows LAN listener. There is no push channel for this: a DNS-01
  // exchange is a minutes-long, once-in-a-while event, so one read every
  // few seconds costs less than a channel that would idle forever.
  const STATUS_POLL_MS = 3000;
  let pollTimer: ReturnType<typeof setInterval> | null = null;

  let loading = $state(false);
  async function load(): Promise<void> {
    if (noAdmin || untrack(() => loading || saving)) return;
    const previous = untrack(() => settings);
    loading = true;
    try {
      const result = await call(() => GetNetworkSettings());
      // A poll that began before an edit cannot overwrite its newer reply.
      if (settings === previous) {
        settings = result;
        loadError = '';
      }
    } catch (err) {
      if (settings === previous) loadError = `Could not refresh network settings: ${errString(err)}`;
    } finally {
      loading = false;
    }
  }

  // SetNetworkSettings writes the whole persisted record, so every caller
  // sends the fields it is not changing as well. Sending only the edited
  // one erased the rest: toggling the bind used to clear a configured
  // domain, which un-served its certificate on the next boot.
  function writeRequest(current: NetworkSettings, patch: Partial<NetworkSettings>): NetworkSettings {
    return new NetworkSettings({
      bindAll: current.bindAll,
      listenPort: current.listenPort,
      canonicalDomain: current.canonicalDomain,
      acmeDnsHook: current.acmeDnsHook,
      externalCertFile: current.externalCertFile,
      externalKeyFile: current.externalKeyFile,
      tailnetEnabled: current.tailnetEnabled,
      tailnetControlUrl: current.tailnetControlUrl,
      url: '',
      token: '',
      ...patch,
    });
  }

  // The two network switches save at once. Optimistic, so the switch
  // moves while the rebind or the node's start round-trips; a failure
  // restores what the backend still holds and says why.
  async function toggleNetwork(row: 'lan' | 'tailnet', patch: Partial<NetworkSettings>, label: string): Promise<void> {
    if (!settings || saving) return;
    saving = true;
    pending = row;
    const previous = settings;
    settings = { ...settings, ...patch } as NetworkSettings;
    try {
      settings = await call(() => SetNetworkSettings(writeRequest(previous, patch)));
    } catch (err) {
      settings = previous;
      addErrorToast(`${label}: ${errString(err)}`, err);
    } finally {
      saving = false;
      pending = null;
    }
  }

  function toggleBindAll(next: boolean): Promise<void> {
    return toggleNetwork('lan', { bindAll: next }, 'Failed to update network settings');
  }

  function toggleTailnet(next: boolean): Promise<void> {
    return toggleNetwork('tailnet', { tailnetEnabled: next }, 'Failed to update tailnet settings');
  }

  const actions: NetworkActions = {
    get canTurnOnLocalNetwork() { return !!settings && !consoleOnly; },
    async turnOnLocalNetwork() {
      if (settings && !settings.bindAll) await toggleBindAll(true);
      return settings?.bindAll === true;
    },
  };

  // No optimistic update, unlike the bind toggle: a port change moves the
  // listener this window is talking to, and painting the new number before
  // the backend confirms would show an address nothing answers on if the
  // rebind failed. The RPC's own answer is the only value written here.
  async function savePort(port: number): Promise<void> {
    if (!settings || saving) return;
    saving = true;
    const previous = settings;
    try {
      settings = await call(() => SetNetworkSettings(writeRequest(previous, { listenPort: port })));
    } catch (err) {
      addErrorToast(`Failed to change the port: ${errString(err)}`, err);
    } finally {
      saving = false;
    }
  }

  async function saveDomain(draft: {
    canonicalDomain: string;
    dnsHook: string;
    externalCertFile: string;
    externalKeyFile: string;
  }): Promise<void> {
    if (!settings || saving) return;
    saving = true;
    const previous = settings;
    try {
      settings = await call(() => SetNetworkSettings(
        writeRequest(previous, {
          canonicalDomain: draft.canonicalDomain.trim(),
          acmeDnsHook: tokenizeCommandLine(draft.dnsHook),
          externalCertFile: draft.externalCertFile.trim(),
          externalKeyFile: draft.externalKeyFile.trim(),
        }),
      ));
    } catch (err) {
      addErrorToast(`Failed to update network settings: ${errString(err)}`, err);
    } finally {
      saving = false;
    }
  }

  async function saveControlURL(controlURL: string): Promise<void> {
    if (!settings || saving) return;
    saving = true;
    const previous = settings;
    try {
      settings = await call(() => SetNetworkSettings(writeRequest(previous, { tailnetControlUrl: controlURL })));
    } catch (err) {
      addErrorToast(`Failed to update tailnet settings: ${errString(err)}`, err);
    } finally {
      saving = false;
    }
  }

  async function forgetTailnetNode(): Promise<void> {
    if (!settings || saving) return;
    saving = true;
    try {
      settings = await call(() => ForgetTailnetNode());
    } catch (err) {
      addErrorToast(`Failed to forget this node: ${errString(err)}`, err);
    } finally {
      saving = false;
    }
  }

  async function renewCertificate(): Promise<void> {
    if (!settings || saving) return;
    saving = true;
    try {
      settings = await call(() => RenewCanonicalDomainCert());
    } catch (err) {
      addErrorToast(`Failed to check the certificate: ${errString(err)}`, err);
    } finally {
      saving = false;
    }
  }

  async function copyURL(): Promise<void> {
    if (!settings?.url) return;
    try {
      await navigator.clipboard.writeText(settings.url);
      copyState = 'copied';
    } catch {
      copyState = 'failed';
    }
    if (copyTimeout) clearTimeout(copyTimeout);
    copyTimeout = setTimeout(() => {
      copyState = 'idle';
    }, 1500);
  }

  // Derived, not read off `settings` inside the poll effect: a re-read
  // that answers the same thing must not restart the timer, or the
  // interval never elapses and the screen re-reads as fast as the RPC
  // returns.
  let renewing = $derived(settings?.tls.renewing ?? false);

  // The tailnet has the same shape and no push channel either: joining
  // ends in a sign-in the owner completes in a browser, so the only way
  // this screen learns the node came up is to ask again. Bounded by the
  // pane being open — an enabled node that never joins stops being polled
  // the moment the user navigates away.
  let awaitingTailnet = $derived(
    (settings?.tailnetEnabled ?? false) && !(settings?.tailnet.running ?? false),
  );
  let watchingLAN = $derived((settings?.bindAll ?? false) && !!settings?.lan);
  let polling = $derived(renewing || awaitingTailnet || watchingLAN);

  // Advanced network opens by itself while it holds something set, failing
  // or warning (the plaintext share URL), so none of it is folded away. It
  // only opens: clearing a setting leaves the fold as the person has it.
  let advancedActive = $derived(
    !!settings && (!!settings.tailnetControlUrl || !!settings.canonicalDomain || !!settings.externalCertFile
      || settings.listenPort > 0 || !!settings.tls?.lastError || !!settings.insecure),
  );

  // Which of the two remote URLs is published is the backend's decision
  // (network.AppURLWithLAN).
  const shareURLDescription = 'Open this address in a browser. New devices still need pairing approval.';

  $effect(() => {
    void load();
    // The owner can enable HTTPS or rename the node in Tailscale's
    // browser window without changing this node's Running state.
    const refocus = () => { if (!saving) void load(); };
    window.addEventListener('focus', refocus);
    return () => {
      window.removeEventListener('focus', refocus);
      if (copyTimeout) clearTimeout(copyTimeout);
    };
  });

  $effect(() => {
    if (!polling || noAdmin) return;
    pollTimer = setInterval(() => void load(), STATUS_POLL_MS);
    return () => {
      if (pollTimer) clearInterval(pollTimer);
      pollTimer = null;
    };
  });
</script>

<!-- Without `access:admin` the page says so once (RemoteAccessSettings)
     and none of this renders, or loads. -->
{#if !noAdmin}
<div class="flex flex-col gap-5">
  {#if loadError}
    <SettingsCallout tone="error">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <span>{loadError}</span>
        <Button size="xs" loading={loading} disabled={loading} onclick={() => void load()}>Retry</Button>
      </div>
    </SettingsCallout>
  {/if}
  {#if consoleOnly}
    <SettingsCallout tone="info">
      <div data-testid="network-console-command">
        This connection cannot confirm network changes. In a terminal on {computerName},
        including over SSH, run
        <code class="font-mono">agent-overflow network tailnet enable</code>
        to join your tailnet, or
        <code class="font-mono">agent-overflow network status</code>
        to see how it can be reached.
      </div>
    </SettingsCallout>
  {/if}
  <section class="rounded-xl border border-border-subtle bg-surface-0 p-4" data-testid="network-networks">
    <SettingsHeader title="Networks" description={`How your devices reach ${computerName}. Each still needs pairing approval.`} />
    <div class="flex flex-col gap-3">
      <div class="flex flex-col gap-1">
        <SettingsField
          id="remote.allow-remote-access"
          label="Local network (LAN)"
          hint="Paired devices on the same Wi-Fi or wired network. Tailscale is optional at home."
          align="start"
        >
          <div class="flex items-center gap-2">
            {#if pending === 'lan'}<span class="text-fg-muted" role="status" aria-label="Saving local network" data-testid="network-lan-saving"><SteppedSpinner /></span>{/if}
            <ToggleSwitch
              checked={settings?.bindAll ?? false}
              disabled={!settings || saving}
              ariaLabel="Toggle remote access"
              onToggle={toggleBindAll}
            />
          </div>
        </SettingsField>
        {#if settings?.bindAll && settings.lan?.error}
          <SettingsCallout tone="error">{settings.lan.error}</SettingsCallout>
        {/if}
      </div>
      {#if settings}
        <div class="border-t border-border-subtle/60 pt-3">
          <NetworkTailnetEditor
            {settings}
            busy={saving}
            saving={pending === 'tailnet'}
            ontoggle={(next) => void toggleTailnet(next)}
            onforget={forgetTailnetNode}
          />
        </div>
      {/if}
    </div>
  </section>

  {@render between?.(actions)}

  {#if settings}
    <details class="rounded-xl border border-border-subtle bg-surface-0 p-4" {@attach (node) => { if (advancedActive) node.open = true; }} data-testid="network-advanced">
      <summary class="{DISCLOSURE_SUMMARY_CLASS} text-sm font-medium">Advanced network</summary>
      <div class="settings-sections mt-4">
        <NetworkCoordinationServerEditor {settings} busy={saving} onsave={saveControlURL} />
        <NetworkPortEditor {settings} busy={saving} onsave={savePort} />
    <NetworkDomainEditor
      {settings}
      busy={saving}
      onsave={saveDomain}
      onrenew={renewCertificate}
    />

    <!--
      Beside the address these ports are served on, and inside the
      `access:admin` arm with everything else that changes how this
      backend is exposed.
    -->
    <NetworkPreviewPorts />

    <section data-settings-field="remote.share-url" data-settings-label="Share URL">
      {#if !settings.url}
        <SettingsHeader title="Share URL" />
        <p class={SECTION_PROSE_CLASS} data-testid="share-url-empty">
          Not shared yet. Turn on Local network (LAN) or set up a domain above.
        </p>
      {:else}
        <SettingsHeader title="Share URL" description={shareURLDescription} />

        <div class="flex items-center gap-2">
          <input
            type="text"
            readonly
            value={settings.url}
            aria-label="Application URL"
            class="{INPUT_CLASS} flex-1 min-w-0 font-mono"
          />
          <button
            type="button"
            onclick={copyURL}
            disabled={!settings.url}
            class={SECONDARY_BUTTON_CLASS}
          >
            {#if copyState === 'copied'}
              Copied
            {:else if copyState === 'failed'}
              Copy failed
            {:else}
              Copy
            {/if}
          </button>
        </div>

        {#if settings.insecure}
          <div class="mt-3" data-testid="insecure-url-warning">
            <SettingsCallout tone="warn">
              The URL above is plaintext over LAN. Everything the device sends
              travels in the clear where any device on this network can read it.
              Front the bind with Tailscale Serve, an SSH tunnel, or a reverse
              proxy with TLS before sharing on an untrusted network.
            </SettingsCallout>
          </div>
        {/if}
      {/if}
    </section>
      </div>
    </details>
  {/if}
</div>
{/if}
