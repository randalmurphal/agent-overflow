// Updating a paired computer from wherever this page is: a SUPERVISED serve
// host, or a desktop that applies its own updates
// (docs/architecture/serve-mode.md § Updating over the wire;
// docs/specs/app-update.md § Remote request; docs/specs/remote-access.md,
// the W8h2 notes).
//
// One entry PER BACKEND, because the question is per machine: a desktop
// attached to two serve hosts can update either, and the page's own
// backend may itself be a serve host reached through a browser. Keyed by
// registry id, the same key everything else per backend uses; a frame's
// origin is translated once through `backendKeyForOrigin`.
//
// This is NOT the in-app updater (`updates.svelte.ts`). That one is the
// page's own computer, `host`-scoped; this one updates a computer over
// the wire and needs `access:admin`. A desktop runs the same in-app flow
// for both, so where the in-app updater already shows the page's own
// computer, this one leaves it out (`updatableMachines`). A computer that
// answers neither `supervised` nor `remoteUpdatable`, refuses this device, or
// has been unreachable for the settle time is a muted row on that page
// (`fleetUpdates.ts`).
//
// Three things about the flow, all decided by the backend and mirrored
// here rather than re-decided:
//
//   - The status frame is the WHOLE `ServiceUpdateStatus`, on every phase
//     change, and `GetServiceUpdateStatus` answers the same shape. So a
//     late subscriber, a reconnect and a first paint all converge on one
//     read, and this store never merges fields.
//   - After `requested` the backend restarts. Its socket drops, the new
//     process says hello, and that hello is what re-reads the status: the
//     new version reports itself idle with its own `currentVersion`.
//   - `service:update-outcome` is the supervisor's verdict, `committed`,
//     `rolled-back` or `failed`, carrying the `updateId` the request answered. It is
//     kept beside the status so the person who pressed Update is told how
//     it ended, and cleared by the next request. It names TWO versions,
//     because on a rollback the version that booted is not the version that
//     failed. The backend publishes it at most once per settled update, so
//     a machine that has rebooted since one does not re-announce it.
//
// Check for updates runs the backend's release check now and answers the
// status it leaves; the backend also publishes it to every client. A
// release's notes are not in the status: they ride the release listing,
// which loads when the person opens the notes or the version picker, and
// reloads when a status offers a release the loaded listing lacks.

import {
  CheckServiceUpdate,
  GetServiceUpdateStatus,
  ListServiceReleases,
  RequestServiceUpdate,
  type ReleaseSummary,
  type ServiceUpdateStatus,
} from './bindings';
import { wailsEventOn } from './wailsEvents';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import { getAttachedBackends } from './attachedBackends.svelte';
import {
  backendUnreachableSettled,
  getProtocolMismatchFor,
  getTransportHelloFor,
  getTransportStatusFor,
  isProtocolMismatchError,
  onBackendHelloChange,
  onBackendStatusChange,
} from './transportStatus.svelte';
import {
  attachedBackends as registryBackends,
  backendKeyForOrigin,
  withBackendTarget,
  onBackendDetached,
} from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { hasScope } from '../transport/scopes';
import { isScopeRefusal } from '../transport/scopeRefusal';
import { isTerminalConnectionStatus } from '../transport/connectionRefusal';
import { TransportError } from '../transport/wsClient';
import { userFacingError } from '../utils/userFacingError';
import { createStore } from '../utils/store.svelte';
import type { Lifetime } from '../utils/lifetime';

export type { ReleaseSummary, ServiceUpdateStatus };

/** The supervisor's verdict on one update, as `service:update-outcome` spells it. */
export interface ServiceUpdateOutcome {
  updateId: string;
  outcome: 'committed' | 'rolled-back' | 'failed' | string;
  /** What actually booted. On a rollback this is the version that came back. */
  version: string;
  /** What the update was aiming at. On a rollback this is the version that failed. */
  target?: string;
  reason?: string;
}

/** Everything this page knows about updating one machine. */
export interface MachineUpdate {
  /** The last status read or pushed; null until the first read lands. */
  status: ServiceUpdateStatus | null;
  /** A failed read that was not a refusal. Refusals leave `status` null and say nothing. */
  loadError: string;
  /** Request sent, first status frame not yet back. */
  requesting: boolean;
  canceling: boolean;
  /** Close terminals sent, not answered yet. */
  closingTerminals: boolean;
  requestError: string;
  /** A Check for updates is in flight. */
  checking: boolean;
  checkError: string;
  /**
   * The last Check for updates found nothing newer. Cleared by the next
   * check and by a different offer or version.
   */
  checkedUpToDate: boolean;
  /**
   * The machine's version has no manual check. It still checks on its own;
   * cleared when the machine reports a different version.
   */
  checkUnavailable: boolean;
  outcome: ServiceUpdateOutcome | null;
  releases: readonly ReleaseSummary[];
  releasesLoaded: boolean;
  releasesLoading: boolean;
  releasesError: string;
  selectedTag: string;
}

