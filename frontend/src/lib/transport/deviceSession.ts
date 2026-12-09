import { isAuthReasonCode, presentAuthReason, presentRefusal, type AuthReasonPresentation, type RefusedOperation } from './authReason';
import { certificatePin, pairingEndpoint, type PairingTrust } from '../native/networkTrust';
import { isNativeShell } from '../native/platform';
import { networkFetch } from './networkFetch';
import { pinnedFetch } from '../native/networkHttp';
import { devicePlatform } from '../utils/deviceLabel';
import { checkComputerRoutes, computerRoutesSnapshot, computerSocketRoute, failComputerRoute, fetchComputerRoute, forgetComputerRoutes, learnComputerRoutes, repairComputerAddress, type ComputerRouteContext } from './computerRoutes';
import type { ComputerRouteStatus } from './computerRoute';
// The paired-device session client: the browser half of pairing
// (docs/specs/remote-access.md §4).
//
// A device that opened a pairing link redeems it here, stores the
// credential pair this backend issued, keeps it fresh through the
// rotating-refresh exchange, and turns it into the single-use ticket the
// WebSocket upgrade names its session with. On a browser every exchange
// is a same-origin fetch — the pairing link lands it on the backend it is
// pairing with, and the CSP allows nothing else. A SHELL page is served
// from its own origin, so each exchange is carried onto the endpoint the
// backend was paired at (./homeEndpoint.ts) and presents no cookie; what
// does not change is the (method, PATH) a device proof binds, which is
// why there is one exchange here and not two.
//
// Storage is the browser's own, scoped by origin, which is scoped per
// backend (the port is stable per install):
//
//   - localStorage `agent-overflow:deviceSession` — the credential pair.
//   - localStorage `agent-overflow:deviceKey` — the bearer device
//     identifier, for a page that cannot hold a real key (below).
//   - IndexedDB `agent-overflow-device-key` — the non-extractable signing
//     keypair, when this page can hold one (./deviceKey.ts).
//
// Two kinds of device, and which one this page is depends on what it CAN
// do rather than on what it prefers (docs/specs/remote-access.md §4 and
// §15 constraint 6):
//
//   - A secure context has `crypto.subtle`, so pairing generates a
//     non-extractable ECDSA P-256 keypair and every credential request
//     carries a fresh signature over that request. The backend records the
//     device `key` and refuses the bare thumbprint from it afterwards, so
//     a copied credential string admits nothing.
//   - A plain-http LAN page has no `crypto.subtle` at all. It enrolls with
//     32 CSPRNG bytes minted once per origin and presents that string,
//     which is what it did before phase 5 and what it will keep doing:
//     the spec states there is deliberately no LAN-HTTP proof path.
//
// Migration. A session stored before phase 5 records no `proofKind`, which
// reads as `bearer` — matching its device row, which the v81 migration
// defaulted the same way — so an already-paired browser keeps working
// untouched and is never asked to re-pair. It upgrades only by pairing
// again, which is the one moment a device may choose its kind. The
// opposite case, a `key` session whose IndexedDB was cleared while
// localStorage survived, cannot sign and cannot fall back (the backend
// refuses the downgrade); it clears the stored session so the page asks to
// pair rather than retrying something that can never succeed.
//
// Renewal saves a client-chosen successor before sending, then compares the
// saved generation again before applying a response. Lost replies are retryable
// on supporting hosts. See docs/architecture/session-renewal.md.

import { runBeforeBackendDetach } from './detachSteps';
import { purgeClientState } from './clientPurge';
import { DeviceKeyUnavailableError, enrollDeviceKey, invalidateDeviceKeyCache, mintDeviceProof } from './deviceKey';
import { HOME_BACKEND, type BackendKey } from './backendKey';
import {
  backendCredentials,
  backendUrl,
  forgetBackendEndpoint,
  hasHomeEndpoint,
  homeCredentials,
  setHomeEndpoint,
  storeBackendEndpoint,
} from './homeEndpoint';
import { answerChallenge, type PasskeyChallenge } from './passkey';
import { notifyPairedSessionChanged, onPairedSessionChanged } from './pairedSessionEvents';
import { renewalLeaseKey, withRenewalLease } from './renewalLease';
import { readStorageValue, removeStorageValue, writeStorageValue } from '../utils/webStorage';

// Mirrors internal/transport/authroutes.go. Names, not policy: the
// backend decides what they mean.
const AUTH_PAIR_PATH = '/auth/pair';
const AUTH_TOKEN_PATH = '/auth/token';
const AUTH_TOKEN_RECOVER_PATH = '/auth/token/recover';
const REFRESH_RECOVERY_HEADER = 'X-AO-Refresh-Recovery';
const AUTH_TICKET_PATH = '/auth/ticket';
const AUTH_PASSKEY_BEGIN_PATH = '/auth/passkey/begin';
const AUTH_PASSKEY_FINISH_PATH = '/auth/passkey/finish';
const SESSION_CREDENTIAL_HEADER = 'X-AO-Session';
const DEVICE_KEY_HEADER = 'X-AO-Device-Key';

const SESSION_STORE_KEY = 'agent-overflow:deviceSession';
const DEVICE_KEY_STORE_KEY = 'agent-overflow:deviceKey';

// One session SLOT per attached backend (phase 7, spec §10). A credential
// names a session on ONE backend, so a browser paired with two machines
// holds two — and the localStorage key is what keeps them apart.
//
// The home slot keeps TODAY'S key, unsuffixed. That is not cosmetic: every
// already-paired browser has a credential under that exact string, and a
// key that gained a suffix would silently un-pair every device this app
// has ever paired. A non-home backend suffixes with its registry id.
//
// The DEVICE key is deliberately NOT keyed. It names this browser profile,
// not a session, and every backend that enrolls it records the same
// thumbprint against its own device row — a second key per backend would
// be a second device, which is not what happened.
function sessionStoreKey(backend: BackendKey): string {
  return backend === HOME_BACKEND ? SESSION_STORE_KEY : `${SESSION_STORE_KEY}:${backend}`;
}

// How close to the access credential's expiry a renewal is due. One
// minute: far enough that the ticket minted with the old credential
// cannot outlive it mid-upgrade, small against the shortest access window
// the backend issues (15 minutes). A dial renews a due credential before
// its mint, and an open socket's client renews it on a schedule, since the
// backend judges every call on the session's current window.
const RENEW_MARGIN_MS = 60_000;

