import { errString } from '../utils/errors';
import { ignoreRejection, ignoreThrow } from '../utils/ignoreFailure';
import { createLifetime } from '../utils/lifetime';
// Native connection routes are frontend metadata, bound to one pairing. They
// never share a storage write or lock with credential renewal. Every delayed
// result rechecks that pairing before publishing or saving an address.
import type { BackendKey } from './backendKey';
import { computerRouteCheckOutcome, computerRouteKind, mergeComputerRoutes, repairComputerRouteCandidates, type ComputerRoute, type ComputerRouteOutcome, type ComputerRouteStatus } from './computerRoute';
import { canVerifyComputerRoutes, verifyComputerRoute } from '../native/computerRouteProbe';
import { noVerifiedRouteSentence } from './disconnectWording';
import { pinnedFetch } from '../native/networkHttp';

export interface ComputerRouteContext {
  backend: BackendKey;
  sessionId: string;
  backendId: string;
  primary: ComputerRoute;
  current(): boolean;
  beforeRequest?(): void;
}
interface Profile {
  sessionId: string;
  backendId: string;
  primary: ComputerRoute;
  routes: ComputerRoute[];
  lastEndpoint?: string;
}
interface State {
  context: ComputerRouteContext;
  profile: Profile;
  active: ComputerRoute;
  failed: boolean;
  revision: number;
  selection?: Promise<ComputerRoute>;
  cancel?: AbortController;
  retryAt: number;
  /** Each known route's last health check. Never saved: a new state (a
   * reopened page, a re-pairing) starts unchecked. Pruned with the routes. */
  outcomes: Map<string, RouteCheck>;
}
interface RouteCheck { outcome: ComputerRouteOutcome; detail: string; at: number }

// Match the native connection budget: DNS and a cold VPN path may take
// several seconds. Racing routes still returns immediately on first success.
const ROUTE_PROBE_TIMEOUT_MS = 20_000;
// How long the verified just-failed route waits for an alternative before it
// is reused. Preferring alternatives is real — a middlebox can serve health
// checks while dropping sockets, so the route that just failed a live request
// is the least trustworthy verified candidate — but holding its verified
// answer until dead candidates burn the whole deadline turned every tailnet
// flap into a 20-second reconnect stall. Mirrors deviceclient's grace.
const ROUTE_FALLBACK_GRACE_MS = 1_000;
const KEY = 'agent-overflow:computerRoutes:';
const states = new Map<BackendKey, State>();
const responseURLs = new WeakMap<Response, string>();
const routeKey = (route: ComputerRoute) => `${route.endpoint} ${route.certFingerprint || ''}`;
const sameRoute = (a: ComputerRoute, b: ComputerRoute) => a.endpoint === b.endpoint && (a.certFingerprint || '') === (b.certFingerprint || '');
const bound = (profile: Profile, context: ComputerRouteContext) => profile.sessionId === context.sessionId && profile.backendId === context.backendId && sameRoute(profile.primary, context.primary);

function readProfile(context: ComputerRouteContext): Profile {
  const empty: Profile = { sessionId: context.sessionId, backendId: context.backendId, primary: context.primary, routes: [] };
  try {
    const raw = localStorage.getItem(KEY + encodeURIComponent(context.backend));
    if (raw && raw.length <= 64 * 1024) {
      const profile = JSON.parse(raw) as Profile;
      if (profile?.primary && bound(profile, context)) return { ...profile, routes: mergeComputerRoutes([], profile.routes) };
    }
  } catch { return empty; }
  return empty;
}

function stateFor(context: ComputerRouteContext): State {
  let state = states.get(context.backend);
  if (!state || !bound(state.profile, context)) {
    state?.cancel?.abort();
    const profile = readProfile(context);
    const active = profile.routes.find((route) => route.endpoint === profile.lastEndpoint) ?? context.primary;
    state = { context, profile, active, failed: !sameRoute(active, context.primary), revision: 0, retryAt: 0, outcomes: new Map() };
    states.set(context.backend, state);
  }
  return state;
}

