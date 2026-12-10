// The other machines this installation is attached to, as
// Settings → Devices → Computers manages them.
//
// One store owns the three profile RPCs (`ListBackends`, `AddBackend`,
// `RemoveBackend`) and the `backend:attach` reaction,
// because they share one fact: the list the local backend holds. A section
// calling `AddBackend` itself would show a verification number the
// confirmation event has no way to retire, and a removal made anywhere
// else would leave the transport registry holding a socket to a profile
// that no longer exists.
//
// THE REGISTRY IS THE LIST. This store keeps no mirror of the rows: every
// `ListBackends` answer is published wholesale into
// `publishManifestBackends`, which is the transport registry's source, and
// the section renders the registry's entries — the same list the machine
// picker and the sidebar read, on both realizations. What the descriptor
// has no field for (`lastReachedMs` and the two sync errors) lives in the
// side map below, keyed by the same id.
//
// All three RPCs are `host`-scoped and `home`-routed
// (internal/app/app_backends.go): they act on THIS machine's profile
// directory, never on an attached one. A standalone frontend owns these
// operations locally. A legacy relay or paired browser cannot administer
// its upstream profiles; the passive load asks `hasScope('host')` before
// it fires (stores/AGENTS.md, the passive-load rule).
//
// Pairing is two RPCs apart in time: `AddBackend` returns the verification
// number at once and the owner of the far machine confirms it minutes
// later, which arrives as one `backend:attach` frame. On success the
// registry learns the new door immediately (`publishAttachedBackend`)
// rather than at the next manifest fetch, so the machine picker and the
// unified sidebar fill without a reload.

import {
  AddBackend,
  ListBackends,
  RemoveBackend,
  type AttachedBackend,
} from './bindings';
import { hasScope } from '../transport/scopes';
import type { ComputerRouteStatus } from '../transport/computerRoute';
import { remoteAccessAvailable } from '../transport/buildVariant';
import { backendById, detachBackend } from '../transport/backends';
import { purgeClientState } from '../transport/clientPurge';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { addErrorToast, addToast } from './toast.svelte';
import { errString } from '../utils/errors';
import { offerComputerSetup } from './computerSetup.svelte';
import { settingsBreadcrumb } from './settingsSections';
import { createSnapshotStream } from './snapshotStream';
import {
  descriptorForAttachedId,
  publishAttachedBackend,
  publishDetachedBackend,
  publishManifestBackends,
  manifestBackendDescriptors,
} from '../transport/manifestBackends';
import { createStore } from '../utils/store.svelte';
import type { BACKEND_REMOVAL_REASONS, BACKEND_SET_ACTIONS } from '../generated/storeConstants';

/** What the `backend:attach` channel carries (internal/app BackendAttachOutcome). */
export interface BackendAttachEvent {
  id: string;
  attached: boolean;
  error?: string;
}

/**
 * What the `backend:set-changed` channel carries
 * (internal/attachedbackends SetChange, emitted by both the desktop with
 * a backend and the frontend-only one): every mutation of the set that is
 * not a pairing ceremony ending. The action and reason unions are
 * generated from the Go SetAction and RemovalReason constants.
 */
export interface BackendSetChangeEvent {
  action: (typeof BACKEND_SET_ACTIONS)[number];
  id: string;
  nickname?: string;
  /**
   * Who ended a `removed` machine's pairing. Absent when this installation
   * forgot it — the page asked, so there is nothing to explain — and
   * `ended-by-computer` when the far machine refused this device's renewal
   * with a verdict that ends the session, which is the one removal nobody
   * here asked for and the one that gets a toast.
   */
  reason?: (typeof BACKEND_REMOVAL_REASONS)[number];
}

/** A pairing this page started and is waiting on. */
export interface PendingAttachment {
  id: string;
  name: string;
  endpoint: string;
  verificationNumber: string;
}

/** The per-machine facts `ListBackends` carries that the registry's
 *  descriptor has no field for. */
export interface SystemStatus {
  lastReachedMs: number;
  deviceNameSyncError: string;
  ownDeviceSyncError: string;
  /** Every known address, the one in use marked, with this host's last
   *  check of each (Settings → connection details). */
  routes: readonly ComputerRouteStatus[];
}

const store = createStore();
const statuses = store.raw<ReadonlyMap<string, SystemStatus>>(() => new Map());
const loaded = store.state(() => false);
const pending = store.raw<readonly PendingAttachment[]>(() => []);
const loadInFlight = store.value<Promise<void> | null>(() => null);
// Replaced by every mutation of the set, so a read begun before one
// re-reads instead of publishing its stale answer.
const revision = store.value(() => ({}));

/** The status fields the last load recorded for one machine. */
export function systemStatus(id: string): SystemStatus | undefined {
  return statuses.current.get(id);
}

/** Whether a load has completed since boot (or the last reset). */
export function systemsLoaded(): boolean {
  return loaded.current;
}