function renewalDue(held: StoredSession): boolean {
  return held.expiresAtMs > 0 && held.expiresAtMs - Date.now() < RENEW_MARGIN_MS;
}

// The pairing payload as PairingPayload.Encode() produced it
// (internal/identity/pairing.go). Additive-only on the Go side; unknown
// fields are ignored here for the same reason.
export interface PairingPayload {
  purpose?: 'own-device' | 'own-introduction';
  v: number;
  backendId: string;
  backendName?: string;
  endpoint: string;
  token: string;
  certFingerprint?: string;
}

// The version this build can redeem. Mirrors identity.PairingPayloadVersion.
const PAIRING_PAYLOAD_VERSION = 1;

// One credential pair as /auth/pair and /auth/token grant it
// (transport.TokenGrant).
interface StoredSession {
  ownDevice?: boolean;
  backendId?: string;
  refreshRecovery?: boolean;
  pendingNextSecret?: string;
  sessionId: string;
  credential: string;
  expiresAtMs: number;
  refreshSecret?: string;
  refreshExpiresAtMs?: number;
  label?: string;
  /**
   * The grant set this session holds, as the issuing response published
   * it. Absent when the backend is older than the field, which is why
   * `pairedSessionScopes` answers null rather than `[]` for that case:
   * "nothing granted" and "this backend does not say" take different
   * fallbacks in ./scopes.ts.
   */
  scopes?: string[];
  /**
   * How this session's device proves possession, as its enrolment
   * decided. Absent means `bearer`: a session stored before phase 5,
   * whose device row the v81 migration defaulted the same way. That
   * agreement is the whole migration — neither side has to be told.
   *
   * It is read to decide what this page must SEND, never to decide what
   * it may do. The backend re-checks against the device row on every
   * request, so a hand-edited value changes only whether this page's
   * requests are refused.
   */
  proofKind?: 'key' | 'bearer';
}

export class PairingRefusedError extends Error {
  /** Reason code from the closed refusal set, '' when the response carried none. */
  reason: string;
  status: number;
  /** What a person is shown, worded for the exchange (presentRefusal). */
  shown: AuthReasonPresentation;
  // The message is the sentence a person is shown.
  constructor(operation: RefusedOperation, res: Response, reason: string) {
    const shown = presentRefusal(operation, res.status, reason, res.headers.get('Retry-After'));
    super(`${shown.title} ${shown.hint}`);
    this.name = 'PairingRefusedError';
    this.status = res.status;
    this.reason = reason;
    this.shown = shown;
  }
}

/**
 * Address one auth route on the backend `backend` names.
 *
 * Every exchange in this module used to be same-origin, because the
 * pairing link landed the browser on the very backend it was pairing
 * with. A shell page is served from its own origin instead, so the route
 * is carried onto that backend's endpoint (./homeEndpoint.ts) — and the
 * PATH the device proof signs is unchanged either way, which is what
 * makes the two spellings one exchange rather than two. The backend
 * compares `r.URL.Path` and never an absolute URL
 * (internal/identity/deviceproof.go, `boundTo`).
 */
function authUrl(path: string, backend: BackendKey = HOME_BACKEND): string {
  return backendUrl(path, backend);
}

/** The credentials mode one auth exchange uses; see homeCredentials(). */
function authCredentials(backend: BackendKey = HOME_BACKEND): RequestCredentials {
  return backendCredentials(backend);
}

function writeLocal(key: string, value: string | null): void {
  // Storage refused (private mode, quota). The session then lives for
  // this page's lifetime only, which degrades to "pair again next
  // visit" rather than anything broken.
  if (value === null) removeStorageValue(key);
  else writeStorageValue(key, value);
}

/**
 * The device identifier presented as the key thumbprint: 43 chars of
 * base64url over 32 CSPRNG bytes, minted once per origin and stable
 * from then on — it names this device's row in the backend's device
 * table, so a re-mint would read as a different device.
 */
export function deviceKeyThumbprint(): string {
  const held = readStorageValue(DEVICE_KEY_STORE_KEY);
  if (held && /^[A-Za-z0-9_-]{43}$/.test(held)) return held;
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  let bin = '';
  for (const b of bytes) bin += String.fromCharCode(b);
  const minted = btoa(bin).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
  writeLocal(DEVICE_KEY_STORE_KEY, minted);
  return minted;
}

/**
 * Parse `#pair=<encoded>` off a URL hash. Null when the hash is not a
 * pairing fragment; throws when it is one this build cannot redeem (a
 * version bump, a payload for some other backend) — the caller shows
 * that, because silently booting the normal app would eat the link.
 */
export function parsePairingFragment(hash: string): PairingPayload | null {
  if (!hash.startsWith('#pair=')) return null;
  const encoded = hash.slice('#pair='.length);
  let payload: PairingPayload;
  try {
    if (!/^[A-Za-z0-9_-]+$/.test(encoded)) throw new Error('not base64url');
    payload = JSON.parse(atob(encoded.replaceAll('-', '+').replaceAll('_', '/'))) as PairingPayload;
  } catch {
    throw new Error('This pairing link is damaged. Ask for a new one.');
  }
  if (payload.v !== PAIRING_PAYLOAD_VERSION) {
    throw new Error('This pairing link came from a newer version of the app. Update this page and try again.');
  }
  const rawPurpose: unknown = payload.purpose;
  if (
    rawPurpose !== undefined
    && rawPurpose !== ''
    && rawPurpose !== 'own-device'
    && rawPurpose !== 'own-introduction'
  ) {
    throw new Error('This pairing link is damaged. Ask for a new one.');
  }
  if (!payload.token) {
    throw new Error('This pairing link is damaged. Ask for a new one.');
  }
  return payload;
}

/**
 * Refuse a payload whose endpoint is not the origin this page loaded
 * from. The minting surface builds both halves of the link from one
 * base, so a mismatch means a stale or foreign payload — and the CSP
 * would block the cross-origin redemption anyway.
 */
function endpointMatchesOrigin(payload: PairingPayload, origin: string): boolean {
  try {
    return new URL(payload.endpoint).origin === origin;
  } catch {
    return false;
  }
}

