// Settings → Updates as one list: this device, the paired computers this
// page can update (`updatableMachines`), and a muted row for every other
// attached computer, under one summary line and Check all. It reads the
// three update stores and owns only the deep link that opened the page on
// one computer's card. Settings-only, so it loads with that page.

import { getAttachedBackends } from './attachedBackends.svelte';
import { apkBuildAdvertised, apkOffer, apkUpdatePhase, checkMainApk, mainApkCheck, installedApk } from './apkUpdate.svelte';
import {
  checkServiceUpdate,
  isServiceUpdateInFlight,
  machineUpdate,
  machineUpdateOffer,
  updatableMachines,
} from './serviceUpdate.svelte';
import { getUpdateState, isDownloadInFlight, runUpdateCheck } from './updates.svelte';
import { openSettingsOverlay } from './settingsOverlay.svelte';
import {
  backendUnreachableSettled,
  getProtocolMismatchFor,
  getTransportStatusFor,
} from './transportStatus.svelte';
import { isNativeShell } from '../native/platform';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { isTerminalConnectionStatus } from '../transport/connectionRefusal';
import { hasScope, scopeGrant } from '../transport/scopes';
import { createStore } from '../utils/store.svelte';

/**
 * Why an attached computer has no card, as its row says it:
 * - `refused`: it refuses this device (a credential or pairing to redo).
 * - `offline`: unreachable for the settle time.
 * - `self-outdated`: the computer runs a newer wire protocol than this app,
 *   so this app must be updated before managing it.
 * - `unavailable`: its build cannot be updated from here, or its status
 *   could not be read.
 * - `admin`: this session's grant there lacks `access:admin`.
 * - `connecting` / `checking`: not answered yet, the connection or the
 *   status read. Neither is a verdict, so neither flashes one.
 */
export type MutedReason = 'refused' | 'offline' | 'self-outdated' | 'unavailable' | 'admin' | 'connecting' | 'checking';

export interface MutedComputer {
  readonly key: BackendKey;
  readonly reason: MutedReason;
}

/**
 * The attached computers Settings → Updates shows without a card, in
 * registry order. The computer a desktop window runs on is left out: the
 * page's own section covers it, as its updater or as the sentence saying
 * this build has none.
 */
export function mutedComputers(): MutedComputer[] {
  const cards = new Set(updatableMachines(getUpdateState().supported));
  const here = !isNativeShell() && hasScope('host');
  const rows: MutedComputer[] = [];
  for (const { id } of getAttachedBackends()) {
    if (cards.has(id) || (here && id === HOME_BACKEND)) continue;
    rows.push({ key: id, reason: mutedReason(id) });
  }
  return rows;
}

// An answer the computer already gave stands through a drop shorter than
// the settle time, so the row does not change under a brief outage.
function mutedReason(key: BackendKey): MutedReason {
  if (isTerminalConnectionStatus(getTransportStatusFor(key).status)) return 'refused';
  if (backendUnreachableSettled(key)) return 'offline';
  if (getProtocolMismatchFor(key)?.compatibility === 'self-outdated') return 'self-outdated';
  const m = machineUpdate(key);
  if (m.status !== null) return 'unavailable';
  if (scopeGrant('access:admin', key) === 'refused') return 'admin';
  if (getTransportStatusFor(key).status !== 'connected') return 'connecting';
  return m.loadError ? 'unavailable' : 'checking';
}

/**
 * The paired computers Check all checks: the cards that offer their own
 * Check for updates. A card mid-update counts, and its check skips itself.
 */
function checkableComputers(): BackendKey[] {
  return updatableMachines(getUpdateState().supported).filter((key) => {
    const m = machineUpdate(key);
    return !m.status?.unavailable && !m.checkUnavailable;
  });
}

function checksMain(): boolean {
  return mainApkCheck() !== 'off' && mainApkCheck() !== 'manual';
}

export function fleetCheckCount(): number {
  return (getUpdateState().supported ? 1 : 0) + checkableComputers().length + (checksMain() ? 1 : 0);
}

/** Whether a check is running on any device Check all reaches. */
export function fleetChecking(): boolean {
  return mainApkCheck() === 'checking' || getUpdateState().phase === 'checking' || checkableComputers().some((key) => machineUpdate(key).checking);
}