/** Pairings started from this page that the far owner has not confirmed. */
export function getPendingAttachments(): readonly PendingAttachment[] {
  return pending.current;
}

/**
 * Load the list. A passive caller (a section mount) gets its empty answer
 * without an RPC when this session cannot hold `host`, or when this build
 * has no remote access and so no other computers to list.
 */
export function loadSystems(): Promise<void> {
  if (!hasScope('host') || !remoteAccessAvailable()) return Promise.resolve();
  if (loadInFlight.current) return loadInFlight.current;
  // A read that outlives a reset ends there: what it would publish, re-read
  // or clear belongs to the store after the reset.
  const signal = store.lifetime.signal;
  loadInFlight.current = (async () => {
    try {
      // A response started before a removal/rename cannot bring its old
      // profile back: the guard covers the PUBLISH, which is the list's
      // one owner. Re-read the authoritative set when a mutation raced it.
      for (;;) {
        const before = revision.current;
        const rows = await ListBackends();
        if (signal.aborted) return;
        if (before !== revision.current) continue;
        publishSystems(rows);
        break;
      }
      loaded.current = true;
    } finally {
      if (!signal.aborted) loadInFlight.current = null;
    }
  })();
  return loadInFlight.current;
}

/**
 * Publish one authoritative answer: the descriptors into the registry's
 * source, the rest into the side map. Synchronous on purpose — the
 * revision guard above covers everything here, so an older in-flight read
 * can never erase a repaired set.
 */
function publishSystems(rows: readonly AttachedBackend[]): void {
  const ids = new Set(rows.map((row) => row.id));
  for (const removed of manifestBackendDescriptors()) {
    if (!ids.has(removed.id)) { detachBackend(removed.id); purgeClientState(removed.id); }
  }
  publishManifestBackends(rows.map((row) =>
    descriptorForAttachedId(row.id, systemLabel(row), '', row.nickname ?? '', row.backendId)));
  statuses.current = new Map(rows.map((row) => [row.id, {
    lastReachedMs: row.lastReachedMs ?? 0,
    deviceNameSyncError: row.deviceNameSyncError ?? '',
    ownDeviceSyncError: row.ownDeviceSyncError ?? '',
    routes: row.routes ?? [],
  }]));
}

/**
 * Start a pairing. Resolves with the verification number to show; the
 * outcome arrives later on `backend:attach`.
 */
export async function addSystem(pairingLink: string): Promise<PendingAttachment> {
  let row!: PendingAttachment;
  await attachOutcomes.claim(null, () => AddBackend(pairingLink), (attachment) => {
    revision.current = {};
    row = {
      id: attachment.id,
      name: attachment.name,
      endpoint: attachment.endpoint,
      verificationNumber: attachment.verificationNumber,
    };
    pending.current = [...pending.current.filter((p) => p.id !== row.id), row];
  });
  return row;
}

/**
 * Forget one computer. `abandon` confirms the agent thread requests this
 * computer still has open there: without it the host refuses and names
 * them, and the caller re-asks with it once the person has agreed.
 */
export async function removeSystem(id: string, abandon = false): Promise<void> {
  await RemoveBackend(id, abandon);
  forgetSystem(id);
}

/**
 * Everything a removal does to THIS page, with no RPC. The chokepoint the
 * acting page and every other page on this host both go through, so a
 * removal made in one window cannot leave another one holding a socket to a
 * profile that no longer exists.
 *
 * Idempotent: the acting page runs it and then receives its own echo. The
 * filters no-op, the transport calls are already-detached no-ops, and
 * `purgeClientState` is a deletion of state that is by then gone.
 */
function forgetSystem(id: string): void {
  revision.current = {};
  pending.current = pending.current.filter((p) => p.id !== id);
  if (statuses.current.has(id)) {
    const next = new Map(statuses.current);
    next.delete(id);
    statuses.current = next;
  }
  // Both: the manifest list forgets it so the next sync does not re-open
  // it, and the socket closes now rather than at that sync.
  publishDetachedBackend(id);
  detachBackend(id);
  // And what that machine stored on this device. The desktop's removal
  // door is this one rather than `detachAttachedBackend` (the profile
  // lives in the local Go process, not in a client session slot), so the
  // purge has to be stated here too or a detach from Settings leaves the
  // replica a detach from a phone removes.
  purgeClientState(id);
}

/**
 * `backend:set-changed` — a removal or a rename, made by any page on this
 * host. Called by events.ts.
 *
 * Its own channel rather than a second meaning on `backend:attach`: that one
 * answers "how did the pairing I started end" and retires a pending row,
 * which a rename must not do.
 *
 * Origin is checked for the same reason `applyBackendAttach` checks it — the
 * event hub subscribes every attached backend, the channel is loopback-only
 * rather than home-only, and these RPCs act on THIS machine's profile
 * directory. Another backend's frame names an id in its own profile
 * directory, which would drop the wrong row here.
 */