function save(state: State): void {
  if (!state.context.current() || states.get(state.context.backend) !== state) throw new Error('Computer pairing changed. Reconnect to continue.');
  const raw = JSON.stringify(state.profile);
  const key = KEY + encodeURIComponent(state.context.backend);
  localStorage.setItem(key, raw);
  if (localStorage.getItem(key) !== raw) throw new Error('Could not save this computer’s connection addresses.');
}

/** Every route this computer is reached at: the original pairing address
 * first (an advertised trust update for its origin takes its place), then
 * the alternatives. Mirrors deviceclient's listLocked. */
function knownRoutes(profile: Profile, primary: ComputerRoute): ComputerRoute[] {
  const original = profile.routes.find((route) => route.endpoint === primary.endpoint) ?? primary;
  return [original, ...profile.routes.filter((route) => route !== original)];
}

/** Keeps a finished check of a route. A check its own race cancelled is no
 * outcome; one its deadline ended timed out. A route the profile dropped
 * meanwhile goes with the next learn's pruning. */
function recordCheck(state: State, route: ComputerRoute, error: unknown, timedOut: boolean, signal: AbortSignal): void {
  let check: { outcome: ComputerRouteOutcome; detail: string };
  if (error === undefined) check = { outcome: 'ok', detail: '' };
  else if (signal.aborted) {
    if (!timedOut) return;
    check = { outcome: 'timeout', detail: '' };
  } else check = computerRouteCheckOutcome(error, route);
  state.outcomes.set(routeKey(route), { ...check, at: Date.now() });
}

function pruneChecks(state: State): void {
  const known = new Set(knownRoutes(state.profile, state.context.primary).map(routeKey));
  for (const key of state.outcomes.keys()) if (!known.has(key)) state.outcomes.delete(key);
}

function assertCurrent(state: State): void {
  if (!state.context.current() || states.get(state.context.backend) !== state) throw new Error('Computer pairing changed. Reconnect to continue.');
}

async function choose(state: State): Promise<ComputerRoute> {
  assertCurrent(state);
  if (!state.failed) return state.active;
  if (state.profile.routes.length === 0) {
    // Older hosts have no alternate-route contract. Keep their ordinary
    // reconnect path; a previous socket failure cannot latch it closed.
    state.failed = false;
    return state.active;
  }
  if (state.selection) return state.selection;
  if (Date.now() < state.retryAt) throw new Error(noVerifiedRouteSentence(state.context.backend));
  const controller = new AbortController();
  state.cancel = controller;
  let timedOut = false;
  // The selection's deadline, fallback grace and abort, released together when it settles.
  const life = createLifetime();
  life.timeout(() => { timedOut = true; controller.abort(); }, ROUTE_PROBE_TIMEOUT_MS);
  life.add(() => controller.abort());
  const revision = state.revision;
  const routes = [...state.profile.routes];
  if (!routes.some((route) => route.endpoint === state.context.primary.endpoint)) routes.push(state.context.primary);
  const previous = state.active;
  state.selection = (async () => {
    // The first verified ALTERNATIVE wins immediately. The route that just
    // failed a live request is the least trustworthy verified candidate (a
    // middlebox can serve health checks while dropping sockets), so it is
    // answered as the fallback — once every other candidate settles or a
    // short grace passes, whichever is first. A dead address cannot win,
    // and dead addresses hanging toward the deadline cannot starve the one
    // route that works: after a tailnet flap the tailnet route verifies in
    // a second while unroutable LAN candidates hang.
    const check = async (route: ComputerRoute) => {
      try {
        await verifyComputerRoute(route, state.context.backendId, controller.signal);
      } catch (error) {
        recordCheck(state, route, error, timedOut, controller.signal);
        throw error;
      }
      recordCheck(state, route, undefined, timedOut, controller.signal);
      return route;
    };
    let grace: (() => void) | undefined;
    const selected = await new Promise<ComputerRoute | undefined>((resolve) => {
      let fallback: ComputerRoute | undefined;
      let pending = routes.length;
      for (const route of routes) {
        const probed = check(route).then((verified) => {
          if (sameRoute(verified, previous) && routes.length > 1) {
            fallback = verified;
            grace ??= life.timeout(() => resolve(fallback), ROUTE_FALLBACK_GRACE_MS);
          } else {
            resolve(verified);
          }
        });
        void ignoreRejection(probed, 'best-effort').then(() => { if (--pending === 0) resolve(fallback); });
      }
    }).finally(() => grace?.());
    assertCurrent(state);
    if (state.revision !== revision) throw new Error('Computer addresses changed while checking the connection. Retry.');
    if (!selected) throw new Error(noVerifiedRouteSentence(state.context.backend));
    state.active = selected;
    state.failed = false;
    state.profile.lastEndpoint = selected.endpoint;
    // A full storage device does not invalidate a verified, already trusted
    // route. Its saved candidates survive; only the last-working hint is lost.
    ignoreThrow(() => save(state), 'best-effort');
    return selected;
  })().catch((error) => { state.retryAt = Date.now() + 250; throw error; }).finally(() => {
    life.dispose();
    state.selection = undefined;
    state.cancel = undefined;
  });
  return state.selection;
}