const EMPTY: MachineUpdate = Object.freeze({
  status: null,
  loadError: '',
  requesting: false,
  canceling: false,
  closingTerminals: false,
  requestError: '',
  checking: false,
  checkError: '',
  checkedUpToDate: false,
  checkUnavailable: false,
  outcome: null,
  releases: [],
  releasesLoaded: false,
  releasesLoading: false,
  releasesError: '',
  selectedTag: '',
});

const store = createStore();
const machines = createKeyedSignalRegistry<MachineUpdate>(EMPTY);
store.onReset(() => machines.reset());
const statusReads = store.collection(new Map<BackendKey, symbol>());
// Tracks the last service:update-outcome updateId already surfaced or cleared
// per backend so GetServiceUpdateStatus recovers a missed boot outcome once
// without resurrecting an older verdict after a new update starts.
const seenOutcomeIdByBackend = store.collection(new Map<BackendKey, string>());

function patch(key: BackendKey, changes: Partial<MachineUpdate>): void {
  machines.set(key, { ...machines.get(key), ...changes });
}

/**
 * Change one machine's box: for the Settings-only actions in
 * serviceUpdateActions.ts, which load with the page that runs them.
 */
export function patchMachineUpdate(key: BackendKey, changes: Partial<MachineUpdate>): void {
  patch(key, changes);
}

/** One machine's update state. Reactive on that machine's box alone. */
export function machineUpdate(key: BackendKey): MachineUpdate {
  return machines.get(key);
}

/**
 * Whether this surface can update the computer that answered `status`: a
 * supervised host, or a desktop that applies its own updates. A backend
 * older than `remoteUpdatable` answers only `supervised`.
 */
function remoteUpdatable(status: ServiceUpdateStatus | null): boolean {
  return status !== null && (status.supervised || status.remoteUpdatable === true);
}

/**
 * Whether this surface can update `key` now: it answered as updatable, does
 * not refuse this device, and has not been unreachable for the settle time,
 * so a brief drop moves nothing on the page. A computer mid-update keeps
 * its card through the outage its own restart causes.
 */
function updatableNow(key: BackendKey): boolean {
  if (getProtocolMismatchFor(key)?.compatibility === 'self-outdated') return false;
  const m = machines.get(key);
  if (!remoteUpdatable(m.status)) return false;
  if (m.requesting || isServiceUpdateInFlight(m.status!.phase)) return true;
  return !backendUnreachableSettled(key) && !isTerminalConnectionStatus(getTransportStatusFor(key).status);
}

/**
 * The attached computers this page can update over the wire, home first.
 * What Settings → Updates renders a card for; every other attached
 * computer is a muted row there. `localShowsHome` is whether
 * the in-app updater already shows the page's own computer
 * (`updates.svelte.ts` `supported`); that computer is then left out, so a
 * desktop never lists itself twice, while a phone or a browser lists every
 * paired computer, its home included.
 */
export function updatableMachines(localShowsHome: boolean): BackendKey[] {
  const keys: BackendKey[] = [];
  for (const entry of getAttachedBackends()) {
    if (localShowsHome && entry.id === HOME_BACKEND) continue;
    if (updatableNow(entry.id)) keys.push(entry.id);
  }
  return keys;
}

/**
 * The newer version Settings → Updates offers for `key` over the wire, or
 * '' when it offers none: the computer can be updated from here now and
 * has a release waiting. What a computer's row on Computers offers too, so
 * the row never sends a person to an Updates page without its card.
 */
export function machineUpdateOffer(key: BackendKey): string {
  const status = machines.get(key).status;
  return updatableNow(key) && status!.available ? status!.latestVersion ?? '' : '';
}

/**
 * Whether any computer `updatableMachines(localShowsHome)` lists has a
 * newer release waiting. Drives the badge beside the in-app updater's own
 * answer, which covers the page's own computer when `localShowsHome`.
 */
export function hasPendingServiceUpdate(localShowsHome: boolean): boolean {
  return updatableMachines(localShowsHome).some((key) => machineUpdateOffer(key) !== '');
}

/** The phases between pressing Update and the supervisor's verdict. */
export function isServiceUpdateInFlight(phase: string): boolean {
  return (
    phase === 'resolving' ||
    phase === 'downloading' ||
    phase === 'verifying' ||
    phase === 'staging' ||
    phase === 'waiting' ||
    phase === 'requested'
  );
}

