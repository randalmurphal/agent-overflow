<script lang="ts">
  // The Tailscale row of Settings → Devices → Access & network → Networks:
  // whether this backend joins the owner's tailnet as its own node, and
  // what that node currently is. The switch saves at once (NetworkSection
  // owns the write); the coordination server is Advanced network's
  // (NetworkCoordinationServerEditor).
  //
  // Nothing here waits on the node. Joining ends in a sign-in the owner
  // has to complete in a browser, so the save persists a preference and
  // the backend reconciles on its own goroutine; this renders whatever the
  // polled status says, including the link to open.

  import type { NetworkSettings } from '../../stores/bindings';
  import SettingsCallout from './SettingsCallout.svelte';
  import SettingsField from './SettingsField.svelte';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import SteppedSpinner from '../primitives/SteppedSpinner.svelte';
  import { DANGER_BUTTON_CLASS, INPUT_CLASS, SECONDARY_BUTTON_CLASS } from './styles';

  let {
    settings,
    busy,
    saving = false,
    ontoggle,
    onforget,
  }: {
    settings: NetworkSettings;
    /** A network write is in flight; every control waits for it. */
    busy: boolean;
    /** This switch's own write is in flight, confirmations included. */
    saving?: boolean;
    ontoggle: (enabled: boolean) => void;
    onforget: () => Promise<void>;
  } = $props();

  let tailnet = $derived(settings.tailnet);
  let enabled = $derived(settings.tailnetEnabled ?? false);

  let statusLine = $derived.by(() => {
    if (!enabled) {
      return tailnet.hasState
        ? 'Off. Your saved Tailscale identity is kept for next time.'
        : 'Off.';
    }
    if (tailnet.authUrl) {
      return 'Waiting for you to approve this machine.';
    }
    switch (tailnet.state) {
      case 'Running':
        return tailnet.https
          ? `On your tailnet as ${tailnet.dnsName}, over HTTPS.`
          : `On your tailnet as ${tailnet.dnsName || tailnet.ips.join(', ')}. Traffic is encrypted by the tailnet itself; turn HTTPS on in your tailnet's admin panel to also get a certificate for this name.`;
      case 'Starting':
        return 'Connecting to your tailnet.';
      case 'Stopped':
        return 'The node is stopped.';
      case '':
        return 'Starting up.';
      default:
        return `The node reports ${tailnet.state}.`;
    }
  });

  let copyState = $state<'idle' | 'copied' | 'failed'>('idle');
  let copyTimeout: ReturnType<typeof setTimeout> | null = null;

  async function copy(value: string): Promise<void> {
    if (!value) return;
    try {
      await navigator.clipboard.writeText(value);
      copyState = 'copied';
    } catch {
      copyState = 'failed';
    }
    if (copyTimeout) clearTimeout(copyTimeout);
    copyTimeout = setTimeout(() => {
      copyState = 'idle';
    }, 1500);
  }

  // Two-step forget, the same shape the device revocations use: the first
  // click arms and the second commits, so an identity is never deleted by
  // one stray press.
  let armed = $state(false);
  let armTimer: ReturnType<typeof setTimeout> | null = null;

  function forget(): void {
    if (busy) return;
    if (!armed) {
      armed = true;
      if (armTimer) clearTimeout(armTimer);
      armTimer = setTimeout(() => {
        armed = false;
      }, 4000);
      return;
    }
    if (armTimer) clearTimeout(armTimer);
    armed = false;
    void onforget();
  }

  $effect(() => {
    return () => {
      if (copyTimeout) clearTimeout(copyTimeout);
      if (armTimer) clearTimeout(armTimer);
    };
  });
</script>

<section data-testid="network-tailnet-editor">
  <SettingsField
    id="remote.tailnet"
    label="Tailscale"
    hint="Reach this computer away from home. Use Tailscale on your phone or other device too. The first time you turn this on, you approve this machine in your browser."
    align="start"
  >
    <div class="flex items-center gap-2">
      {#if saving}<span class="text-fg-muted" role="status" aria-label="Saving Tailscale" data-testid="network-tailnet-saving"><SteppedSpinner /></span>{/if}
      <ToggleSwitch
        checked={enabled}
        disabled={busy}
        ariaLabel="Toggle tailnet access"
        onToggle={ontoggle}
      />
    </div>
  </SettingsField>

  <p class="mt-1 text-[0.71875rem] leading-snug text-fg-muted" data-testid="network-tailnet-status">
    {statusLine}
  </p>

  {#if !enabled && tailnet.hasState}
    <div class="mt-2">
      <button
        type="button"
        data-testid="network-tailnet-forget"
        class={DANGER_BUTTON_CLASS}
        disabled={busy}
        onclick={forget}
      >
        {armed ? 'Confirm forget' : 'Forget this node'}
      </button>
    </div>
  {/if}

  {#if tailnet.authUrl}
    <div class="mt-3 flex flex-col gap-2" data-testid="network-tailnet-auth">
      <p class="text-[0.71875rem] leading-snug text-fg-muted">
        Open this link and approve this machine in your tailnet.
      </p>
      <div class="flex items-center gap-2">
        <a
          href={tailnet.authUrl}
          target="_blank"
          rel="noopener noreferrer"
          class="{INPUT_CLASS} flex-1 min-w-0 truncate font-mono text-accent"
          data-testid="network-tailnet-auth-link"
        >
          {tailnet.authUrl}
        </a>
        <button
          type="button"
          data-testid="network-tailnet-auth-copy"
          class={SECONDARY_BUTTON_CLASS}
          onclick={() => void copy(tailnet.authUrl)}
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
    </div>
  {:else if tailnet.url}
    <div class="mt-3 flex items-center gap-2" data-testid="network-tailnet-url">
      <input
        type="text"
        readonly
        value={tailnet.url}
        aria-label="Tailnet URL"
        class="{INPUT_CLASS} flex-1 min-w-0 font-mono"
      />
      <button
        type="button"
        data-testid="network-tailnet-url-copy"
        class={SECONDARY_BUTTON_CLASS}
        onclick={() => void copy(tailnet.url)}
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
  {/if}

  {#if tailnet.lastError}
    <div class="mt-3" data-testid="network-tailnet-error">
      <SettingsCallout tone="error">
        {tailnet.lastError}
      </SettingsCallout>
    </div>
  {/if}
</section>