/**
 * Check every device at once. Each check keeps its own answer and its own
 * failure on its card, so one computer that fails or hangs never holds back
 * the others. A device mid-update skips its check (the stores guard it).
 */
export async function checkFleet(): Promise<void> {
  const checks = checkableComputers().map((key) => checkServiceUpdate(key));
  if (getUpdateState().supported) checks.push(runUpdateCheck());
  if (checksMain()) checks.push(checkMainApk());
  await Promise.all(checks);
}

type DeviceState = 'current' | 'available' | 'updating' | 'restarting' | 'checking' | 'unknown';

function localState(): DeviceState | null {
  const s = getUpdateState();
  if (!s.supported) return null;
  if (s.phase === 'restarting') return 'restarting';
  if (isDownloadInFlight(s.phase) || s.phase === 'waiting') return 'updating';
  if (s.phase === 'checking') return 'checking';
  if (s.latestVersion !== '') return 'available';
  return s.phase === 'up-to-date' ? 'current' : 'unknown';
}

// The phone is current only when a connected computer advertised an APK
// build and none is newer; without one it cannot know.
function phoneState(): DeviceState | null {
  if (!isNativeShell() || installedApk() === null) return null;
  const phase = apkUpdatePhase();
  if (phase === 'downloading' || phase === 'installing' || phase === 'confirm') return 'updating';
  if (mainApkCheck() === 'checking') return 'checking';
  if (apkOffer() !== null) return 'available';
  return apkBuildAdvertised() && phase === 'idle' ? 'current' : 'unknown';
}

// What the card says, as one word. A host that cannot update (`unavailable`)
// is no device to count.
function computerState(key: BackendKey): DeviceState | null {
  const m = machineUpdate(key);
  const phase = m.status?.phase ?? '';
  if (m.status?.unavailable) return null;
  if (phase === 'requested') return 'restarting';
  if (m.requesting || isServiceUpdateInFlight(phase)) return 'updating';
  if (m.checking) return 'checking';
  if (machineUpdateOffer(key) !== '') return 'available';
  if (phase === 'error' || m.checkError || m.status?.latestVersion) return 'unknown';
  return 'current';
}

/**
 * The one line above the list: an update in progress, then how many are
 * waiting, then how many computers are offline. It claims up to date only
 * when every device it counts said so and no computer is still answering;
 * otherwise it claims nothing.
 */
export function fleetSummary(): string {
  const states: DeviceState[] = [];
  for (const state of [localState(), phoneState(), ...updatableMachines(getUpdateState().supported).map(computerState)]) {
    if (state !== null) states.push(state);
  }
  const rows = mutedComputers();
  const offline = rows.filter((row) => row.reason === 'offline').length;
  const answering = rows.some((row) => row.reason === 'connecting' || row.reason === 'checking');
  const updates = states.filter((state) => state === 'available').length;
  const parts: string[] = [];
  if (states.includes('restarting')) parts.push('Restarting…');
  else if (states.includes('updating')) parts.push('Updating…');
  else if (states.includes('checking')) parts.push('Checking for updates…');
  if (updates > 0) parts.push(updates === 1 ? '1 update available' : `${updates} updates available`);
  else if (parts.length === 0 && !answering && states.length > 0 && states.every((state) => state === 'current')) {
    parts.push(offline > 0 ? 'All connected devices up to date' : states.length === 1 ? 'Up to date' : 'All devices up to date');
  }
  if (offline > 0) parts.push(`${offline} offline`);
  return parts.join(' · ');
}

const store = createStore();
// The computer a Computers row's update pill asked to see, until the
// Updates page takes it on mount.
const requested = store.state<BackendKey | null>(() => null);

/** Opens Settings → Updates on `key`'s card: scrolled into view and ringed. */
export function openComputerUpdates(key: BackendKey): void {
  openSettingsOverlay('updates', key);
  requested.current = key;
}

/**
 * The computer the page was opened for, taken once, so a later visit
 * (or a computer picked elsewhere in Settings) marks none.
 */
export function takeRequestedComputerUpdates(): BackendKey | null {
  const key = requested.current;
  requested.current = null;
  return key;
}
