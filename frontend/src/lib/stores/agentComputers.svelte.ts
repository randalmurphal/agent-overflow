// One mounted settings controller, pinned to its originating computer.
// It owns reads, mutations, and the subscription; the component owns its form.
import { onDestroy, untrack } from 'svelte';
import { attachedBackendEntry, getAttachedBackends, backendReachable } from './attachedBackends.svelte';
import { withBackendTarget, backendKeyForOrigin } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { getTransportHelloFor, getTransportStatusFor } from './transportStatus.svelte';
import { wailsEventOn } from './wailsEvents';
import { hasScope as computerHasScope } from '../transport/scopes';
import { ListAgentComputers, SetAgentComputerEnabled, PairAgentComputer, MintDevicePairing, DevicePairingStatus, ConfirmDevicePairing, CancelDevicePairing } from './bindings';
import type { AgentComputer } from '../../../bindings/agent-overflow/internal/app/models';
import { errString } from '../utils/errors';
import { ignoreRejection } from '../utils/ignoreFailure';
import { pairingAlreadyAllowed } from './pairingTurns';
import { accessLostText } from './pairingProgress';

export function createAgentComputers(backend: BackendKey) {
  const call = <T>(issue: () => PromiseLike<T>) => withBackendTarget(backend, issue);
  const hasScope = (scope: Parameters<typeof computerHasScope>[0]) => computerHasScope(scope, backend);
  let rows = $state.raw<AgentComputer[]>([]);
  let error = $state('');
  let loadError = $state('');
  let busy = $state(false);
  let loaded = $state(false);
  let repair = $state('');
  let revision = 0;
  const capable = () => getTransportHelloFor(backend)?.capabilities?.includes('commands.remote.v1') ?? false;
  // A computer that has not said hello this session (offline since start)
  // still carries the identity it was paired under on its entry.
  const identity = (key: string) => getTransportHelloFor(key)?.backendId || attachedBackendEntry(key)?.backendId || key;
  const destinationAvailable = (entry: ReturnType<typeof getAttachedBackends>[number]) => entry.id !== backend && backendReachable(entry.id) && computerHasScope('access:admin', entry.id);
  // Until the list answers, every attached computer would read as one to
  // pair: none is offered before it has.
  let others = $derived(loaded ? getAttachedBackends().filter((entry) => entry.id !== backend && !rows.some((row) => row.id === identity(entry.id))) : []);
  let destinations = $derived(getAttachedBackends().filter(destinationAvailable));
  let candidates = $derived(others.filter(destinationAvailable));
  // Attached computers this window cannot pair right now, and why: a row
  // says so instead of the computer being absent from the list.
  let unpairable = $derived(others.filter((entry) => !destinationAvailable(entry)).map((entry) => ({
    entry,
    reason: !backendReachable(entry.id) ? 'offline' as const : 'no-admin' as const,
  })));

  async function load(): Promise<void> {
    const request = ++revision;
    try { const next = await call(ListAgentComputers); if (request === revision) { rows = next; loaded = true; loadError = ''; } }
    catch (err) { if (request === revision) loadError = errString(err); }
  }
  let connected = $derived(getTransportStatusFor(backend).status === 'connected');
  $effect(() => { if (connected && capable() && hasScope('terminal:operate')) void untrack(load); });
  $effect(() => {
    if (!capable() || !hasScope('terminal:operate')) return;
    return wailsEventOn('agent-computers:changed', (_, origin) => {
      if (backendKeyForOrigin(origin.backendId) === backend) void load();
    });
  });
  onDestroy(() => { revision++; });

  async function toggle(row: AgentComputer): Promise<void> {
    if (busy) return;
    busy = true; error = ''; loadError = ''; repair = '';
    try { await call(() => SetAgentComputerEnabled(row.id, !row.enabled)); await load(); }
    catch (err) {
      error = errString(err);
      // A saved profile can still need confirmation or a new pairing. Offer
      // explicit repair on its row's failure, without duplicating every
      // disabled computer in the add selector or silently replacing trust.
      if (!row.enabled) repair = row.id;
    }
    finally { busy = false; }
  }

  async function connect(target: string): Promise<boolean> {
    const destination = destinations.find((entry) => identity(entry.id) === target);
    if (!destination || busy || rows.some((row) => row.id === target && row.enabled)) return false;
    const destinationKey = destination.id;
    const destinationID = identity(destinationKey);
    busy = true; error = ''; loadError = ''; repair = '';
    let invitation: string | null = null;
    let confirmed = false;
    try {
      const invite = await withBackendTarget(destinationKey, () => MintDevicePairing('desktop', 'full'));
      invitation = invite.linkId;
      const peer = await call(() => PairAgentComputer(invite.url));
      const status = await withBackendTarget(destinationKey, () => DevicePairingStatus(invite.linkId));
      // A pairing that lost its access says how to pair again, never only
      // that it could not be verified.
      if (status.state === 'accessEnded' || status.state === 'deviceRemoved') throw new Error(accessLostText(status.state, 'This computer', 'Connect again'));
      if (peer.id !== destinationID || !status.verificationNumber || peer.verificationNumber !== status.verificationNumber) throw new Error('The computer pairing could not be verified. Try again.');
      try { await withBackendTarget(destinationKey, () => ConfirmDevicePairing(invite.linkId)); }
      catch (err) {
        // The operator allowed this invitation on the destination first,
        // after this comparison matched: the pairing stands.
        if (!pairingAlreadyAllowed(err)) throw err;
      }
      confirmed = true;
      await call(() => SetAgentComputerEnabled(peer.id, true));
      await load(); return true;
    } catch (err) {
      // A confirmed pairing already exists on the backend: reload so its
      // row appears, with the toggle as the retry. Offering the pairing
      // again would mint a second one. Background refreshes must preserve
      // the mutation failure until the user retries.
      if (confirmed) await load(); else repair = target;
      error = errString(err);
      return false;
    }
    finally {
      if (invitation && !confirmed) {
        await ignoreRejection(() => withBackendTarget(destinationKey, () => CancelDevicePairing(invitation!)), 'best-effort');
      }
      busy = false;
    }
  }

  return {
    get rows() { return rows; },
    get error() { return error || loadError; },
    get busy() { return busy; },
    get loaded() { return loaded; },
    get candidates() { return candidates; },
    get unpairable() { return unpairable; },
    get repairTarget() { return destinations.some((entry) => identity(entry.id) === repair) ? repair : ''; },
    capable, identity, load: async () => { error = ''; await load(); }, toggle, connect,
  };
}