/**
 * Settle where this pairing is going to be redeemed, and answer whether
 * it can be.
 *
 * Two clients, two different questions, and they are genuinely different
 * questions rather than one with an exemption:
 *
 *   - A BROWSER was navigated to the link, so the page it is on IS the
 *     backend it is pairing with. A payload naming another endpoint is
 *     stale or edited, the check above is the whole answer, and the
 *     redemption would be blocked by the CSP regardless.
 *   - A SHELL serves its own fixed origin and can never be the backend's
 *     (`shell.agent-overflow.invalid` resolves nowhere by construction),
 *     so there is nothing for an origin comparison to mean. What the QR
 *     names is where this backend lives, and adopting it is the point of
 *     scanning it. The endpoint is stored beside the session slot it is
 *     about, so the next launch knows where to present the credential.
 *
 * Which client this is comes off `hasHomeEndpoint()`: a shell has set one
 * before any pairing surface mounts (its first-run screen does it from
 * the scanned payload), and no browser ever has.
 */
export function acceptPairingEndpoint(
  payload: PairingPayload,
  origin: string,
  backend: BackendKey = HOME_BACKEND,
): boolean {
  if (!isNativeShell() && !hasHomeEndpoint()) return endpointMatchesOrigin(payload, origin);
  try {
    // Stored first, so a credential can never outlive the knowledge of
    // where to present it; the live endpoint follows for home, which is
    // the slot this launch is already addressing.
    const endpoint = pairingEndpoint(payload);
    storeBackendEndpoint(backend, endpoint);
    if (backend === HOME_BACKEND) setHomeEndpoint(endpoint);
  } catch {
    // A payload whose endpoint is not an absolute http(s) origin names
    // nowhere to present a credential. Refused as the damaged link it is.
    return false;
  }
  return true;
}

function readStoredSession(backend: BackendKey = HOME_BACKEND): StoredSession | null {
  const raw = readStorageValue(sessionStoreKey(backend));
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw) as StoredSession;
    if (typeof parsed.sessionId !== 'string' || typeof parsed.credential !== 'string') return null;
    // A hand-edited or half-written entry must not become a grant set.
    // Anything that is not an array of strings reads as "not published".
    if (!Array.isArray(parsed.scopes) || parsed.scopes.some((s) => typeof s !== 'string')) {
      delete parsed.scopes;
    }
    return parsed;
  } catch {
    return null;
  }
}

export { onPairedSessionChanged };

if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('storage', (event: StorageEvent) => {
    try {
      if (event.storageArea !== null && event.storageArea !== window.localStorage) return;
    } catch {
      return;
    }
    if (event.key === null) {
      notifyPairedSessionChanged(null);
      return;
    }
    if (event.key === SESSION_STORE_KEY) {
      notifyPairedSessionChanged(HOME_BACKEND);
      return;
    }
    const prefix = `${SESSION_STORE_KEY}:`;
    if (event.key.startsWith(prefix)) {
      notifyPairedSessionChanged(event.key.slice(prefix.length));
    }
  });
}

function storeSession(session: StoredSession | null, backend: BackendKey = HOME_BACKEND): void {
  writeLocal(sessionStoreKey(backend), session === null ? null : JSON.stringify(session));
  notifyPairedSessionChanged(backend);
}

/** Whether this browser holds a paired-device session for `backend`. */
export function hasPairedSession(backend: BackendKey = HOME_BACKEND): boolean {
  return readStoredSession(backend) !== null;
}

export function hasOwnDeviceSession(backend: BackendKey): boolean {
  return readStoredSession(backend)?.ownDevice === true;
}

/**
 * The device-key header for ONE request, or null when this device holds a
 * key-bound session it can no longer sign for.
 *
 * The proof is minted per request because it is bound to the method and
 * path and is spent on first use: caching one would be refused as
 * `proof_replayed`, and reusing one across routes as `proof_not_bound`.
 *
 * The null answer is the missing-key case and is deliberately not a
 * fallback to the bearer string. The backend refuses that presentation
 * from a key-bound device (`proof_downgraded`) exactly so it cannot be
 * used as one, and sending it anyway would spend a round trip to be told
 * what this page already knows. Callers clear the session instead.
 */
// Last key-bound sessionId signed for per backend in this tab. If another
// tab replaces the pairing with a new sessionId (possibly after re-enrolling a
// new device key in IndexedDB), invalidate the in-memory key cache once before
// signing so a stale cached key cannot cause a key_mismatch that wipes the new
// pairing.
const signedSessionIdByBackend = new Map<BackendKey, string>();

async function deviceKeyHeader(
  held: StoredSession,
  method: string,
  path: string,
  backend: BackendKey,
): Promise<Record<string, string> | null> {
  if (held.proofKind !== 'key') return { [DEVICE_KEY_HEADER]: deviceKeyThumbprint() };
  const previous = signedSessionIdByBackend.get(backend);
  if (previous !== undefined && previous !== held.sessionId) {
    invalidateDeviceKeyCache();
  }
  const proof = await mintDeviceProof(method, path);
  if (proof !== null) signedSessionIdByBackend.set(backend, held.sessionId);
  return proof === null ? null : { [DEVICE_KEY_HEADER]: proof };
}

/**
 * The headers a same-origin request presents to name the paired
 * session: the credential plus a proof of the key its enrollment bound.
 * Empty when this browser holds no paired session, so callers can spread
 * it unconditionally. The manifest fetch is the consumer — after a backend
 * restart the page cookie is dead and this credential is the one thing
 * that still admits the page.
 *
 * Asynchronous because minting a proof is: signing is a WebCrypto call.
 * A device whose key is gone clears its session here and answers empty,
 * so the fetch proceeds unpaired rather than carrying a credential the
 * backend is certain to refuse.
 */
export async function pairedSessionHeaders(
  method = 'GET',
  path = '/bootstrap.json',
  backend: BackendKey = HOME_BACKEND,
): Promise<Record<string, string>> {
  const held = readStoredSession(backend);
  if (!held) return {};
  const keyHeader = await deviceKeyHeader(held, method, path, backend);
  const current = readStoredSession(backend);
  if (!keyHeader) {
    if (sameRenewal(held, current)) clearPairedSession(backend);
    return {};
  }
  // The proof binds method, path, and device key, not the access credential.
  // If a concurrent renewal rotated the credential for the same session while
  // signing, present the latest credential instead of dropping auth headers.
  if (!current || current.sessionId !== held.sessionId || current.proofKind !== held.proofKind) {
    return {};
  }
  return { [SESSION_CREDENTIAL_HEADER]: current.credential, ...keyHeader };
}