function waitForRoute(state: State, signal?: AbortSignal | null): Promise<ComputerRoute> {
  if (signal?.aborted) return Promise.reject(signal.reason);
  const selection = choose(state);
  if (!signal) return selection;
  return new Promise((resolve, reject) => {
    const aborted = () => reject(signal.reason);
    signal.addEventListener('abort', aborted, { once: true });
    selection.then(resolve, reject).finally(() => signal.removeEventListener('abort', aborted));
  });
}

/** A request that failed before it left this page: no route was chosen, or
 * the pairing or session it was made under changed. Nothing reached the
 * computer, so the caller knows its effect did not happen. */
export class RequestNotSentError extends Error {
  constructor(cause: unknown) {
    super(errString(cause), { cause });
    this.name = 'RequestNotSentError';
  }
}

/** What a failure before the request left is thrown as: the abort itself,
 * or `RequestNotSentError`. */
function notSent(signal: AbortSignal | null | undefined, err: unknown): unknown {
  return signal?.aborted ? err : new RequestNotSentError(err);
}

/** Called only for a paired computer, never for invitation redemption or an
 * external URL. A failed request is surfaced once; the next one selects.
 *
 * Must keep true, on every branch:
 * - The last check of the pairing and session (`assertCurrent`,
 *   `context.current()`, the abort, `context.beforeRequest`) and the call of
 *   the transport run in one synchronous turn: nothing awaits between them,
 *   so a pairing change cannot land after the check and before the send.
 * - A failure before the request leaves, the last check included, is
 *   `RequestNotSentError`; an abort is thrown as the abort. */
export async function fetchComputerRoute(context: ComputerRouteContext, fetcher: typeof fetch, input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const signal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
  let verified: boolean;
  try {
    verified = context.primary.endpoint.startsWith('https://') && await canVerifyComputerRoutes();
  } catch (err) {
    throw notSent(signal, err);
  }
  if (!verified) {
    try {
      const targetUrl = new URL(input instanceof Request ? input.url : String(input), globalThis.location?.href);
      if (targetUrl.origin !== context.primary.endpoint || targetUrl.username || targetUrl.password) {
        throw new Error('Request does not belong to this computer.');
      }
      if (!context.current()) throw new Error('Computer pairing changed. Reconnect to continue.');
      signal?.throwIfAborted();
      context.beforeRequest?.();
    } catch (err) {
      throw notSent(signal, err);
    }
    return fetcher(input, init);
  }
  let url: URL;
  let state: State;
  let selected: ComputerRoute;
  let redirected: string | Request;
  try {
    url = new URL(input instanceof Request ? input.url : String(input), globalThis.location?.href);
    if (url.origin !== context.primary.endpoint || url.username || url.password) throw new Error('Request does not belong to this computer.');
    state = stateFor(context);
    selected = await waitForRoute(state, signal);
    // The last check: from here to the send, nothing awaits.
    assertCurrent(state);
    if (!context.current()) throw new Error('Computer pairing changed. Reconnect to continue.');
    signal?.throwIfAborted();
    context.beforeRequest?.();
    // URL.host does not clear an existing explicit port when the new host
    // uses its default. Replace the port too (LAN :60522 → HTTPS/WSS :443).
    const target = new URL(selected.endpoint);
    url.protocol = target.protocol; url.host = target.host; url.port = target.port;
    redirected = input instanceof Request ? new Request(url, input) : url.href;
  } catch (err) {
    throw notSent(signal, err);
  }
  try {
    const response = sameRoute(selected, context.primary) ? await fetcher(redirected, init)
      : selected.certFingerprint ? await pinnedFetch(redirected, init, selected.certFingerprint)
      : await globalThis.fetch(redirected, init);
    responseURLs.set(response, url.href);
    if (response.status >= 500 && sameRoute(state.active, selected)) state.failed = true;
    return response;
  } catch (error) {
    if (!signal?.aborted && sameRoute(state.active, selected)) state.failed = true;
    throw error;
  }
}