export function applyBackendSetChange(
  evt: BackendSetChangeEvent | { action: string; id: string; nickname?: string; reason?: string },
  origin: BackendKey = HOME_BACKEND,
): void {
  if (origin !== HOME_BACKEND || !evt) return;
  if (evt.action === 'membership') {
    revision.current = {};
    void loadSystems().catch((err) => addErrorToast(`Could not refresh device connections: ${errString(err)}`, err));
    return;
  }
  if (!evt.id) return;
  if (evt.action === 'reachable') {
    backendById(evt.id)?.client.notifyBackendReachable();
    return;
  }
  if (evt.action === 'removed') {
    // The label is read BEFORE the row goes: after forgetSystem there is
    // nothing left on this side that knows what the machine was called.
    if (evt.reason === 'ended-by-computer') {
      addToast('warning', `${removedSystemLabel(evt.id)} ended this computer's access. Pair again from ${settingsBreadcrumb('systems')}.`);
    }
    forgetSystem(evt.id);
    return;
  }
  // A rename and a device-name-sync change both land in fields only the
  // authoritative list holds — the folded label, the sync errors — so both
  // re-read it. The bumped revision keeps an older in-flight read from
  // publishing the superseded answer over the fresh one.
  if (evt.action === 'renamed' || evt.action === 'device-name-sync') {
    revision.current = {};
    void loadSystems().catch((err) => addErrorToast(`Could not refresh device connections: ${errString(err)}`, err));
  }
}

/** The name a person sees for a system: their nickname, else the machine's own. */
export function systemLabel(system: Pick<AttachedBackend, 'name' | 'nickname' | 'id'>): string {
  return system.nickname || system.name || system.id;
}

/**
 * The label for a machine that is about to be forgotten: the transport
 * registry's entry (every page on this host carries every attached door,
 * whether or not Settings ever opened), else the id. The entry's `name`
 * already folds the profile nickname in, because `publishSystems` writes
 * it through `systemLabel`.
 */
function removedSystemLabel(id: string): string {
  const entry = backendById(id);
  return entry?.nickname || entry?.name || id;
}

// The host starts a pairing's confirmation wait before AddBackend answers,
// and the transport writes events queued for this connection ahead of the
// reply, so a wait that ends at once reports before the pending row exists.
// A pairing's start holds the outcomes (every id: the id is the answer) and
// they settle after the row is added.
const attachOutcomes = createSnapshotStream<BackendAttachEvent>({
  name: 'systems',
  applyFrame: (_id, evt) => settleAttachment(evt),
});
store.onReset(() => attachOutcomes.reset());

/**
 * `backend:attach` — how one pairing ended. Called by events.ts. Retires
 * the pending row either way and says how it went; on success the
 * transport learns the door now and the list is re-read so the new row
 * carries what pairing wrote.
 *
 * **Only home's frame counts, and `origin` is how that is decided here
 * rather than trusted upstream.** The event hub subscribes every attached
 * backend (`transport/backends.ts`'s `subscribeEveryBackend`), so this
 * handler is reachable from a machine that is not the one whose profile
 * directory these RPCs act on. The Go channel is loopback-only and
 * host-scoped, which excludes a network peer but not a backend that is
 * itself on this box, and the descriptor built below names THIS machine's
 * proxy path (`/ws/backend/<id>`), so another backend's frame would
 * register a door home does not serve and leave a socket that can never
 * open.
 */
export function applyBackendAttach(evt: BackendAttachEvent, origin: BackendKey = HOME_BACKEND): void {
  if (origin !== HOME_BACKEND) return;
  attachOutcomes.push(evt.id, evt);
}

function settleAttachment(evt: BackendAttachEvent): void {
  const row = pending.current.find((p) => p.id === evt.id);
  pending.current = pending.current.filter((p) => p.id !== evt.id);
  const name = row?.name ?? evt.id;
  if (evt.attached) {
    // Another window's result (or a delayed result after removal) is only
    // an invitation to refresh. The current profile set decides membership.
    // The profile id IS the machine's UUID (attachedbackends.Attachment.ID
    // is the link's backend id), so the entry answers to it at once.
    if (row) publishAttachedBackend(descriptorForAttachedId(evt.id, name, '', '', evt.id));
    if (hasScope('host')) void loadSystems().catch((err) => addErrorToast(errString(err), err));
    // A pairing this page did not start (another window's, or an SSH
    // setup whose dialog says it connected) is only a refresh here.
    if (row) {
      addToast('success', `Attached ${name}`);
      offerComputerSetup(evt.id);
    }
    return;
  }
  // A failure for a row this page no longer holds is not this page's to
  // report: it cancelled the pairing (RemoveBackend ends the wait, which
  // arrives here as a refusal), or another window started it and will hear
  // the answer itself.
  if (!row) return;
  addToast('error', `Could not attach ${name}: ${evt.error || 'the pairing was not confirmed'}`);
}