/** Typed outcome of a renewal attempt, separating terminal session end from transient failures. */
export type RenewalResult =
  | { kind: 'renewed' }
  | { kind: 'transient' }
  | { kind: 'ended' };

/** Typed outcome of a WebSocket dial-ticket mint so callers never infer session state from null. */
export type DialTicketResult =
  | { kind: 'minted'; ticket: string }
  | { kind: 'unpaired' }
  | { kind: 'transient' }
  | { kind: 'ended' };

/**
 * One renewal attempt on the stored session, returning a typed discriminated
 * union separating success (`renewed`), terminal session end (`ended`), and
 * unproven/network/rate-limit failures (`transient`).
 */
export function renewPairedSessionResult(
  fetcher: typeof fetch = networkFetch,
  backend: BackendKey = HOME_BACKEND,
): Promise<RenewalResult> {
  return renewSession(fetcher, backend);
}

/**
 * One renewal attempt on the stored session, for a caller whose request
 * was refused with the stored credential (the manifest fetch). Answers
 * whether a fresh credential is now stored; a renewal the backend
 * refuses as dead clears the store, so a false answer with
 * hasPairedSession() still true means "unproven, retry later" exactly
 * as it does for the ticket mint.
 */
export async function renewPairedSession(
  fetcher: typeof fetch = networkFetch,
  backend: BackendKey = HOME_BACKEND,
): Promise<boolean> {
  return (await renewSession(fetcher, backend)).kind === 'renewed';
}

export type RenewalOutcome = 'unchanged' | 'renewed' | 'retryable-failure' | 'ended';

/** Check the current pairing without conflating a healthy window with failure. */
export async function renewPairedSessionIfDue(
  fetcher: typeof fetch = networkFetch,
  backend: BackendKey = HOME_BACKEND,
): Promise<RenewalOutcome> {
  const held = readStoredSession(backend);
  if (!held || !renewalDue(held)) return 'unchanged';
  const result = await renewSession(fetcher, backend);
  switch (result.kind) {
    case 'renewed':
      return 'renewed';
    case 'ended':
      return 'ended';
    case 'transient':
      return 'retryable-failure';
  }
}

/** The stored session's id, for "this device" affordances. Null when unpaired. */
export function pairedSessionId(backend: BackendKey = HOME_BACKEND): string | null {
  return readStoredSession(backend)?.sessionId ?? null;
}

/** Pairing-time computer identity, available before bootstrap and offline.
 * This is a connection hint, never a live identity or authorization grant. */
export function pairedComputerId(backend: BackendKey = HOME_BACKEND): string | null {
  const session = readStoredSession(backend);
  if (!session?.sessionId || !session.credential) return null;
  const id = session.backendId;
  return typeof id === 'string' && /^[a-zA-Z0-9_-]{1,128}$/.test(id) ? id : null;
}

/**
 * The grant set the stored paired session holds, or null when this
 * browser holds no paired session — or holds one from a backend too old
 * to publish grants.
 *
 * Null is a distinct answer from `[]` on purpose. `[]` means the backend
 * said "this session was granted nothing"; null means it said nothing at
 * all, and ./scopes.ts falls back to judging the page rather than
 * treating silence as a refusal of every surface.
 *
 * Read on demand rather than cached: the store moves on redemption and
 * on rotation, and the two callers ask at exactly those moments.
 */
export function pairedSessionScopes(
  backend: BackendKey = HOME_BACKEND,
): readonly string[] | null {
  return readStoredSession(backend)?.scopes ?? null;
}

/** Drop the stored session. The device key survives — it names the device, not the session. */
export function clearPairedSession(backend: BackendKey = HOME_BACKEND): void {
  pairingAttempts.delete(backend);
  signedSessionIdByBackend.delete(backend);
  forgetComputerRoutes(backend);
  storeSession(null, backend);
}

function pairedRouteContext(backend: BackendKey): ComputerRouteContext | null {
  if (!isNativeShell()) return null;
  const held = readStoredSession(backend);
  const backendId = held?.backendId || backend;
  if (!held || !backendId) return null;
  const endpoint = new URL(backendUrl('/', backend), globalThis.location?.href).origin;
  const pin = certificatePin(endpoint) || undefined;
  return { backend, sessionId: held.sessionId, backendId, primary: { endpoint, certFingerprint: pin }, current: () => {
    try {
      return readStoredSession(backend)?.sessionId === held.sessionId
        && new URL(backendUrl('/', backend), globalThis.location?.href).origin === endpoint
        && (certificatePin(endpoint) || undefined) === pin;
    } catch { return false; }
  } };
}

/** Only paired traffic can select another verified route. Pairing and passkey
 * sign-in keep their explicitly chosen origin and their existing fetch path. */
export function fetchPairedComputer(backend: BackendKey, fetcher: typeof fetch, input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const context = pairedRouteContext(backend);
  if (!context) return fetcher(input, init);
  const credential = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined)).get(SESSION_CREDENTIAL_HEADER);
  context.beforeRequest = () => {
    if (!context.current() || (credential && readStoredSession(backend)?.credential !== credential)) throw new Error('Computer session changed. Reconnect to continue.');
  };
  return fetchComputerRoute(context, fetcher, input, init);
}

export async function observePairedComputerBootstrap(backend: BackendKey, backendId: unknown, routes: unknown, current: () => boolean = () => true): Promise<void> {
  if (!current() || !isNativeShell() || typeof backendId !== 'string' || !backendId) return;
  const held = readStoredSession(backend);
  if (!held) return;
  if ((held.backendId && held.backendId !== backendId) || (backend !== HOME_BACKEND && backend !== backendId)) throw new Error('This address belongs to a different computer.');
  // Older first-phone slots did not record backendId. An authenticated
  // manifest at their original paired origin supplies it before route use.
  if (!held.backendId) storeSession({ ...held, backendId }, backend);
  const context = pairedRouteContext(backend);
  if (context) await learnComputerRoutes({ ...context, current: () => current() && context.current() }, routes);
}

