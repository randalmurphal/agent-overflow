// The attached-backend list as the bootstrap manifest published it, the
// descriptor the page's own backend attaches under, and the per-backend
// manifest fetcher, held in a LEAF.
//
// Why a leaf and not a direct call: ./bootstrap.ts is imported by
// ./wsClient.ts, which is imported by ./backends.ts. A `bootstrap →
// backends` import would close that ring, and the ring has module-level
// side effects at both ends (the `wsClient` singleton, the registry's
// module-load sync), so whichever module the bundler happened to enter
// first would decide whether the app booted. That is not a hypothetical:
// `backends.ts` reads `wsClient` during its own evaluation, which is a
// ReferenceError while `wsClient.ts` is still initialising.
//
// So the manifest PUBLISHES here, the same way it publishes grants,
// harness mode, passkey availability and backend identity into their own
// leaves, and ./backends.ts reads. One direction, no ring. The registry's
// source is `defaultBackendDescriptors` below — one function, and the ONE
// place the client class is decided.

import type { ComputerRoute } from './computerRoute';
import { HOME_BACKEND, type BackendKey } from './backendKey';
import { getBackendIdentity } from './backendIdentity';
import { endpointHost, storedBackendEndpoint, storedBackendEndpoints } from './homeEndpoint';
import { hasPairedSession, pairedComputerId, redemptionInFlight } from './deviceSession';
import { rememberedIdentity } from './rememberedIdentity';
import { isNativeShell } from '../native/platform';

/** One entry of the manifest's (or the phone's) attached-backend list. */
export interface BackendDescriptor {
  /** Registry id. Stable across launches; the proxy path segment. */
  id: string;
  /** The backend's own UUID, as pairing recorded it. */
  backendId: string;
  /** Display name — the backend's `backendName`, or the pairing nickname. */
  name: string;
  /** Explicit desktop profile override; absent on legacy combined-name manifests. */
  nickname?: string;
  /** Where this client's socket goes. Same-origin under the desktop
   *  proxy, an absolute `wss://` on a phone. */
  wsUrl: string;
  /** Where its manifest is fetched from. Same rule as `wsUrl`. */
  bootstrapUrl: string;
}

// Bootstrap is the JSON the SPA fetches at /bootstrap.json on first
// load. Mirror the Go-side shape (internal/transport/server.go
// Bootstrap, and internal/clientmode's manifestJSON, which answers the
// same shape from the `--connect` stub's own origin).
//
// It carries no credential. Everything here is a fact about the backend
// the page just authenticated to.
export interface AttachedBackend {
  /** This backend's own address for the profile, and the id in every URL below. */
  id: string;
  /** What that machine calls itself. The identity a replica is keyed by. */
  backendId?: string;
  /** What to show a person: the owner's nickname, else the machine's name. */
  name?: string;
  /** Explicit profile override; empty means use the live host name. */
  nickname?: string;
  /** Absolute, same-origin. A WebSocket needs a scheme. */
  wsUrl: string;
  /** A same-origin path, which is what a fetch takes. */
  bootstrapUrl: string;
}

export interface Bootstrap {
  routes?: ComputerRoute[];
  sessionScopes?: string[];
  wsUrl: string;
  /**
   * Identifies this backend launch. Not a credential and not a secret:
   * it exists so per-tab state that must not survive a backend restart
   * (the notification replay checkpoint in wsClient.ts) can tell one
   * launch from the next.
   */
  launchId?: string;
  remote?: boolean;
  /**
   * Stable per-store UUID keying the client-side thread replica, plus
   * the generation that is re-minted whenever the backend's history
   * counters lose continuity (docs/architecture/thread-replica-sync.md §3.3).
   * Absent from the `--connect` stub's manifest — absence disables the
   * replica rather than sharing another backend's database.
   */
  backendId?: string;
  replicaGeneration?: string;
  /**
   * The backend's display name — its hostname, the same string the hello
   * frame carries and the pairing payload showed. Display only: nothing
   * is keyed on it and `backendId` stays the identity. Absent means the
   * backend published none.
   */
  backendName?: string;
  /**
   * Every OTHER machine this installation has attached, each with the
   * same-origin URLs this backend carries it on
   * (internal/transport/attachedroutes.go). Absent when there are none,
   * which reads as "this page talks to one backend" — the shape every
   * client had before attaching existed.
   *
   * Reachability is deliberately absent: nothing is probed to answer a
   * page load, and each socket is the only current answer.
   */
  backends?: AttachedBackend[];
  /**
   * The backend was booted as the agent test harness or the soak rig
   * (`--harness` / `--soak`), which is the only thing that arms the
   * frontend harness bridge. Absent on every ordinary boot; see
   * ./harnessMode.ts.
   */
  harness?: boolean;
  /**
   * A harness boot's frontend timer overrides in milliseconds, by
   * AO_HARNESS_TIMING name (./harnessMode.ts `harnessInterval`). Read only
   * with `harness`.
   */
  harnessTiming?: unknown;
  /**
   * A harness boot's expected wire protocol version override for the SPA.
   * Read only with `harness`.
   */
  harnessPageProtocolVersion?: unknown;
  /** This page is the host's own window (./pageHost.ts isHostWindow). */
  hostWindow?: boolean;
  pageMarker?: string;
  /**
   * The backend has an active relying party matching this page's host (a
   * configured canonical domain or the live Tailscale HTTPS MagicDNS host),
   * so this page can run passkey ceremonies (internal/app/app_passkey.go).
   *
   * Manifest (and /healthz for unauthenticated bare pages) rather than hello,
   * because a browser that has never paired sees no hello at all, and a
   * passkey is how it signs in.
   */
  passkeysAvailable?: boolean;
}

