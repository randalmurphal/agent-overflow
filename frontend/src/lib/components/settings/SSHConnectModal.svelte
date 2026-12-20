<script lang="ts">
  import { onDestroy } from 'svelte';
  import Modal from '../primitives/Modal.svelte';
  import Button from '../primitives/Button.svelte';
  import { DISCLOSURE_SUMMARY_CLASS, INPUT_CLASS, SECONDARY_BUTTON_CLASS } from './styles';
  import { chipClasses } from '../primitives/chipClasses';
  import { ProbeSSHHost, StartSSHConnection, ConfirmSSHConnection, CancelSSHConnection, ListSSHConfigHosts } from '../../stores/bindings';
  import { errString } from '../../utils/errors';
  import { createLifetime } from '../../utils/lifetime';
  import { reportedAction } from '../../stores/reportedAction';
  import { copyToClipboard } from '../../utils/clipboard';
  import { releaseSSHSetup, retrySSHSetup, sshSetup, trackSSHSetup } from '../../stores/computerSSH.svelte';
  import { canSetUpComputer, openComputerSetup } from '../../stores/computerSetup.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';

  type Probe = Awaited<ReturnType<typeof ProbeSSHHost>>;

  let { onClose }: { onClose: () => void } = $props();
  const id = $props.id();
  let target = $state('');
  let binary = $state('agent-overflow');
  let probing = $state(false);
  let starting = $state(false);
  let probe = $state<Probe | null>(null);
  let setupId = $state('');
  let error = $state('');
  let enableLinger = $state(false);
  let tailnet = $state(false);
  let lan = $state(false);
  let confirming = $state(false);
  let copied = $state(false);
  let hostInput = $state<HTMLInputElement>();
  // The aliases in this computer's ~/.ssh/config, offered as one-click
  // fills of the host field.
  let configHosts = $state.raw<readonly string[]>([]);
  let configHostsError = $state('');
  ListSSHConfigHosts().then(
    (hosts) => { configHosts = hosts; },
    (err: unknown) => { configHostsError = errString(err); },
  );
  // One lifetime per check or start: a new one replaces it, and closing the
  // dialog disposes it, so a late reply finds it disposed.
  let attempt = createLifetime();

  let setup = $derived(setupId ? sshSetup(setupId) : undefined);
  let status = $derived(setup?.status ?? null);

  function restart(): ReturnType<typeof createLifetime> {
    attempt.dispose();
    attempt = createLifetime();
    return attempt;
  }

  // Until the confirmation is sent the setup is this dialog's to cancel,
  // which retires only the pairing it redeemed. After that the far computer
  // may already hold the pairing; the store follows the setup to its end.
  function abandon(): void {
    attempt.dispose();
    const id = setupId;
    if (!id) return;
    const state = status?.state;
    if (state === 'connecting' || state === 'verification') {
      void reportedAction('Could not cancel the SSH setup', () => CancelSSHConnection(id));
    }
    releaseSSHSetup(id);
  }
  function close(): void {
    abandon();
    onClose();
  }
  onDestroy(abandon);

  let host = $derived(target.trim());
  // Typing narrows the aliases; an alias typed or picked in full shows them
  // all again, so another can be picked without clearing the field.
  let shownConfigHosts = $derived.by(() => {
    const typed = host.toLowerCase();
    if (!typed || configHosts.some((alias) => alias.toLowerCase() === typed)) return configHosts;
    return configHosts.filter((alias) => alias.toLowerCase().includes(typed));
  });

  // Fills the field and leaves the check to the person. On a touch screen
  // the field keeps its focus off, so the keyboard does not cover the list.
  function pickConfigHost(alias: string): void {
    target = alias;
    if (!isCompactLayout()) hostInput?.focus();
  }
  let needsInstall = $derived(probe?.executable === 'missing');
  let canInstall = $derived(needsInstall && !!probe?.install.version);
  let needsService = $derived(!!probe && (needsInstall || (!probe.backend && probe.service === 'not_installed')));
  let linux = $derived(probe?.os === 'linux' && !probe?.wsl);
  let blocker = $derived.by(() => {
    if (!probe) return '';
    if (needsInstall && !canInstall) return probe.install.manual ?? '';
    if (!needsInstall && probe.executable !== 'ready') return executableProblem(probe);
    if (!probe.backend && probe.service === 'running') {
      return `Agent Overflow's service is running on ${host} but did not answer the check. If you replaced the binary, run agent-overflow service update there. Otherwise, restart the service (agent-overflow service stop, then agent-overflow service start). Then check again.`;
    }
    if (!probe.backend && probe.service === 'unknown' && !needsInstall) {
      return `Agent Overflow is installed on ${host} but is not running, and its service manager did not answer. Start it there with agent-overflow serve, then check again.`;
    }
    if (probe.backend && probe.route === 'local' && !tailnet && !lan) {
      return `${host} accepts connections only from itself. Choose its tailnet or its local network.`;
    }
    return '';
  });

  function executableProblem(p: Probe): string {
    switch (p.executable) {
      case 'loader_error': return `Agent Overflow on ${host} is installed but cannot start${p.detail ? ` (${p.detail})` : ''}. ${p.install.manual ?? ''}`.trim();
      case 'permission_denied': return `${host} does not allow running ${p.path || 'the Agent Overflow executable'}. Make it executable (chmod 0755), then check again.`;
      default: return p.install.manual || `Agent Overflow on ${host} is too old for SSH setup. For a service, install the new binary there, then run agent-overflow service update. On a desktop, update and reopen the app. Then check again.`;
    }
  }
  function routeLine(p: Probe): string {
    if (!p.backend) return 'Not running yet';
    switch (p.route) {
      case 'tailnet': return 'Your tailnet';
      case 'https': return `HTTPS${p.url ? ` at ${p.url}` : ''}`;
      case 'lan': return 'Its local network (unencrypted HTTP)';
      default: return 'Only from itself';
    }
  }
  function executableLine(p: Probe): string {
    switch (p.executable) {
      case 'ready': return p.path ? `Installed at ${p.path}` : 'Installed';
      case 'missing': return 'Not installed';
      case 'loader_error': return 'Installed, cannot start';
      case 'permission_denied': return 'Installed, not executable';
      default: return 'Installed, older release';
    }
  }
  function serviceLine(p: Probe): string {
    if (p.backend) return p.service === 'running' ? 'Running as a background service' : 'Running in the app';
    switch (p.service) {
      case 'stopped': return 'Installed and stopped; setup starts it';
      case 'not_installed': return 'Not installed';
      case 'running': return 'Running, not answering';
      default: return 'Unknown';
    }
  }
  // How long it keeps running, which differs by platform and by whether a
  // service or the app runs it.
  function lifetimeLine(p: Probe): string {
    if (p.backend && p.service !== 'running' && !needsService) return `Runs only while the app is open on ${host}.`;
    if (p.os === 'darwin') return `Runs while you are logged in on ${host}.`;
    if (linux && p.linger === 'enabled') return 'Keeps running after you log out (lingering is on).';
    if (linux && p.linger === 'disabled') return 'Stops when you log out unless lingering is on.';
    return '';
  }
  const STEPS: Record<string, string> = {
    checking: 'checking it',
    installing: 'installing Agent Overflow',
    linger: 'keeping it running after logout',
    starting: 'starting its background service',
    tailnet: 'joining your tailnet',
    'tailnet-sign-in': 'waiting for your tailnet approval',
    pairing: 'pairing',
    activating: 'finishing the connection',
  };

  async function check(): Promise<void> {
    if (probing || !host) return;
    const life = restart();
    error = '';
    probe = null;
    setupId = '';
    probing = true;
    try {
      const next = await ProbeSSHHost({ target: host, binary: binary.trim() });
      if (life.disposed) return;
      probe = next;
      // A running host that answers only itself but has a tailnet ready
      // starts with that route chosen: the encrypted one, and the one
      // setup would join anyway, instead of a blocker the person must
      // clear. The local network stays an explicit choice, since it is
      // unencrypted.
      tailnet = next.backend && next.route === 'local' && next.tailnet;
      lan = false;
      // Opt-out where lingering is known off; hidden where it is unknown.
      enableLinger = next.os === 'linux' && !next.wsl && next.linger === 'disabled';
    } catch (err) {
      if (life.disposed) return;
      error = errString(err);
    } finally {
      if (!life.disposed) probing = false;
    }
  }

  async function begin(): Promise<void> {
    if (!probe || blocker || setupId || starting) return;
    starting = true;
    const life = restart();
    error = '';
    try {
      const next = await StartSSHConnection({
        target: host,
        binary: binary.trim(),
        installBinary: needsInstall,
        installService: needsService,
        enableLinger: linux && probe.linger === 'disabled' && enableLinger,
        lan,
        tailnet,
      });
      if (life.disposed) {
        void reportedAction('Could not cancel the SSH setup', () => CancelSSHConnection(next.id));
        return;
      }
      trackSSHSetup(next);
      setupId = next.id;
    } catch (err) {
      if (!life.disposed) error = errString(err);
    } finally {
      starting = false;
    }
  }

  async function confirm(): Promise<void> {
    if (!status || status.state !== 'verification' || confirming) return;
    confirming = true;
    try {
      await ConfirmSSHConnection(status.id);
    } catch (err) {
      error = errString(err);
    } finally {
      confirming = false;
    }
  }

  async function copySignIn(url: string, event: MouseEvent): Promise<void> {
    copied = await copyToClipboard(url, event);
  }

  function checkAgain(): void {
    if (setupId) releaseSSHSetup(setupId);
    setupId = '';
    error = '';
    void check();
  }

  let failed = $derived(status?.state === 'error' || status?.state === 'canceled');
  let running = $derived(!!status && !failed && status.state !== 'connected');
  let sent = $derived(status?.state === 'confirming');
  let shownError = $derived(error || (failed ? status?.error || 'The SSH setup was canceled.' : ''));