/** The actual response origin is captured before another request can switch
 * routes. Bootstrap checks its socket URL against this same snapshot. */
export function computerResponseURL(response: Response, requested: string): string { return responseURLs.get(response) ?? requested; }

export async function learnComputerRoutes(context: ComputerRouteContext, advertised: unknown): Promise<void> {
  if (!context.primary.endpoint.startsWith('https://') || !await canVerifyComputerRoutes()) return;
  if (!context.current()) return;
  const state = stateFor(context);
  const routes = mergeComputerRoutes(state.profile.routes, advertised);
  if (JSON.stringify(routes) === JSON.stringify(state.profile.routes)) return;
  state.profile = { ...state.profile, routes };
  pruneChecks(state);
  // These addresses came from an authenticated manifest. A full storage
  // device may lose the hint on reopening, but cannot block this connection.
  ignoreThrow(() => save(state), 'best-effort');
  state.revision++;
  state.retryAt = 0;
  const updated = routes.find((route) => route.endpoint === state.active.endpoint);
  if (updated && !sameRoute(updated, state.active)) state.failed = true;
}

/** Bootstrap already selected and verified the route. Socket creation stays
 * synchronous and keeps the same session ticket, path and query. */
export function computerSocketRoute(context: ComputerRouteContext, input: string): { url: string; pin?: string } | null {
  const state = states.get(context.backend);
  if (!state || !bound(state.profile, context)) return null;
  assertCurrent(state);
  if (state.failed) throw new Error('This computer’s address needs verification. Reconnect to continue.');
  const url = new URL(input);
  if (url.username || url.password || url.hash || url.protocol !== 'wss:') throw new Error('Invalid computer socket address.');
  const origin = url.origin.replace(/^wss:/, 'https:');
  if (origin !== context.primary.endpoint && !state.profile.routes.some((route) => route.endpoint === origin)) throw new Error('Socket does not belong to this computer.');
  const target = new URL(state.active.endpoint);
  url.protocol = 'wss:'; url.host = target.host; url.port = target.port;
  return { url: url.href, pin: state.active.certFingerprint };
}

export function failComputerRoute(context: ComputerRouteContext, input: string): void {
  const state = states.get(context.backend);
  if (!state || !bound(state.profile, context) || !context.current()) return;
  const origin = new URL(input).origin.replace(/^wss:/, 'https:');
  if (origin === state.active.endpoint) state.failed = true;
}

export function forgetComputerRoutes(backend: BackendKey): void {
  states.get(backend)?.cancel?.abort();
  states.delete(backend);
  ignoreThrow(() => localStorage.removeItem(KEY + encodeURIComponent(backend)), 'best-effort');
}

/** Unlike passive advertisements, a user-requested address repair only
 * succeeds after the verified address has been saved for the next launch. */