function applyServiceUpdateStatus(key: BackendKey, status: ServiceUpdateStatus): void {
  const outcomeId = status.lastOutcome?.updateId;
  const inFlight = isServiceUpdateInFlight(status.phase);
  if (outcomeId && inFlight) {
    // An update is actively in flight; mark any prior boot's outcome seen so
    // it cannot resurface if this update cancels or errors. Do NOT suppress an
    // idle post-restart status merely because `requesting` was still true
    // (if intermediate pushes were lost, that idle status carries the new
    // boot's verdict; the pre-request outcome ID was already marked seen in
    // `requestServiceUpdate`).
    seenOutcomeIdByBackend.set(key, outcomeId);
  }
  const recoveredOutcome =
    status.lastOutcome
    && outcomeId
    && seenOutcomeIdByBackend.get(key) !== outcomeId
    && !inFlight
      ? status.lastOutcome
      : undefined;
  if (recoveredOutcome) {
    seenOutcomeIdByBackend.set(key, recoveredOutcome.updateId);
  }
  // A machine that now runs another version reads the release list
  // differently (which one is current, which are older), and may have
  // gained the manual check.
  // A different offer is a newer answer than the last check, failed or not.
  const previous = machines.get(key).status;
  const versionChanged = previous !== null && previous.currentVersion !== status.currentVersion;
  const offerChanged = (previous?.latestTag ?? '') !== (status.latestTag ?? '');
  patch(key, {
    status,
    loadError: '',
    requesting: false,
    ...(recoveredOutcome ? { outcome: recoveredOutcome } : {}),
    ...(offerChanged || versionChanged ? { checkError: '', checkedUpToDate: false } : {}),
    ...(versionChanged
      ? { checkUnavailable: false, releases: [], releasesLoaded: false, selectedTag: '' }
      : {}),
  });
  // A listing the person already opened (notes or picker) follows the
  // offer, so neither shows a list from before the release was published.
  const latestTag = status.latestTag ?? '';
  if (offerChanged && latestTag && machines.get(key).releasesLoaded) {
    loadServiceReleaseNotes(key, latestTag);
  }
}

/**
 * Read one machine's status. A PASSIVE load, so it asks before it fires
 * (stores/AGENTS.md): a session without `access:admin` on that backend
 * issues nothing. A backend older than this bundle refuses the call by
 * name, and that is the same silence as an unsupervised host, not an
 * error to show.
 */
export async function loadMachineUpdate(key: BackendKey): Promise<void> {
  if (!hasScope('access:admin', key)) return;
  const request = Symbol();
  statusReads.set(key, request);
  try {
    const status = await withBackendTarget(key, () => GetServiceUpdateStatus());
    if (statusReads.get(key) !== request) return;
    applyServiceUpdateStatus(key, status);
  } catch (err) {
    if (statusReads.get(key) !== request) return;
    if (isScopeRefusal(err) || isProtocolMismatchError(err)) return;
    patch(key, { loadError: userFacingError(err, 'Could not read the update status.') });
  } finally {
    if (statusReads.get(key) === request) statusReads.delete(key);
  }
}

/** The installable releases for one machine's picker. Lazy; read-only. */
export async function loadServiceReleases(key: BackendKey): Promise<void> {
  const current = machines.get(key);
  if (current.releasesLoading) return;
  patch(key, { releasesLoading: true, releasesError: '' });
  try {
    const releases = await withBackendTarget(key, () => ListServiceReleases());
    const kept = releases.some((r) => r.tag === machines.get(key).selectedTag);
    patch(key, {
      releases,
      releasesLoaded: true,
      releasesLoading: false,
      // Default to the latest stable; keep a deliberate pick that is still listed.
      selectedTag: kept
        ? machines.get(key).selectedTag
        : (releases.find((r) => r.isLatest)?.tag ?? releases[0]?.tag ?? ''),
    });
  } catch (err) {
    patch(key, {
      releasesLoading: false,
      releasesError: userFacingError(err, 'Could not load available versions.'),
    });
  }
}

/**
 * Make sure the listing holds `tag`, for its release notes: loads it when
 * it was never loaded, or when it was loaded before `tag` was published.
 */
export function loadServiceReleaseNotes(key: BackendKey, tag: string): void {
  const m = machines.get(key);
  if (m.releasesLoading || (m.releasesLoaded && m.releases.some((r) => r.tag === tag))) return;
  void loadServiceReleases(key);
}

/**
 * Run the machine's release check now (Check for updates). The answer is
 * the status the check leaves; the frames it publishes reach every client.
 * Not while an update is in flight: the offer it could change is not one
 * the person can act on until that update ends.
 */