let descriptors: readonly BackendDescriptor[] = [];
// False until a manifest has named the list. An empty list is then an answer.
let published = false;
const listeners = new Set<() => void>();

/**
 * Read the `backends` array off a resolved bootstrap manifest.
 *
 * Every field is validated as a string rather than trusted, for the reason
 * ./bootstrap.ts validates `wsUrl`: an entry this build cannot read is
 * dropped, never coerced into a connection to somewhere unintended.
 * Unknown extra fields are ignored — frames evolve additively.
 */
export function readBackendDescriptors(value: unknown): BackendDescriptor[] {
  if (!Array.isArray(value)) return [];
  const out: BackendDescriptor[] = [];
  for (const raw of value) {
    if (!raw || typeof raw !== 'object') continue;
    const row = raw as Partial<BackendDescriptor>;
    // A registry id must be a non-empty string with no SPACE in it: it is
    // the prefix of every path-keyed composite key
    // (`utils/workspaceKey.ts`), which splits on the first space, and an id
    // that broke that split would silently key one machine's checkout under
    // another's. Rejected at the door rather than escaped at each use.
    if (typeof row.id !== 'string' || row.id === '' || row.id.includes(' ')) continue;
    if (typeof row.wsUrl !== 'string' || typeof row.bootstrapUrl !== 'string') continue;
    out.push({
      id: row.id,
      backendId: typeof row.backendId === 'string' ? row.backendId : '',
      name: typeof row.name === 'string' ? row.name : '',
      ...(typeof row.nickname === 'string' ? { nickname: row.nickname } : {}),
      wsUrl: row.wsUrl,
      bootstrapUrl: row.bootstrapUrl,
    });
  }
  return out;
}

/** What the last resolved manifest named. Empty on every boot that has
 *  one backend, which is every boot today. */
export function manifestBackendDescriptors(): readonly BackendDescriptor[] {
  return descriptors;
}

/**
 * Publish the list a manifest just named. Called on every manifest
 * resolution — the first fetch and every reconnect refetch — so a backend
 * added or removed from Settings takes effect without a reload.
 *
 * Notifies only when the list actually MOVED: a reconnect repeats the same
 * array, and re-running the attach sweep on every reconnect would be pure
 * work for an answer that did not change. The first publication always
 * notifies: it is when the catalog becomes known (`backendCatalogKnown`),
 * which the registry's sync reports, and an empty list equals the initial
 * one.
 */
export function publishManifestBackends(next: readonly BackendDescriptor[]): void {
  if (published && sameDescriptors(descriptors, next)) return;
  published = true;
  descriptors = next;
  for (const listener of listeners) listener();
}

function sameDescriptors(
  a: readonly BackendDescriptor[],
  b: readonly BackendDescriptor[],
): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (
      a[i].id !== b[i].id ||
      a[i].backendId !== b[i].backendId ||
      a[i].name !== b[i].name ||
      // Normalized: an older manifest omits the field where the list the
      // page rebuilds itself spells the same absence as ''.
      (a[i].nickname ?? '') !== (b[i].nickname ?? '') ||
      a[i].wsUrl !== b[i].wsUrl ||
      a[i].bootstrapUrl !== b[i].bootstrapUrl
    ) {
      return false;
    }
  }
  return true;
}

/**
 * Whether `defaultBackendDescriptors` answers the whole catalog. A shell's
 * stored map always is. A manifest's list is once one has been published:
 * before that the source names the page's own backend alone, and a computer
 * it does not name is not yet a computer this frontend lacks.
 */
export function backendCatalogKnown(): boolean {
  return isNativeShell() || published;
}