export function pairedComputerSocketRoute(backend: BackendKey, url: string): { url: string; pin?: string; failed(): void } | null {
  const context = pairedRouteContext(backend);
  const route = context && computerSocketRoute(context, url);
  return route && context ? { ...route, failed: () => failComputerRoute(context, route.url) } : null;
}

export function repairPairedComputerAddress(backend: BackendKey, endpoint: string): Promise<string> {
  const context = pairedRouteContext(backend);
  if (!context) return Promise.reject(new Error('This computer needs a new pairing link before its address can be changed.'));
  return repairComputerAddress(context, endpoint);
}

/** The paired computer's known routes and their last checks in this page. */
export function pairedComputerRoutes(backend: BackendKey): ComputerRouteStatus[] {
  const context = pairedRouteContext(backend);
  if (!context) throw new Error('This computer needs a new pairing link before its addresses can be shown.');
  return computerRoutesSnapshot(context);
}

/** Check now for a paired computer: every route, no credential. */
export function checkPairedComputerRoutes(backend: BackendKey): Promise<ComputerRouteStatus[]> {
  const context = pairedRouteContext(backend);
  if (!context) return Promise.reject(new Error('This computer needs a new pairing link before its addresses can be checked.'));
  return checkComputerRoutes(context);
}

/**
 * Forget the home backend entirely: its session AND where it was.
 *
 * A browser whose credential died is one navigation away from a new
 * pairing link. A shell page is not: its origin is fixed and nothing can
 * be typed into it, so its way back to "scan a code" is to stop knowing
 * where home is, at which point the next boot is a first run again
 * (native/boot.ts). Session first, then the endpoint, so there is never
 * a moment with a credential and nowhere to present it.
 *
 * The detach steps run ahead of both, for the reason
 * `backendAttach.detachAttachedBackend` states about the other door: a
 * phone withdrawing its push registration is a call over the credential
 * being dropped, and there is no later moment at which it can be made.
 */
export function unpairHome(): void {
  runBeforeBackendDetach(HOME_BACKEND);
  clearPairedSession(HOME_BACKEND);
  forgetBackendEndpoint(HOME_BACKEND);
  // A pairing belongs to one computer. Removing the first computer must
  // preserve every other credential, replica, and this frontend's settings.
  purgeClientState(HOME_BACKEND);
}

interface GrantBody {
  sessionId?: string;
  credential?: string;
  expiresAtMs?: number;
  refreshSecret?: string;
  refreshExpiresAtMs?: number;
  awaitingConfirmation?: boolean;
  verificationNumber?: string;
  pairingId?: string;
  reason?: string;
  scopes?: string[];
}

/**
 * The grant set a credential response published, or undefined when it
 * published none. Filters to strings so a value from a backend speaking
 * a shape this build does not know cannot land in storage as one.
 */
function grantedScopesFrom(body: GrantBody): string[] | undefined {
  if (!Array.isArray(body.scopes)) return undefined;
  return body.scopes.filter((scope): scope is string => typeof scope === 'string');
}

async function readGrant(res: Response): Promise<GrantBody> {
  try {
    return (await res.json()) as GrantBody;
  } catch {
    return {};
  }
}

export interface RedemptionOutcome {
  /** The six digits the owner compares against their minting surface. */
  verificationNumber: string;
  sessionId: string;
}

/**
 * Spend the pairing link: mint/reuse the device identifier, present it
 * with the link token, store the (still unactivated) credential pair.
 */
const pairingAttempts = new Map<BackendKey, object>();

/**
 * Whether a pairing redemption for `backend` is still in flight on this
 * page. The one reader is `manifestBackends.storedBackendDescriptors`,
 * which must not judge a slot mid-redemption by the credential it has not
 * stored yet.
 */
export function redemptionInFlight(backend: BackendKey = HOME_BACKEND): boolean {
  return pairingAttempts.has(backend);
}

export async function redeemPairing(
  payload: PairingPayload,
  label: string,
  fetcher: typeof fetch = networkFetch,
  backend: BackendKey = HOME_BACKEND,
  admission: { current: () => boolean; endpoint: string; trust?: PairingTrust } | undefined = undefined,
): Promise<RedemptionOutcome> {
  const attempt = {};
  pairingAttempts.set(backend, attempt);
  const admit = () => {
    if (pairingAttempts.get(backend) !== attempt || (admission && !admission.current())) {
      throw new DOMException('Pairing was canceled or replaced.', 'AbortError');
    }
  };
  try {
    return await redeemPairingIntoSlot(payload, label, fetcher, backend, admit, admission?.endpoint, admission?.trust);
  } finally {
    if (pairingAttempts.get(backend) === attempt) pairingAttempts.delete(backend);
  }
}

async function redeemPairingIntoSlot(
  payload: PairingPayload,
  label: string,
  fetcher: typeof fetch,
  backend: BackendKey,
  admit: () => void,
  endpoint?: string,
  trust?: PairingTrust,
): Promise<RedemptionOutcome> {
  // The one moment a device chooses its kind, and it chooses by what it
  // can do. A page that can sign generates its keypair here and proves it
  // in the redemption itself, so the thumbprint the backend records is
  // derived from a key this page just demonstrated it holds — there is no
  // separate "register the key" step that could be skipped.
  // enrollDeviceKey is the ONLY generation site in the app: everywhere
  // else reads the stored key and answers null when there is none, so a
  // key that went missing can never be silently replaced under a session
  // still bound to the old one. It persists before returning, which is
  // what lets the mint below read it back.
  const proof = (await enrollDeviceKey()) ? await mintDeviceProof('POST', AUTH_PAIR_PATH) : null;
  admit();
  const headers: Record<string, string> = { 'Content-Type': 'application/json' };
  if (proof !== null) headers[DEVICE_KEY_HEADER] = proof;
  // Candidate trust belongs only to this request until the response is admitted.
  const send: typeof fetch = trust?.pin != null
    ? (input, init) => trust.pin ? pinnedFetch(input, init, trust.pin) : globalThis.fetch(input, init)
    : fetcher;
  const res = await send(endpoint ? endpoint + AUTH_PAIR_PATH : authUrl(AUTH_PAIR_PATH, backend), {
    method: 'POST',
    redirect: 'error', credentials: authCredentials(backend),
    headers,
    body: JSON.stringify({
      token: payload.token,
      // Sent only on the bearer path. A signed redemption names its key
      // inside the proof, and the backend ignores this field entirely
      // when one is present, so filling it would be a second and weaker
      // claim about the same fact.
      keyThumbprint: proof === null ? deviceKeyThumbprint() : '',
      label,
      platform: devicePlatform(),
    }),
  });
  const body = await readGrant(res);
  admit();
  if (!res.ok || !body.sessionId || !body.credential) {
    throw new PairingRefusedError('pairing', res, body.reason ?? '');
  }
  // An automatic introduction must not leave a remembered connection after
  // a failed redemption. Commit its address with the admitted credential.
  trust?.commit();
  if (endpoint) storeBackendEndpoint(backend, endpoint);
  storeSession({
    backendId: payload.backendId,
    ownDevice: payload.purpose === 'own-device' || payload.purpose === 'own-introduction',
    refreshRecovery: res.headers.get(REFRESH_RECOVERY_HEADER) === '1',
    sessionId: body.sessionId,
    credential: body.credential,
    expiresAtMs: body.expiresAtMs ?? 0,
    refreshSecret: body.refreshSecret,
    refreshExpiresAtMs: body.refreshExpiresAtMs,
    label,
    scopes: grantedScopesFrom(body),
    proofKind: proof === null ? 'bearer' : 'key',
  }, backend);
  if (proof !== null) signedSessionIdByBackend.set(backend, body.sessionId);
  return {
    verificationNumber: body.verificationNumber ?? '',
    sessionId: body.sessionId,
  };
}