export async function checkServiceUpdate(key: BackendKey): Promise<void> {
  const m = machines.get(key);
  if (m.checking || m.requesting || isServiceUpdateInFlight(m.status?.phase ?? '')) return;
  patch(key, { checking: true, checkError: '', checkedUpToDate: false });
  const request = Symbol();
  statusReads.set(key, request);
  try {
    const status = await withBackendTarget(key, () => CheckServiceUpdate());
    // A frame or a newer read that landed meanwhile is at least as new.
    if (statusReads.get(key) === request) applyServiceUpdateStatus(key, status);
    patch(key, { checkedUpToDate: (machines.get(key).status?.latestVersion ?? '') === '' });
  } catch (err) {
    // v0.0.19..v0.0.22 supervised hosts predate on-demand CheckServiceUpdate on the update bridge.
    //ao:compat-expire v0.1.2
    if (err instanceof TransportError && err.code === 'method_not_found') {
      patch(key, { checkUnavailable: true });
      return;
    }
    patch(key, { checkError: userFacingError(err, 'Could not check for updates.') });
  } finally {
    if (statusReads.get(key) === request) statusReads.delete(key);
    patch(key, { checking: false });
  }
}

/**
 * Ask one machine's supervisor to install a release. The backend does the
 * whole flow and reports each phase on `service:update-status`; this only
 * sends the request and shows a refusal. Step-up is collected by the
 * dispatch interception when the backend asks for it, never here.
 */
export async function requestServiceUpdate(key: BackendKey, tag: string): Promise<void> {
  const m = machines.get(key);
  if (m.requesting || isServiceUpdateInFlight(m.status?.phase ?? '')) return;
  const lastOutcomeId = m.outcome?.updateId || m.status?.lastOutcome?.updateId;
  if (lastOutcomeId) seenOutcomeIdByBackend.set(key, lastOutcomeId);
  patch(key, { requesting: true, requestError: '', outcome: null });
  try {
    await withBackendTarget(key, () => RequestServiceUpdate(tag));
  } catch (err) {
    patch(key, {
      requesting: false,
      requestError: userFacingError(err, 'Could not start the update.'),
    });
  }
}

// The subscriptions initServiceUpdates holds until stopServiceUpdates.
const subscriptions = store.value<Lifetime | null>(() => null);

/**
 * Subscribe to both channels and read every attached machine's status on
 * its hello, now and on every reconnect. Idempotent; answers a teardown.
 */
export function initServiceUpdates(): () => void {
  if (subscriptions.current !== null) return stopServiceUpdates;
  const life = store.lifetime.child();
  subscriptions.current = life;
  const scheduled = new Set<BackendKey>();
  let stopped = false;
  life.add(() => {
    stopped = true;
    scheduled.clear();
    statusReads.clear();
  });
  const schedule = (key: BackendKey) => {
    if (scheduled.has(key)) return;
    scheduled.add(key);
    queueMicrotask(() => {
      if (stopped || !scheduled.delete(key)) return;
      void loadMachineUpdate(key);
    });
  };
  life.add(wailsEventOn('service:update-status', (status, origin) => {
    const key = backendKeyForOrigin(origin.backendId);
    statusReads.delete(key);
    applyServiceUpdateStatus(key, status);
  }));
  life.add(wailsEventOn('service:update-outcome', (outcome, origin) => {
    const key = backendKeyForOrigin(origin.backendId);
    if (outcome.updateId) seenOutcomeIdByBackend.set(key, outcome.updateId);
    patch(key, { outcome });
  }));
  life.add(onBackendHelloChange((key, hello) => {
    if (hello !== null) {
      if (getProtocolMismatchFor(key)?.compatibility === 'self-outdated') {
        // The peer now speaks a newer wire protocol; even bridge RPCs are
        // blocked locally, so drop any stale pre-upgrade update status.
        statusReads.delete(key);
        scheduled.delete(key);
        patch(key, { status: null, loadError: '', requesting: false });
        return;
      }
      schedule(key);
      return;
    }
    // A null hello is a dropped socket OR a detached backend. Only the
    // second forgets: a machine mid-restart keeps its `requested` status
    // so the card can say what it is waiting for.
    statusReads.delete(key);
    scheduled.delete(key);
    if (!registryBackends().some((b) => b.id === key)) {
      machines.drop(key);
      seenOutcomeIdByBackend.delete(key);
    }
  }));
  life.add(onBackendStatusChange((key, status) => {
    if (status.status === 'connected' && getTransportHelloFor(key)) schedule(key);
    else { statusReads.delete(key); scheduled.delete(key); }
  }));
  life.add(onBackendDetached(({ backendId }) => {
    statusReads.delete(backendId);
    scheduled.delete(backendId);
    seenOutcomeIdByBackend.delete(backendId);
    machines.drop(backendId);
  }));
  return stopServiceUpdates;
}

export function stopServiceUpdates(): void {
  subscriptions.current?.dispose();
  subscriptions.current = null;
}