export function onManifestBackendsChanged(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/**
 * How an attached backend's manifest is fetched. Installed by
 * ./bootstrap.ts, which owns the exchange and its validation, and read by
 * ./backends.ts when it constructs a client — the same one-direction rule
 * as the list above.
 */
export interface ManifestFetchOptions {
  /** Explicit user demand (e.g. Retry) that asks a desktop proxy to probe
   *  live instead of answering from its cached unreachable state. */
  probe?: boolean;
}

export type BackendManifestFetcher = (
  descriptor: BackendDescriptor,
  isCurrent?: () => boolean,
  opts?: ManifestFetchOptions,
) => Promise<Bootstrap>;

let fetcher: BackendManifestFetcher | null = null;

export function setBackendManifestFetcher(next: BackendManifestFetcher): void {
  fetcher = next;
}

export function fetchBackendManifest(
  descriptor: BackendDescriptor,
  isCurrent?: () => boolean,
  opts?: ManifestFetchOptions,
): Promise<Bootstrap> {
  if (fetcher === null) {
    return Promise.reject(new Error('backend manifest fetcher not installed'));
  }
  return fetcher(descriptor, isCurrent, opts);
}

/** Test seam: forget the published list. The fetcher is module wiring and
 *  is deliberately kept. */
export function __resetManifestBackendsForTest(): void {
  descriptors = [];
  published = false;
}

// ---------------------------------------------------------------------------
// The page's own backend
// ---------------------------------------------------------------------------

/**
 * The page's own backend, as a desktop attaches it.
 *
 * An ordinary descriptor under the registry id `HOME_BACKEND`: the source
 * below names it first, `backends.attachBackend` hands it the `wsClient`
 * singleton as its client, and nothing else about it is special. Its
 * socket and manifest addresses are the home endpoint's (./homeEndpoint.ts),
 * which that singleton's own default bootstrap resolves — so the
 * descriptor carries the manifest path a paired browser's route refresh
 * fetches (`bootstrap.refreshComputerRoutes`) and no socket address of its
 * own; nothing dials from it. A shell's home is built by
 * `storedBackendDescriptors` from its stored endpoint instead, the way
 * every other machine it holds is.
 */
export const HOME_DESCRIPTOR: BackendDescriptor = {
  id: HOME_BACKEND,
  backendId: '',
  name: '',
  wsUrl: '',
  bootstrapUrl: '/bootstrap.json',
};

/**
 * What the registry attaches: the one source, and the one place the client
 * class is decided.
 *
 * A desktop answers the page's own backend first and then whatever the
 * manifest published — the machines its local process proxies. A shell
 * answers what its endpoint map holds: its legacy home slot first, when one
 * is stored and is not a proven duplicate of a UUID pairing, then every
 * machine it paired with itself. Asked per sync rather than captured, so a
 * native bridge that reports late (the registry evaluates before
 * `prepareNativeShell` runs) is answered correctly by the next sync.
 */
export function defaultBackendDescriptors(): readonly BackendDescriptor[] {
  if (isNativeShell()) return storedBackendDescriptors();
  return [HOME_DESCRIPTOR, ...descriptors];
}

/** A newer UUID pairing supersedes only a proven duplicate legacy phone
 * slot. Leave its credentials/endpoints untouched until explicit removal. */
export function duplicateLegacyHomeBackend(): BackendKey | null {
  if (!isNativeShell() || !storedBackendEndpoint()) return null;
  const id = pairedComputerId() || getBackendIdentity().backendId || rememberedIdentity(HOME_BACKEND)?.backendId;
  return id && storedBackendEndpoint(id) && pairedComputerId(id) === id ? id : null;
}

// ---------------------------------------------------------------------------
// A backend attached after boot
// ---------------------------------------------------------------------------

// The proxy paths the local backend serves an attached profile at. Mirrors
// internal/transport/attachedroutes.go (`AttachedWSPrefix`,
// `AttachedBootstrapPrefix`, `attachedBootstrapSuffix`); the manifest names
// them on every boot, and this is only for the one attach the page itself
// just performed, so it does not wait for the next manifest fetch to learn
// the door it asked for.
const ATTACHED_WS_PREFIX = '/ws/backend/';
const ATTACHED_BOOTSTRAP_PREFIX = '/bootstrap/';
const ATTACHED_BOOTSTRAP_SUFFIX = '.json';

/**
 * The descriptor for one attached profile id, built now.
 *
 * Two realizations of one shape (spec §10, "One seam, two realizations"),
 * and `endpoint` is which:
 *
 *   - **Empty (the desktop).** The local process holds the profile and
 *     proxies it at the same-origin pair the manifest will name anyway,
 *     `/ws/backend/<id>` + `/bootstrap/<id>.json`. Credentials never
 *     enter page script and the CSP stays `'self'`.
 *   - **An origin (a phone).** There is no local process and no proxy:
 *     the client opens the socket itself to THAT backend's endpoint, with
 *     that backend's session in its own credential slot. So both URLs are
 *     absolute and neither carries the attached prefixes — a phone's
 *     second machine is reached at its own `/ws` and `/bootstrap.json`,
 *     the same routes home is reached at, because from the phone's side
 *     there is nothing structurally different about it. Its legacy home
 *     slot is built by the same call, under `HOME_BACKEND`.
 *
 * A shell's registry id IS the machine's UUID, so the endpoint branch
 * needs no separate `backendId`; a desktop's caller passes the UUID the
 * `ListBackends` row carries, so the entry answers to it before that
 * machine's manifest ever resolves — the same fact the manifest's own
 * rows publish.
 */
export function descriptorForAttachedId(
  id: string,
  name: string,
  endpoint = '',
  nickname?: string,
  backendId = '',
): BackendDescriptor {
  if (endpoint !== '') {
    const base = new URL(endpoint);
    const scheme = base.protocol === 'https:' ? 'wss://' : 'ws://';
    return {
      id,
      backendId: id,
      name,
      nickname: nickname ?? '',
      wsUrl: scheme + base.host + '/ws',
      bootstrapUrl: base.origin + '/bootstrap.json',
    };
  }
  const scheme = window.location.protocol === 'https:' ? 'wss://' : 'ws://';
  return {
    id,
    backendId,
    name,
    ...(nickname !== undefined ? { nickname } : {}),
    wsUrl: scheme + window.location.host + ATTACHED_WS_PREFIX + id,
    bootstrapUrl: ATTACHED_BOOTSTRAP_PREFIX + id + ATTACHED_BOOTSTRAP_SUFFIX,
  };
}

/**
 * Every backend a shell client holds, rebuilt from the endpoint map it
 * persisted (./homeEndpoint.ts). What `defaultBackendDescriptors` answers
 * on a shell: same shape as the manifest's list, different backing store,
 * which is the whole reason the registry's source is one function rather
 * than a client-class branch inside the registry.
 *
 * Home comes FIRST, and only while its legacy slot is stored and is still a
 * computer of its own: a slot proven to duplicate a UUID pairing stays
 * dormant — credentials, endpoint and trust untouched — until explicit
 * removal, and a new phone has no such slot at all. Its name is empty, as
 * a desktop's is, so the same "This machine" placeholder applies.
 *
 * Every other machine's name is the ENDPOINT HOST, which is what
 * `attachBackendFromLink` already writes for a payload that published no
 * `backendName`. An empty one here would leave every surface that labels a
 * machine — the machine picker, Settings → Devices → Computers, the
 * sidebar's row — showing a blank until that backend's manifest resolves,
 * which on an unreachable machine is never. An address is the one thing
 * this client is sure of.
 */
export function storedBackendDescriptors(): BackendDescriptor[] {
  const out: BackendDescriptor[] = [];
  const endpoints = storedBackendEndpoints();
  // Refused rather than read as empty: the sync this feeds detaches what
  // the source no longer names, and an unreadable map names nothing.
  if (endpoints === null) throw new Error('Saved computer addresses could not be read.');
  if (endpoints[HOME_BACKEND] && duplicateLegacyHomeBackend() === null) {
    out.push(descriptorForAttachedId(HOME_BACKEND, '', endpoints[HOME_BACKEND]));
  }
  const homeId = endpoints[HOME_BACKEND] && hasPairedSession(HOME_BACKEND)
    ? pairedComputerId(HOME_BACKEND) || rememberedIdentity(HOME_BACKEND)?.backendId : undefined;
  for (const [id, endpoint] of Object.entries(endpoints)) {
    if (id === HOME_BACKEND) continue;
    // A failed redemption can leave an endpoint without a credential (the
    // pairing screen stores the address before `/auth/pair` answers). An
    // address with no session to present at it is not a machine this
    // client is attached to: attaching it anyway made the next boot show
    // an Offline computer nothing could ever reach. A redemption still in
    // flight is the one legitimate moment the credential is missing, and
    // its own `syncAttachedBackends` re-asks once the session stores.
    if (!hasPairedSession(id) && !redemptionInFlight(id)) continue;
    // It also must not create a second catalog owner beside its valid
    // legacy slot.
    if (id === homeId && pairedComputerId(id) !== id) continue;
    out.push(descriptorForAttachedId(id, endpointHost(endpoint), endpoint));
  }
  return out;
}

/** Publish the current list plus one just-attached profile. */
export function publishAttachedBackend(descriptor: BackendDescriptor): void {
  publishManifestBackends([...descriptors.filter((d) => d.id !== descriptor.id), descriptor]);
}

/** Publish the current list without one just-removed profile. */
export function publishDetachedBackend(id: string): void {
  publishManifestBackends(descriptors.filter((d) => d.id !== id));
}