/**
 * Sign this device in with a passkey: no link, no code, no confirmation.
 *
 * It lives beside redemption rather than in ./passkey.ts because what it
 * produces is the same thing redemption produces — a stored session pair
 * on this origin — and one storage writer is what keeps the two from
 * disagreeing about what a paired browser holds. ./passkey.ts owns the
 * ceremony, which is the part that has nothing to do with sessions.
 *
 * The device enrolment is identical too, and for a reason worth keeping in
 * view: a passkey proves the PERSON, while the device row is what a
 * revocation reaches, so a sign-in still generates (or re-presents) this
 * origin's key and proves it on the finish. A session with no device row
 * would be one nothing could withdraw.
 *
 * Unlike pairing there is no verification number and no waiting: the
 * assertion is a signature by a key the owner registered from a surface
 * that already held admin, so the session it mints is live on arrival.
 */
export async function signInWithPasskey(
  label: string,
  fetcher: typeof fetch = networkFetch,
): Promise<void> {
  const begun = await fetcher(authUrl(AUTH_PASSKEY_BEGIN_PATH), {
    method: 'POST',
    redirect: 'error', credentials: homeCredentials(),
  });
  const challenge = (await begun.json().catch(() => ({}))) as
    | (PasskeyChallenge & { reason?: string })
    | undefined;
  if (!begun.ok || !challenge?.ceremonyId) {
    throw new PairingRefusedError('passkey', begun, challenge?.reason ?? '');
  }
  const response = await answerChallenge(challenge, 'get');
  // Enrolled AFTER the assertion, so a person who dismissed the prompt
  // leaves no key behind on a browser that never signed in.
  const proof = (await enrollDeviceKey())
    ? await mintDeviceProof('POST', AUTH_PASSKEY_FINISH_PATH)
    : null;
  const headers: Record<string, string> = { 'Content-Type': 'application/json' };
  if (proof !== null) headers[DEVICE_KEY_HEADER] = proof;
  const res = await fetcher(authUrl(AUTH_PASSKEY_FINISH_PATH), {
    method: 'POST',
    redirect: 'error', credentials: homeCredentials(),
    headers,
    body: JSON.stringify({
      ceremonyId: challenge.ceremonyId,
      // Raw JSON, forwarded unread: the backend's WebAuthn library owns
      // every member and a shape mirrored here would be a second
      // definition of the specification's.
      response: JSON.parse(response) as unknown,
      keyThumbprint: proof === null ? deviceKeyThumbprint() : '',
      label,
      platform: devicePlatform(),
    }),
  });
  const body = await readGrant(res);
  if (!res.ok || !body.sessionId || !body.credential) {
    throw new PairingRefusedError('passkey', res, body.reason ?? '');
  }
  storeSession({
    refreshRecovery: res.headers.get(REFRESH_RECOVERY_HEADER) === '1',
    sessionId: body.sessionId,
    credential: body.credential,
    expiresAtMs: body.expiresAtMs ?? 0,
    refreshSecret: body.refreshSecret,
    refreshExpiresAtMs: body.refreshExpiresAtMs,
    label,
    scopes: grantedScopesFrom(body),
    proofKind: proof === null ? 'bearer' : 'key',
  });
  if (proof !== null) signedSessionIdByBackend.set(HOME_BACKEND, body.sessionId);
}

/**
 * The headers one `/auth/ticket` mint presents. Null when the device
 * cannot sign for a key-bound session — the caller then answers "no
 * ticket", which its own contract already covers.
 *
 * The session is cleared on that path for the same reason renewal does
 * it: a key-bound session with no key never heals, and a dial that keeps
 * retrying one would leave the page reconnecting forever instead of
 * showing the pairing prompt.
 */
async function ticketHeaders(
  held: StoredSession,
  backend: BackendKey,
): Promise<Record<string, string> | null> {
  const keyHeader = await deviceKeyHeader(held, 'POST', AUTH_TICKET_PATH, backend);
  const current = readStoredSession(backend);
  if (!keyHeader) {
    if (sameRenewal(held, current)) clearPairedSession(backend);
    return null;
  }
  if (!current || current.sessionId !== held.sessionId || current.proofKind !== held.proofKind) {
    return null;
  }
  return { [SESSION_CREDENTIAL_HEADER]: current.credential, ...keyHeader };
}

// Single-flight guards, PER BACKEND. Two callers asking at once must
// observe one exchange: a second concurrent renewal would present a spent
// secret and end the session as reuse evidence. Per backend rather than
// global, because two backends' exchanges are unrelated and sharing one
// latch would make a second machine's renewal silently return the first
// machine's answer.
//
// This Map is the IN-REALM half and stays, because it is the cheap one:
// it settles two callers in one page with no storage read at all. The
// cross-context half is ./renewalLease.ts, and it is the half that was
// missing. A second TAB is a second realm, this Map cannot see it, and
// two tabs renewing at once presented the same secret twice and ended the
// session family for both.
const renewalInFlight = new Map<BackendKey, Promise<RenewalResult>>();
const ticketInFlight = new Map<BackendKey, Promise<DialTicketResult>>();

