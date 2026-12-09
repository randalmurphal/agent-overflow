<script lang="ts">
  // Settings → Devices → Computers → Agent remote access: which other
  // computers the agents on `backend` may run commands on. One switch per
  // computer. A computer this one has not paired with yet pairs when its
  // switch turns on (createAgentComputers.connect); one it cannot pair
  // with right now says why under its name.
  import { createAgentComputers } from '../../stores/agentComputers.svelte';
  import { attachedBackendEntry, backendDisplayName, getAttachedBackends, backendReachable } from '../../stores/attachedBackends.svelte';
  import { scopeGrant } from '../../transport/scopes';
  import type { BackendKey } from '../../transport/backendKey';
  import SettingsHeader from './SettingsHeader.svelte';
  import Button from '../primitives/Button.svelte';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';

  let { backend: source }: {
    /** The computer whose agents get the tools. */
    backend: BackendKey;
  } = $props();
  // A source change remounts this section (SystemsSection keys it), so the
  // store below is created once for the computer it was mounted for.
  // svelte-ignore state_referenced_locally
  const backend = source;
  const computers = createAgentComputers(backend);
  type AgentComputer = (typeof computers.rows)[number];
  const sourceName = $derived.by(() => {
    const entry = attachedBackendEntry(backend);
    return entry ? backendDisplayName(entry) : 'this computer';
  });
  let admin = $derived(scopeGrant('access:admin', backend) === 'granted');
  let usable = $derived(computers.capable() && scopeGrant('terminal:operate', backend) === 'granted');
  // The paired computer behind a row, when this window has it attached.
  function attached(row: AgentComputer) {
    return getAttachedBackends().find((entry) => computers.identity(entry.id) === row.id);
  }
  function rowNote(row: AgentComputer): string {
    const entry = attached(row);
    if (entry && !backendReachable(entry.id)) return 'Offline. The setting applies when it reconnects.';
    return row.enabled ? 'Agents can run commands in its projects.' : 'Off.';
  }
  let empty = $derived(computers.loaded && computers.rows.length === 0 && computers.candidates.length === 0 && computers.unpairable.length === 0);
</script>

<section data-testid="agent-computers">
  <SettingsHeader
    title="Agent remote access"
    description={`Let agents on ${sourceName} run commands in another computer’s projects. Off for every computer until you turn it on.`}
  />
  {#if usable}
    {#if computers.error}
      <div class="mb-2 flex flex-wrap items-center gap-2">
        <p role="alert" class="min-w-0 flex-1 text-xs text-error">{computers.error}</p>
        {#if computers.repairTarget && admin}
          <Button size="xs" variant="secondary" disabled={computers.busy} onclick={() => void computers.connect(computers.repairTarget)}>Connect again</Button>
        {:else}
          <Button size="xs" variant="ghost" disabled={computers.busy} onclick={() => void computers.load()}>Retry</Button>
        {/if}
      </div>
    {/if}
    <ul class="flex flex-col">
      {#each computers.rows as row (row.id)}
        <li class="flex min-w-0 items-center justify-between gap-3 py-2" data-testid="agent-computer-row">
          <div class="flex min-w-0 flex-col gap-0.5">
            <span class="truncate text-[0.75rem] font-medium text-fg">{row.name}</span>
            <span class="text-[0.6875rem] text-fg-hint">{rowNote(row)}</span>
          </div>
          <ToggleSwitch
            checked={row.enabled}
            disabled={computers.busy}
            ariaLabel={`Agent remote access on ${row.name}`}
            onToggle={() => void computers.toggle(row)}
          />
        </li>
      {/each}
      {#each computers.candidates as entry (entry.id)}
        {@const name = backendDisplayName(entry)}
        <li class="flex min-w-0 items-center justify-between gap-3 py-2" data-testid="agent-computer-row">
          <div class="flex min-w-0 flex-col gap-0.5">
            <span class="truncate text-[0.75rem] font-medium text-fg">{name}</span>
            <span class="text-[0.6875rem] text-fg-hint">
              {admin ? 'Off. Turning it on pairs the two computers for agent commands.' : `Off. Needs full access to ${sourceName} to turn on.`}
            </span>
          </div>
          <ToggleSwitch
            checked={false}
            disabled={computers.busy || !admin}
            ariaLabel={`Agent remote access on ${name}`}
            onToggle={() => void computers.connect(computers.identity(entry.id))}
          />
        </li>
      {/each}
      {#each computers.unpairable as { entry, reason } (entry.id)}
        {@const name = backendDisplayName(entry)}
        <li class="flex min-w-0 items-center justify-between gap-3 py-2" data-testid="agent-computer-row">
          <div class="flex min-w-0 flex-col gap-0.5">
            <span class="truncate text-[0.75rem] font-medium text-fg-muted">{name}</span>
            <span class="text-[0.6875rem] text-fg-hint">
              {reason === 'offline' ? 'Offline. Turn it on once it reconnects.' : `This window does not have full access to ${name}, so it cannot pair them.`}
            </span>
          </div>
          <ToggleSwitch checked={false} disabled ariaLabel={`Agent remote access on ${name}`} onToggle={() => {}} />
        </li>
      {/each}
    </ul>
    {#if computers.busy}<p class="text-xs text-fg-muted" role="status">Saving…</p>{/if}
    {#if empty}
      <p class="text-xs text-fg-muted" data-testid="agent-computers-empty">Connect another computer first, then turn it on here.</p>
    {/if}
  {:else}
    <p class="text-xs text-fg-muted" data-testid="agent-computers-unavailable">
      Unavailable on this connection. Update the app on {sourceName} and connect with permission to run commands.
    </p>
  {/if}
</section>
