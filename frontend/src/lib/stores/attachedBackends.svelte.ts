// The attached-backend list, as the UI reads it.
//
// `transport/backends.ts` holds the registry and keeps it a plain array:
// it is walked on the RPC fan-out path, and a reactive proxy there would
// put a signal read on every call. This module is the mirror the UI
// renders from — the composer's machine picker (wave 7c), Settings →
// Systems, the per-backend reachability the sidebar dims rows on — and it
// wakes only on attach and detach, which happen when somebody adds or
// removes a machine.
//
// Same split as the transport status store beside it, and for the same
// reason: the transport owns the fact, `stores/` owns the rune.

import { untrack } from 'svelte';
import {
  attachedBackends as registryBackends,
  backendById,
  onBackendsChanged,
  type BackendEntry,
} from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { installComputerNamer } from '../transport/disconnectWording';
import { isHostWindow } from '../transport/pageHost';
import { getBackendIdentity, onBackendIdentity } from '../transport/backendIdentity';
import { rememberedIdentity } from '../transport/rememberedIdentity';
import { projectBackend } from '../transport/entityIndex';
import { threadClaimant, threadOwner } from '../transport/threadOwner';
import { hasScope } from '../transport/scopes';
import { relativeTime } from '../utils/format';
import { backendUnreachableSettled, getTransportStatusFor } from './transportStatus.svelte';
import { onFrontendValueChanged, readFrontendValue, writeFrontendValue } from './frontendStorage';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import { createStore } from '../utils/store.svelte';

const NICKNAMES_KEY = 'computer-nicknames';
const MAX_NICKNAMES = 128;
function readNicknames(): ReadonlyMap<string, string> {
  const raw = readFrontendValue(NICKNAMES_KEY);
  if (!Array.isArray(raw)) return new Map();
  return new Map(raw.slice(-MAX_NICKNAMES).filter((row): row is [string, string] =>
    Array.isArray(row) && row.length === 2 && typeof row[0] === 'string' && row[0].length > 0 && row[0].length <= 128
    && typeof row[1] === 'string' && row[1].trim().length > 0 && row[1].length <= 80));
}
const store = createStore();
const nicknames = store.raw(readNicknames);
onFrontendValueChanged(NICKNAMES_KEY, () => { nicknames.current = readNicknames(); });
// Each attached computer's stable ID and live name, by key, so a reader of
// one computer's identity wakes only when that computer's identity changes.
// The transport holds both as plain values.
const computerIds = createKeyedSignalRegistry<string>('');
const liveNames = createKeyedSignalRegistry<string>('');
function syncIdentity(key: BackendKey): void {
  computerIds.set(key, backendById(key)?.backendId ?? '');
  liveNames.set(key, getBackendIdentity(key).name);
}
onBackendIdentity((_identity, key) => { syncIdentity(key); });

// A reset reads the transport registry again.
const list = store.raw<readonly BackendEntry[]>(() => registryBackends().slice());
for (const entry of list.current) syncIdentity(entry.id);
const displayNames = $derived(new Map(list.current.map((entry) => [entry.id, resolveDisplayName(entry)])));

onBackendsChanged(() => {
  // A fresh array so the signal moves; the ENTRIES are the registry's own
  // objects, because a backend's identity, scopes and status are getters
  // on them and a copy would freeze all three.
  list.current = registryBackends().slice();
  const attached = new Set(list.current.map((entry) => entry.id));
  for (const key of computerIds.keys()) if (!attached.has(key)) computerIds.drop(key);
  for (const key of liveNames.keys()) if (!attached.has(key)) liveNames.drop(key);
  for (const entry of list.current) syncIdentity(entry.id);
});

/** Every attached backend, home first. Reactive; safe in a `$derived`. */
export function getAttachedBackends(): readonly BackendEntry[] {
  return list.current;
}

/**
 * Whether this client is attached to more than one backend.
 *
 * The gate wave 7c's machine picker hides behind: a single-backend app
 * shows no picker at all, so it looks exactly as it does today.
 */
export function hasMultipleBackends(): boolean {
  return list.current.length > 1;
}

// ---------------------------------------------------------------------------
// What the UI says about a backend
// ---------------------------------------------------------------------------

/** The registry entry for a key, or undefined once it has detached. */
export function attachedBackendEntry(key: BackendKey): BackendEntry | undefined {
  for (const entry of list.current) if (entry.id === key) return entry;
  return undefined;
}