/**
 * Rotate the credential pair. Resolves `{ kind: 'renewed' }` when the stored
 * pair is fresh afterwards, `{ kind: 'ended' }` when no refreshable session
 * remains (cleared on terminal refusal or missing device key), or
 * `{ kind: 'transient' }` when the exchange was inconclusive and the stored
 * session remains intact for retry.
 */
function renewSession(fetcher: typeof fetch, backend: BackendKey): Promise<RenewalResult> {
  const held0 = renewalInFlight.get(backend);
  if (held0) return held0;
  // Read BEFORE the lease is waited on, so what "already moved" means is
  // "moved since this caller decided to renew" rather than "differs from
  // whatever is there now".
  const before = readStoredSession(backend);
  const run = withRenewalLease(renewalLeaseKey(sessionStoreKey(backend)), async (lease): Promise<RenewalResult> => {
    // Re-read INSIDE the lease. Waiting for another context's exchange and
    // then presenting the secret it just spent is the exact failure this
    // guards, and the rotated pair is already in storage by now: every
    // context of this origin shares it, so there is nothing left to do and
    // this caller's answer is the other one's success.
    let held = readStoredSession(backend);
    if (!held?.refreshSecret) return held ? { kind: 'transient' } : { kind: 'ended' };
    if (before?.refreshSecret && refreshedSince(before, held)) return { kind: 'renewed' };
    const currentResult = (): RenewalResult => {
      const now = readStoredSession(backend);
      if (!now) return { kind: 'ended' };
      return refreshedSince(held!, now) ? { kind: 'renewed' } : { kind: 'transient' };
    };
    const owns = (): boolean => lease.held() && sameRenewal(held!, readStoredSession(backend));
    let supported = held.refreshRecovery;
    if (typeof supported !== 'boolean') {
      try {
        // GET cannot spend a secret on this POST-only route. Its existing
        // shell CORS also works on older hosts, whose health route has none.
        const response = await fetchPairedComputer(backend, fetcher, authUrl(AUTH_TOKEN_PATH, backend), { redirect: 'error', credentials: authCredentials(backend) });
        await response.body?.cancel();
        if (response.status !== 405) return { kind: 'transient' };
        supported = response.headers.get(REFRESH_RECOVERY_HEADER) === '1';
      } catch { return { kind: 'transient' }; }
    }
    if (!owns()) return currentResult();
    if (held.pendingNextSecret && !supported) return { kind: 'transient' };
    const path = supported ? AUTH_TOKEN_RECOVER_PATH : AUTH_TOKEN_PATH;
    let keyHeader: Record<string, string> | null;
    try {
      keyHeader = await deviceKeyHeader(held, 'POST', path, backend);
    } catch (err) {
      if (err instanceof DeviceKeyUnavailableError) return { kind: 'transient' };
      throw err;
    }
    if (!owns()) return currentResult();
    if (!keyHeader) {
      clearPairedSession(backend);
      return { kind: 'ended' };
    }
    if (supported && !held.pendingNextSecret) {
      const bytes = crypto.getRandomValues(new Uint8Array(32));
      const next = btoa(String.fromCharCode(...bytes)).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
      const pending = { ...readStoredSession(backend)!, refreshRecovery: true, pendingNextSecret: next };
      storeSession(pending, backend);
      // localStorage can refuse writes. Never spend the old secret unless its
      // recovery state is actually durable and still belongs to this lease.
      if (!lease.held() || !sameRenewal(pending, readStoredSession(backend))) return { kind: 'transient' };
      held = pending;
    }
    let res: Response;
    try {
      res = await fetchPairedComputer(backend, fetcher, authUrl(path, backend), {
        method: 'POST',
        redirect: 'error', credentials: authCredentials(backend),
        headers: { 'Content-Type': 'application/json', ...keyHeader },
        body: JSON.stringify({ refreshSecret: held.refreshSecret, ...(held.pendingNextSecret ? { nextRefreshSecret: held.pendingNextSecret } : {}) }),
      });
    } catch { return currentResult(); }
    const body = await readGrant(res);
    if (!owns()) return currentResult();
    if (!res.ok || !body.sessionId || !body.credential) {
      if (res.status === 401 && isAuthReasonCode(body.reason) && body.reason !== 'refresh_superseded' && !presentAuthReason(body.reason).retryable) {
        clearPairedSession(backend);
        purgeClientState(backend);
        return { kind: 'ended' };
      }
      return { kind: 'transient' };
    }
    if (body.sessionId !== held.sessionId || (held.pendingNextSecret && body.refreshSecret !== held.pendingNextSecret)) return { kind: 'transient' };
    const updated = {
      ...readStoredSession(backend)!,
      credential: body.credential,
      expiresAtMs: body.expiresAtMs ?? 0,
      refreshSecret: body.refreshSecret,
      refreshExpiresAtMs: body.refreshExpiresAtMs,
      refreshRecovery: supported || res.headers.get(REFRESH_RECOVERY_HEADER) === '1',
      pendingNextSecret: undefined,
      scopes: grantedScopesFrom(body) ?? held.scopes,
    };
    storeSession(updated, backend);
    const saved = readStoredSession(backend);
    return sameRenewal(updated, saved) && saved?.credential === updated.credential
      ? { kind: 'renewed' }
      : { kind: 'transient' };
  }).finally(() => {
    renewalInFlight.delete(backend);
  });
  renewalInFlight.set(backend, run);
  return run;
}

/**
 * Whether `now` is a LATER credential pair than `before`: a different
 * refresh secret, or an access credential that expires further out.
 *
 * Both, because either alone answers wrongly for a real case. A backend
 * that rotates only the access half leaves the secret equal, and a clock
 * comparison alone would call a re-read of the same pair progress. What
 * this must never do is answer true for the pair a caller was about to
 * present, since that is what turns "somebody else already renewed" into
 * "renewal succeeded" when nothing happened.
 */
function sameRenewal(before: StoredSession, now: StoredSession | null): boolean {
  return !!now && now.sessionId === before.sessionId && now.refreshSecret === before.refreshSecret && now.pendingNextSecret === before.pendingNextSecret;
}