export async function repairComputerAddress(context: ComputerRouteContext, endpoint: string): Promise<string> {
  if (!await canVerifyComputerRoutes()) throw new Error('Install the latest Android APK to verify a new computer address.');
  const state = stateFor(context);
  assertCurrent(state);
  const candidates = repairComputerRouteCandidates(context.primary, state.profile.routes, endpoint);
  const controller = new AbortController();
  const life = createLifetime();
  life.timeout(() => controller.abort(), ROUTE_PROBE_TIMEOUT_MS);
  life.add(() => controller.abort());
  let verified: ComputerRoute | undefined;
  try {
    for (const candidate of candidates) {
      try {
        await verifyComputerRoute(candidate, context.backendId, controller.signal);
        verified = candidate;
        break;
      } catch {
        if (controller.signal.aborted) break;
      }
    }
  } finally { life.dispose(); }
  if (!verified) throw new Error('Could not verify this computer at that address. Check that it is running and reachable.');
  assertCurrent(state);
  const allowed = repairComputerRouteCandidates(context.primary, state.profile.routes, endpoint);
  if (!allowed.some((candidate) => sameRoute(candidate, verified!))) throw new Error('Computer certificate trust changed while checking. Retry.');
  const previous = state.profile;
  state.profile = { ...previous, routes: mergeComputerRoutes(previous.routes, [verified]), lastEndpoint: verified.endpoint };
  try { save(state); } catch (error) { state.profile = previous; throw error; }
  pruneChecks(state);
  state.outcomes.set(routeKey(verified), { outcome: 'ok', detail: '', at: Date.now() });
  state.revision++;
  state.active = verified;
  state.failed = false;
  state.retryAt = 0;
  state.cancel?.abort();
  return verified.endpoint;
}

function snapshot(profile: Profile, primary: ComputerRoute, active: ComputerRoute, outcomes: ReadonlyMap<string, RouteCheck>): ComputerRouteStatus[] {
  return knownRoutes(profile, primary).map((route) => {
    const check = outcomes.get(routeKey(route));
    return {
      endpoint: route.endpoint,
      kind: computerRouteKind(route.endpoint),
      ...(route.endpoint === primary.endpoint ? { original: true } : {}),
      ...(route.endpoint === active.endpoint ? { inUse: true } : {}),
      ...(check ? { outcome: check.outcome, ...(check.detail ? { detail: check.detail } : {}), checkedAtMs: check.at } : {}),
    };
  });
}

/** Every known route of one paired computer, the one in use marked, each
 * with its last check in this page. A pure read: it creates no selection
 * state, so a computer this page reaches without route selection (an older
 * APK, a plain-HTTP pairing) keeps its ordinary socket path, which a held
 * state would otherwise take over (`computerSocketRoute`). */
export function computerRoutesSnapshot(context: ComputerRouteContext): ComputerRouteStatus[] {
  if (!context.current()) throw new Error('Computer pairing changed. Reconnect to continue.');
  const held = states.get(context.backend);
  if (held && bound(held.profile, context)) return snapshot(held.profile, context.primary, held.active, held.outcomes);
  const profile = readProfile(context);
  const active = profile.routes.find((route) => route.endpoint === profile.lastEndpoint) ?? context.primary;
  return snapshot(profile, context.primary, active, new Map());
}

/** Check now: verifies every known route at once without a credential, under
 * the selection deadline, and records each outcome. Changes neither the
 * route in use nor the saved profile, pairing or credential; the next
 * connection selects as it always does. */
export async function checkComputerRoutes(context: ComputerRouteContext): Promise<ComputerRouteStatus[]> {
  // The gate fetchComputerRoute applies before route selection holds state.
  if (!context.primary.endpoint.startsWith('https://')) throw new Error('This computer is paired at an address without HTTPS, so its addresses cannot be checked.');
  if (!await canVerifyComputerRoutes()) throw new Error('Install the latest Android APK to check this computer’s addresses.');
  const state = stateFor(context);
  assertCurrent(state);
  const controller = new AbortController();
  let timedOut = false;
  const life = createLifetime();
  life.timeout(() => { timedOut = true; controller.abort(); }, ROUTE_PROBE_TIMEOUT_MS);
  life.add(() => controller.abort());
  try {
    await Promise.all(knownRoutes(state.profile, context.primary).map(async (route) => {
      try {
        await verifyComputerRoute(route, context.backendId, controller.signal);
        recordCheck(state, route, undefined, timedOut, controller.signal);
      } catch (error) {
        recordCheck(state, route, error, timedOut, controller.signal);
      }
    }));
  } finally { life.dispose(); }
  assertCurrent(state);
  return snapshot(state.profile, context.primary, state.active, state.outcomes);
}