/**
 * A computer's stable identity (its backend UUID): the ID a workflow's
 * `computer:` names it by. Reactive; empty until the computer has said it.
 */
export function backendComputerId(key: BackendKey): string {
  return computerIds.get(key);
}

/**
 * This frontend's nickname for a stable computer identity, if one is saved.
 */
export function backendNickname(key: BackendKey): string {
  const id = computerIds.get(key);
  return id ? nicknames.current.get(id) ?? '' : '';
}

/** Nicknames belong to this frontend and the stable computer UUID, never an
 * address or the HOME slot. Clearing restores the advertised name. */
export function setBackendNickname(key: BackendKey, value: string): boolean {
  const id = attachedBackendEntry(key)?.backendId;
  if (!id) throw new Error('Connect to this computer once before naming it.');
  const nickname = value.trim();
  if (nickname.length > 80) throw new Error('Use a nickname of 80 characters or fewer.');
  const next = new Map(nicknames.current);
  next.delete(id);
  if (nickname) next.set(id, nickname);
  while (next.size > MAX_NICKNAMES) next.delete(next.keys().next().value!);
  if (!writeFrontendValue(NICKNAMES_KEY, [...next])) return false;
  nicknames.current = next;
  return true;
}

function resolveDisplayName(entry: BackendEntry): string {
  const current = list.current.find((candidate) => candidate.id === entry.id) ?? entry;
  return namedInMemory(current, computerIds.get(entry.id), liveNames.get(entry.id)) || rememberedIdentity(entry.id)?.name
    || current.name || entry.name || fallbackName(entry);
}

/** The names a person or the computer itself gave, as memory holds them,
 * in the order a display name prefers them: this frontend's nickname for
 * the computer identity `computerId`, the pairing nickname, the live name. */
function namedInMemory(entry: BackendEntry, computerId: string, liveName: string): string {
  return (computerId ? nicknames.current.get(computerId) : undefined) || entry.nickname || liveName;
}

/** What the page's own computer is called until it has a name. */
export const UNNAMED_HOME = 'This computer';

function fallbackName(entry: BackendEntry): string {
  return entry.home ? UNNAMED_HOME : entry.id;
}

/**
 * An attached computer's name from what is in memory, looked up by key: no
 * scan of the attached list, no rebuild of the display-name map, and no
 * storage read, so it costs the same with one computer or fifty. It skips
 * the remembered identity `backendDisplayName` falls back to, which only an
 * offline computer needs: a computer that just answered a call has its live
 * identity. Not reactive. Null once the computer has detached.
 */
export function attachedBackendNameNow(key: BackendKey): string | null {
  const entry = backendById(key);
  if (entry === undefined || entry.id !== key) return null;
  const identity = getBackendIdentity(key);
  return namedInMemory(entry, identity.backendId, identity.name) || entry.name || fallbackName(entry);
}

/**
 * Called once at boot by `src/main.ts`: every connection failure the
 * transport raises names its computer as its row does (`backendDisplayName`),
 * so a computer offline since this page opened is still called by the
 * name it was last seen with, or this page's nickname for it, and the
 * computer the host's own window runs on is "This computer"
 * (transport/disconnectWording.ts). Untracked, because a call that fails
 * synchronously inside an effect builds its error there.
 */
export function installConnectionErrorNaming(): void {
  installComputerNamer((key) => untrack(() => {
    const entry = backendById(key);
    if (entry === undefined || entry.id !== key) return null;
    return { name: backendDisplayName(entry), local: key === HOME_BACKEND && isHostWindow() };
  }));
}

/** Resolve once per connection/identity/nickname change, not per sidebar row. */
export function backendDisplayName(entry: BackendEntry): string {
  return displayNames.get(entry.id) || entry.name || fallbackName(entry);
}

/** Whether this backend's socket is open and serving. */
export function backendReachable(key: BackendKey): boolean {
  return getTransportStatusFor(key).status === 'connected';
}

/**
 * Whether this backend has answered that it is still booting. It is not
 * reachable yet, and it is not offline either: a surface that would call
 * it unavailable waits instead, and the page connects once it is ready.
 */
export function backendStarting(key: BackendKey): boolean {
  return getTransportStatusFor(key).status === 'starting';
}

/**
 * Whether this page's first connect to the backend is still in flight.
 * Nothing has failed yet, so the backend is not offline.
 */