// Learning a new host capability must not replace changes made during fetch.
function rememberRefreshRecovery(res: Response, observed: StoredSession, backend: BackendKey): void {
  if (res.headers.get(REFRESH_RECOVERY_HEADER) !== '1') return;
  const current = readStoredSession(backend);
  if (current && sameRenewal(observed, current) && current.refreshRecovery !== true) {
    storeSession({ ...current, refreshRecovery: true }, backend);
  }
}

function refreshedSince(before: StoredSession, now: StoredSession): boolean {
  return now.refreshSecret !== before.refreshSecret || now.expiresAtMs > before.expiresAtMs;
}

/**
 * Mint the single-use ticket the WebSocket upgrade names its session
 * with. Null when this browser holds no paired session, or when the
 * backend will not honour the one it holds. The caller distinguishes
 * the two by re-reading the store: a mint that PROVED the session dead
 * cleared it (the dial then proceeds unpaired), while a null with the
 * session still held means unproven — the dial must fail rather than
 * fall back to a page cookie that would name a different session.
 *
 * Also the activation probe: while the owner has not confirmed the
 * pairing, the backend answers 404, and this keeps answering null
 * without clearing anything — the stored credential is real and simply
 * not admitted yet.
 */
/**
 * Mint the single-use ticket the WebSocket upgrade names its session with,
 * returning a discriminated `DialTicketResult` so callers distinguish
 * `minted`, `unpaired`, `ended` (session proved dead and cleared), and
 * `transient` (session still held; retry without falling back to a page cookie).
 */
export function mintDialTicketResult(
  fetcher: typeof fetch = networkFetch,
  backend: BackendKey = HOME_BACKEND,
): Promise<DialTicketResult> {
  const inFlight = ticketInFlight.get(backend);
  if (inFlight) return inFlight;
  const run = (async (): Promise<DialTicketResult> => {
    let held = readStoredSession(backend);
    if (!held) return { kind: 'unpaired' };
    if (renewalDue(held)) {
      const preRenew = await renewSession(fetcher, backend);
      held = readStoredSession(backend);
      if (!held) return { kind: 'ended' };
      if (preRenew.kind === 'ended') return { kind: 'ended' };
    }
    let res: Response;
    try {
      const headers = await ticketHeaders(held, backend);
      if (!headers) return hasPairedSession(backend) ? { kind: 'transient' } : { kind: 'ended' };
      res = await fetchPairedComputer(backend, fetcher, authUrl(AUTH_TICKET_PATH, backend), {
        method: 'POST',
        redirect: 'error', credentials: authCredentials(backend),
        headers,
      });
      if (!res.ok) await res.body?.cancel();
    } catch {
      return { kind: 'transient' };
    }
    rememberRefreshRecovery(res, held, backend);
    if (!res.ok) {
      // Only trigger refresh recovery on auth refusals (401/404): 404 covers
      // both "not admitted yet" (awaiting confirmation) and "not admitted any
      // more" (expired between renewals, revoked). Transient server or rate-
      // limit responses (503/429/5xx) must NOT rotate or wipe a healthy session.
      if (res.status !== 401 && res.status !== 404) {
        return { kind: 'transient' };
      }
      const renewedResult = await renewSession(fetcher, backend);
      if (renewedResult.kind === 'ended') {
        return { kind: 'ended' };
      }
      if (renewedResult.kind === 'renewed') {
        const renewed = readStoredSession(backend);
        if (!renewed) return { kind: 'ended' };
        try {
          // A FRESH proof: the one the first attempt sent is spent, and
          // re-sending it would be refused as a replay.
          const headers = await ticketHeaders(renewed, backend);
          if (!headers) return hasPairedSession(backend) ? { kind: 'transient' } : { kind: 'ended' };
          const retry = await fetchPairedComputer(backend, fetcher, authUrl(AUTH_TICKET_PATH, backend), {
            method: 'POST',
            redirect: 'error', credentials: authCredentials(backend),
            headers,
          });
          if (!retry.ok) await retry.body?.cancel();
          rememberRefreshRecovery(retry, renewed, backend);
          if (retry.ok) {
            const grant = (await retry.json()) as { ticket?: string };
            return grant.ticket ? { kind: 'minted', ticket: grant.ticket } : { kind: 'transient' };
          }
        } catch {
          return { kind: 'transient' };
        }
      }
      return hasPairedSession(backend) ? { kind: 'transient' } : { kind: 'ended' };
    }
    const grant = (await res.json()) as { ticket?: string };
    return grant.ticket ? { kind: 'minted', ticket: grant.ticket } : { kind: 'transient' };
  })().finally(() => {
    ticketInFlight.delete(backend);
  });
  ticketInFlight.set(backend, run);
  return run;
}

/**
 * Convenience wrapper over `mintDialTicketResult` returning the ticket string
 * or null. Prefer `mintDialTicketResult` when distinguishing `ended` from
 * `transient`.
 */
export async function mintDialTicket(
  fetcher: typeof fetch = networkFetch,
  backend: BackendKey = HOME_BACKEND,
): Promise<string | null> {
  const result = await mintDialTicketResult(fetcher, backend);
  return result.kind === 'minted' ? result.ticket : null;
}

/**
 * Whether the stored session is admitted yet: the pairing screen's
 * confirmation probe. True the moment the owner confirms; false while
 * pending, and false-forever once the confirm window lapses — the
 * caller owns the deadline, this owns one probe.
 */
export async function probeActivation(
  fetcher: typeof fetch = networkFetch,
  backend: BackendKey = HOME_BACKEND,
): Promise<boolean> {
  const held = readStoredSession(backend);
  if (!held) return false;
  let res: Response;
  try {
    const headers = await ticketHeaders(held, backend);
    if (!headers) return false;
    res = await fetchPairedComputer(backend, fetcher, authUrl(AUTH_TICKET_PATH, backend), {
      method: 'POST',
      redirect: 'error', credentials: authCredentials(backend),
      headers,
    });
    // Activation needs only the status, including while confirmation is pending.
    await res.body?.cancel();
  } catch {
    return false;
  }
  if (!res.ok) return false;
  // The probe minted a real ticket; it goes unused and lapses in
  // seconds, which the ticket book prices in (mint evicts, TTL sweeps).
  return true;
}