</script>

<Modal open title="Connect over SSH" onClose={close} width="md">
  {#if status?.state === 'connected'}
    <p class="text-sm text-fg">Connected to {host}. Its projects and conversations will appear in the sidebar.</p>
    {#each status.notices ?? [] as notice (notice)}<p class="mt-2 text-xs text-warning" role="note">{notice}</p>{/each}
    <div class="mt-4 flex flex-wrap justify-end gap-2">
      {#if status.computerId && canSetUpComputer(status.computerId)}
        <Button variant="secondary" onclick={() => { const id = status?.computerId ?? ''; close(); openComputerSetup(id); }}>Set up {host}…</Button>
      {/if}
      <Button variant="primary" onclick={close}>Done</Button>
    </div>
  {:else}
    <div class="flex flex-col gap-4">
      {#if !probe && !status}
        <form class="flex flex-col gap-4" onsubmit={(event) => { event.preventDefault(); void check(); }}>
          <label class="flex flex-col gap-1.5 text-xs text-fg-muted">
            SSH host
            <input class={INPUT_CLASS} bind:this={hostInput} bind:value={target} placeholder="gpu or user@hostname" autocomplete="off" spellcheck={false} disabled={probing} />
          </label>
          {#if shownConfigHosts.length > 0}
            <div class="-mt-2 flex flex-col gap-1.5" data-testid="ssh-config-hosts">
              <p class="text-xs text-fg-muted" id="{id}-config-hosts">From your SSH config</p>
              <!-- The padding keeps a chip's focus ring inside the scroll box. -->
              <div role="group" aria-labelledby="{id}-config-hosts" class="-m-0.5 flex max-h-24 flex-wrap gap-1.5 overflow-y-auto p-0.5">
                {#each shownConfigHosts as alias (alias)}
                  <button type="button" class="{chipClasses(alias === host)} max-w-full disabled:cursor-not-allowed disabled:opacity-50" aria-pressed={alias === host} title={alias} disabled={probing} onclick={() => pickConfigHost(alias)}>
                    <span class="truncate">{alias}</span>
                  </button>
                {/each}
              </div>
            </div>
          {:else if configHostsError}
            <p class="-mt-2 break-words text-xs text-fg-muted" data-testid="ssh-config-hosts-error">Could not read your SSH config’s aliases: {configHostsError}</p>
          {/if}
          <p class="text-xs leading-snug text-fg-muted">Uses this computer’s SSH configuration and keys. Setup checks the computer first and changes nothing until you agree.</p>
          <details class="text-xs text-fg-muted">
            <summary class={DISCLOSURE_SUMMARY_CLASS}>Advanced</summary>
            <label class="mt-3 flex flex-col gap-1.5">
              Remote executable
              <input class={INPUT_CLASS} bind:value={binary} spellcheck={false} disabled={probing} />
            </label>
          </details>
          {#if error}<p role="alert" class="whitespace-pre-wrap break-words text-xs text-error">{error}</p>{/if}
          {#if probing}<p role="status" class="text-xs text-fg-muted">Checking {host}…</p>{/if}
          <div class="flex justify-end gap-2">
            <Button variant="ghost" onclick={close}>Cancel</Button>
            <Button type="submit" variant="primary" disabled={probing || !host}>{error ? 'Try again' : 'Continue'}</Button>
          </div>
        </form>
      {:else if probe && !status}
        <div class="flex flex-col gap-3 text-xs" data-testid="ssh-review">
          <dl class="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1">
            <dt class="text-fg-muted">Computer</dt><dd class="break-words text-fg">{host} ({probe.os || 'unknown'} {probe.arch}{probe.wsl ? ', WSL' : ''})</dd>
            <dt class="text-fg-muted">Agent Overflow</dt><dd class="break-words text-fg">{executableLine(probe)}</dd>
            {#if probe.executable === 'ready'}
              <dt class="text-fg-muted">Service</dt><dd class="text-fg">{serviceLine(probe)}</dd>
              <dt class="text-fg-muted">Reachable over</dt><dd class="break-words text-fg">{routeLine(probe)}</dd>
            {/if}
            {#if lifetimeLine(probe)}<dt class="text-fg-muted">Lifetime</dt><dd class="text-fg" data-testid="ssh-lifetime">{lifetimeLine(probe)}</dd>{/if}
          </dl>
          {#if !blocker && (canInstall || needsService)}
            <div data-testid="ssh-plan">
              <p class="mb-1 font-medium text-fg">Setup will:</p>
              <ul class="list-disc pl-5 text-fg">
                {#if canInstall}<li>Install Agent Overflow {probe.install.version} (headless) to ~/.local/bin, verified against this computer’s release checksums</li>{/if}
                {#if needsService}<li>Install its background service, so it starts at login</li>{/if}
              </ul>
            </div>
          {/if}
          <fieldset class="flex flex-col gap-2">
            <legend class="mb-1 font-medium text-fg">Options</legend>
            {#if linux && probe.linger === 'disabled'}
              <label class="flex items-start gap-2"><input type="checkbox" bind:checked={enableLinger} />
                <span>Keep it running after I log out (<code>loginctl enable-linger</code>)</span></label>
            {/if}
            {#if probe.route !== 'tailnet'}
              <label class="flex items-start gap-2"><input type="checkbox" bind:checked={tailnet} />
                <span>Join Tailscale: encrypted, and reachable away from this network</span></label>
            {/if}
            {#if probe.route !== 'lan'}
              <label class="flex items-start gap-2"><input type="checkbox" bind:checked={lan} />
                <span>Pair over its local network. Devices there can reach it over unencrypted HTTP; each still needs pairing approval.</span></label>
            {/if}
          </fieldset>
          {#if !probe.backend && !tailnet && !lan}
            <p class="leading-snug text-fg-muted" data-testid="ssh-route-hint">If it isn’t reachable from this computer once it starts, setup stops and asks you to choose its tailnet or local network.</p>
          {/if}
          <p class="leading-snug text-fg-muted">Connecting pairs the two computers as your own devices: each gets full access to the other’s projects and conversations.</p>
          {#if blocker}<p role="alert" class="whitespace-pre-wrap break-words text-error">{blocker}</p>{/if}
          {#if error}<p role="alert" class="whitespace-pre-wrap break-words text-error">{error}</p>{/if}
          <div class="flex flex-wrap justify-end gap-2">
            <Button variant="ghost" onclick={close}>Cancel</Button>
            <Button variant="ghost" onclick={() => { probe = null; error = ''; }}>Back</Button>
            <Button variant="primary" disabled={!!blocker || starting} onclick={() => void begin()}>{starting ? 'Starting…' : 'Set up and connect'}</Button>
          </div>
        </div>
      {:else if status}
        <div class="flex flex-col gap-3 text-xs">
          {#if status.state === 'verification'}
            <div class="rounded-[var(--radius-field)] border border-border-subtle px-3 py-3" data-testid="ssh-unverified">
              <p class="text-fg">This connection to {host} is not encrypted. Setup matched the pairing number with {host} over SSH, but cannot prove nothing on the network between them answered instead.</p>
              <p aria-label="SSH verification number" class="my-2 text-xl font-semibold tracking-[0.2em] tabular-nums text-fg">{status.verificationNumber}</p>
              <p class="text-fg-muted">Connect only on a network you trust, or cancel and turn on its tailnet.</p>
              <div class="mt-3"><Button variant="primary" disabled={confirming} onclick={() => void confirm()}>{confirming ? 'Connecting…' : 'Connect anyway'}</Button></div>
            </div>
          {:else if running}
            <p role="status" class="text-fg-muted">Setting up {host}: {STEPS[status.step ?? ''] ?? 'connecting'}…</p>
          {/if}
          {#if status.signInUrl}
            <div class="flex flex-col gap-1.5" data-testid="ssh-tailnet-sign-in">
              <p class="text-fg-muted">Open this link and approve {host} in your tailnet:</p>
              <div class="flex items-center gap-2">
                <a href={status.signInUrl} target="_blank" rel="noopener noreferrer" class="{INPUT_CLASS} min-w-0 flex-1 truncate font-mono text-accent">{status.signInUrl}</a>
                <button type="button" class={SECONDARY_BUTTON_CLASS} onclick={(event) => void copySignIn(status?.signInUrl ?? '', event)}>{copied ? 'Copied' : 'Copy'}</button>
              </div>
            </div>
          {/if}
          {#each (status.state === 'verification' ? [] : status.notices ?? []) as notice (notice)}<p class="text-warning" role="note">{notice}</p>{/each}
          {#if shownError}<p role="alert" class="whitespace-pre-wrap break-words text-error">{shownError}</p>{/if}
          {#if setup?.readError}
            <p role="alert" class="whitespace-pre-wrap break-words text-error">Could not read the setup’s progress: {setup.readError}</p>
          {/if}
          <div class="flex flex-wrap justify-end gap-2">
            <Button variant="ghost" onclick={close}>{sent ? 'Close' : 'Cancel'}</Button>
            {#if setup?.readError}<Button variant="primary" onclick={() => retrySSHSetup(setupId)}>Retry</Button>{/if}
            {#if failed}<Button variant="primary" onclick={checkAgain}>Check again</Button>{/if}
          </div>
        </div>
      {/if}
    </div>
  {/if}
</Modal>