export function backendConnecting(key: BackendKey): boolean {
  return getTransportStatusFor(key).status === 'disconnected';
}

/**
 * The one word for a down socket, with when it was last up if anything
 * knows. `lastReachedMs` is what a saved profile recorded (the desktop's
 * `ListBackends`); the transport's own `lastConnectedAt` is this page's
 * memory of the same fact, and the later of the two is the truth. Neither
 * known says "Offline" alone rather than inventing a time.
 */
export function backendOfflineLabel(key: BackendKey, lastReachedMs = 0): string {
  const at = Math.max(lastReachedMs, getTransportStatusFor(key).lastConnectedAt ?? 0);
  return at > 0 ? `Offline · last seen ${relativeTime(at)}` : 'Offline';
}

/**
 * The machine a thread lives on: its own claimant (a draft placeholder
 * resolves through the project its id names), else its project's machine,
 * else home.
 */
export function threadMachine(threadId: string, projectId: string | null | undefined): BackendKey {
  return threadClaimant(threadId) ?? (projectId ? projectBackend(projectId) : undefined) ?? HOME_BACKEND;
}

/**
 * The computer a thread verifiably runs on, by the rules thread routing
 * applies (`transport/runtime.ts`): its owner (a draft placeholder resolves
 * through the project its id names), else the sole attached computer.
 * Null when two computers claim it, or when its owner is unknown and
 * several are attached. Features that spend a computer's credentials use
 * this, not `threadMachine`.
 */
export function verifiedThreadMachine(threadId: string): BackendKey | null {
  try {
    // Routing's `requireEntityBackend`, over the reactive mirror of its
    // registry: an unknown owner runs on the sole attached computer.
    return threadOwner(threadId) ?? (list.current.length === 1 ? list.current[0].id : null);
  } catch {
    // `threadOwner` throws routing's refusal of a contested thread.
    return null;
  }
}

/**
 * Whether this page can act on a thread's machine ITSELF, rather than
 * through the backend that machine is attached to.
 *
 * True in exactly the ordinary desktop case: the thread runs on the page's
 * own machine and this session holds `host` there. Two questions reduce to
 * this one — whether `localhost` in a thread's output means this reader's
 * `localhost`, and whether the thread's companion browser is an engine
 * this window can show — so they share an answer instead of drifting.
 */
export function threadActsHere(threadId: string): boolean {
  return threadMachine(threadId, null) === HOME_BACKEND && hasScope('host');
}

/**
 * Whether a thread's machine is off-line from this client's point of view.
 *
 * A single-computer outage is already explained by the transport banner.
 * With several computers, every owner is checked, including the first
 * paired host: the other computers can still be used while it is offline.
 */
export function threadMachineUnreachable(threadId: string, projectId: string | null | undefined): boolean {
  if (list.current.length < 2) return false;
  const key = threadMachine(threadId, projectId);
  return !backendReachable(key);
}

/**
 * Whether an action on a thread may call the computer it runs on now: the
 * composer's actions (composerAccess.ts) and the Stop that Esc or the
 * palette sends. False while that computer cannot be reached, except this
 * page's own backend on a client with no other computer: its outage is the
 * transport banner's to explain, and its composer stays live.
 */
export function threadMachineCallable(threadId: string, projectId: string | null | undefined): boolean {
  const machine = threadMachine(threadId, projectId);
  if (backendReachable(machine)) return true;
  return list.current.length < 2 && machine === HOME_BACKEND && hasScope('host');
}

/**
 * Whether a thread's machine has been unreachable long enough for its rows
 * to say so (`backendUnreachableSettled`), on a client with several
 * computers. Thread rows and pickers dim and relabel by this, so a spotty
 * connection does not flip them; the open thread's composer asks
 * `threadMachineUnreachable`, which answers at once.
 */
export function threadMachineUnreachableSettled(threadId: string, projectId: string | null | undefined): boolean {
  if (list.current.length < 2) return false;
  return backendUnreachableSettled(threadMachine(threadId, projectId));
}

/**
 * The display name of a thread's machine once its rows say it is
 * unreachable (`threadMachineUnreachableSettled`), or null otherwise.
 */
export function unreachableThreadMachineName(threadId: string, projectId: string | null | undefined): string | null {
  if (!threadMachineUnreachableSettled(threadId, projectId)) return null;
  const entry = attachedBackendEntry(threadMachine(threadId, projectId));
  return entry ? backendDisplayName(entry) : '';
}
