<script lang="ts">
  // One paired computer's connection details: every address this page knows
  // for it, the one in use, and each one's last check. The list is read
  // when the disclosure opens, again while open whenever the computer
  // connects (a repaired address, a recovery: the address in use moves then),
  // and answered by Check now; no store holds it. Self-contained (a
  // `backend` prop) so another page can mount it as is.
  //
  // A phone checks with its own record (transport/computerRoutes.ts); a
  // desktop asks its local process, which holds the pairing
  // (CheckBackendRoutes). Neither changes the pairing, its credential, the
  // saved addresses or which computer owns a thread.
  import { untrack } from 'svelte';
  import type { BackendKey } from '../../transport/backendKey';
  import type { ComputerRouteStatus } from '../../transport/computerRoute';
  import { checkComputerConnection, computerConnectionRoutes } from '../../stores/computerConnections';
  import { computerConnectionDetailsAvailable } from '../../stores/computerConnectionDetails';
  import {
    requestedComputerConnectionDetails,
    takeRequestedComputerConnectionDetails,
  } from '../../stores/settingsOverlay.svelte';
  import { backendReachable } from '../../stores/attachedBackends.svelte';
  import { addToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { formatTimeWithDate } from '../../utils/format';
  import Button from '../primitives/Button.svelte';
  import CopyButton from '../primitives/CopyButton.svelte';
  import { DISCLOSURE_SUMMARY_CLASS } from './styles';

  let { backend, check = false, onChecked }: {
    backend: BackendKey;
    /** Open the details and run Check now, as the collapsed row's Check now asked. */
    check?: boolean;
    /** The check `check` asked for has started: the asker clears it. */
    onChecked?: () => void;
  } = $props();
  let expanded = $state(false);
  let routes = $state.raw<readonly ComputerRouteStatus[]>([]);
  let loaded = $state(false);
  let loading = false;
  let checking = $state(false);
  let error = $state('');

  const KIND_LABELS: Readonly<Record<string, string>> = { tailnet: 'Tailscale', lan: 'Local network', address: 'Address' };
  const OUTCOME_LABELS: Readonly<Record<string, string>> = {
    ok: 'Reachable',
    timeout: 'Timed out',
    'pin-mismatch': 'Certificate changed',
    'different-computer': 'Different computer',
    'http-status': 'HTTP error',
    starting: 'Starting',
    unreachable: 'Unreachable',
  };

  function kindLabel(route: ComputerRouteStatus): string {
    return KIND_LABELS[route.kind] ?? 'Address';
  }

  function outcomeLabel(route: ComputerRouteStatus): string {
    if (!route.outcome) return 'Not checked yet';
    if (route.outcome === 'http-status' && route.detail) return route.detail;
    return OUTCOME_LABELS[route.outcome] ?? 'Unreachable';
  }

  function checkedLabel(at: number): string {
    return ` · checked ${formatTimeWithDate(at)}`;
  }

  function outcomeClass(route: ComputerRouteStatus): string {
    if (!route.outcome) return 'text-fg-hint';
    if (route.outcome === 'ok') return 'text-success';
    if (route.outcome === 'starting') return 'text-fg-muted';
    return 'text-warning';
  }

  async function load(): Promise<void> {
    if (loading) return;
    loading = true;
    error = '';
    try {
      routes = await computerConnectionRoutes(backend);
      loaded = true;
    } catch (cause) {
      error = errString(cause);
    } finally {
      loading = false;
    }
  }

  async function checkNow(): Promise<void> {
    if (checking) return;
    checking = true;
    error = '';
    try {
      routes = await checkComputerConnection(backend);
      loaded = true;
    } catch (cause) {
      error = errString(cause);
    } finally {
      checking = false;
    }
  }

  function onToggle(event: Event & { currentTarget: EventTarget & HTMLDetailsElement }): void {
    expanded = event.currentTarget.open;
    if (expanded && !checking) void load();
  }

  // A reconnect is when the address in use moves: reread an open list then.
  $effect(() => {
    if (expanded && backendReachable(backend)) untrack(() => { void load(); });
  });

  // The offline strip's Connection details asks for this computer's: open
  // them, load them and bring them into view, once. Only the request and
  // `check` are tracked, so nothing the load reads runs this again.
  function reveal(node: HTMLDetailsElement): void {
    const requested = requestedComputerConnectionDetails() === backend;
    if (!requested && !check) return;
    untrack(() => {
      if (requested) takeRequestedComputerConnectionDetails();
      node.open = true;
      expanded = true;
      if (check) {
        void checkNow();
        onChecked?.();
      } else {
        void load();
      }
      node.scrollIntoView({ block: 'nearest' });
    });
  }
</script>

{#if computerConnectionDetailsAvailable(backend)}
  <details
    class="mt-2 text-[0.71875rem] text-fg-muted"
    ontoggle={onToggle}
    data-testid="computer-connection"
    {@attach reveal}
  >
    <summary class={DISCLOSURE_SUMMARY_CLASS}>Connection details</summary>
    <div class="mt-2 flex flex-col gap-2">
      {#if error}<p role="alert" class="break-words text-error">{error}</p>{/if}
      {#if loaded && routes.length === 0}<p>No addresses are known for this computer.</p>{/if}
      {#if routes.length}
        <ul class="flex flex-col gap-1.5" aria-label="Addresses">
          {#each routes as route (route.endpoint)}
            <li class="min-w-0 rounded-md border border-border-subtle px-2.5 py-2" data-testid="computer-route">
              <div class="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1">
                <span class="font-medium text-fg">{kindLabel(route)}</span>
                {#if route.original}<span class="text-fg-hint">Paired address</span>{/if}
                {#if route.inUse}
                  <span class="rounded-full bg-accent/10 px-1.5 py-0.5 text-[0.625rem] font-medium text-accent" data-testid="computer-route-in-use">In use</span>
                {/if}
              </div>
              <div class="mt-0.5 flex min-w-0 items-start gap-1">
                <code class="min-w-0 select-all font-mono [overflow-wrap:anywhere]">{route.endpoint}</code>
                <CopyButton text={route.endpoint} label="Copy address" size="xs" iconSize={12} onError={() => addToast('error', 'Failed to copy')} />
              </div>
              <p class="mt-0.5 {outcomeClass(route)}" data-testid="computer-route-outcome">
                {outcomeLabel(route)}{#if route.checkedAtMs}<span class="text-fg-hint">{checkedLabel(route.checkedAtMs)}</span>{/if}
              </p>
              {#if route.outcome === 'unreachable' && route.detail}
                <p class="mt-0.5 break-words text-fg-hint">{route.detail}</p>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
      <div>
        <Button variant="secondary" size="xs" disabled={checking} onclick={() => void checkNow()}>
          {checking ? 'Checking…' : 'Check now'}
        </Button>
      </div>
    </div>
  </details>
{/if}
