// transportStatus is a runes-backed mirror of the wsClient's connection
// state. We expose the snapshot as $state so the App-level connection
// banner re-renders when the transport flips between connected /
// reconnecting / disconnected without each consumer re-implementing the
// onStatusChange subscription.
//
// The store subscribes at module load so the first $derived consumer
// can read the snapshot without triggering a state mutation inside the
// derive. Subscribing lazily from getTransportStatus would re-mutate
// `snapshot` synchronously on first read (the wsClient calls the
// handler immediately with the seeded snapshot) and that's forbidden
// inside a derive.
//
// **One status per attached backend, and the HOME one is the one every
// existing reader gets.** A connection's status is a fact about that
// socket, so a second attached backend has a second one — but the
// full-width transport banner is reserved for the VISIBLE thread's own
// backend dropping (spec §10, "Reachability is ambient, not modal"), and
// in a single-backend app that is home. Every function below therefore
// keeps its shape and keeps answering for home; the keyed reads are new
// names beside them, and the per-backend boxes are a
// `keyedSignalRegistry` so one machine's reconnect does not wake a
// surface rendering another's.

import {
  attachedBackends,
  backendById,
  onBackendsChanged,
} from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { harnessInterval } from '../transport/harnessMode';
import { dispatchRefusalKind, parseDispatchMark } from '../transport/dispatchRefusal';
import { protocolMismatchFromHello, sameProtocolMismatch } from '../transport/protocol';
import { createKeyedSignalRegistry } from './keyedSignalRegistry.svelte';
import {
  DisconnectedError,
  TransportError,
  UNREACHABLE_SETTLE_MS,
  isProtocolMismatchError,
  isTransportOutage,
  wsClient,
  type ProtocolMismatch,
  type TransportHello,
  type TransportStatusSnapshot,
} from '../transport/wsClient';
import { createStore } from '../utils/store.svelte';

const DISCONNECTED: TransportStatusSnapshot = { status: 'disconnected', nextAttemptAt: null };

const store = createStore();
// One box per attached backend. Home is mirrored into it as well as into
// `snapshot` below, so a surface that asks by id gets the same answer the
// banner does rather than a second, subtly-later copy.
const statusByBackend = createKeyedSignalRegistry<TransportStatusSnapshot>(DISCONNECTED);
// Home's connection is the page's own socket, which outlives a reset, so the
// reset keeps home's box (below) and the snapshot restores from it.
const snapshot = store.raw<TransportStatusSnapshot>(() => statusByBackend.get(HOME_BACKEND));

type TransportStatusListener = (snapshot: TransportStatusSnapshot) => void;

// Filled by other modules' wiring and by surfaces while they listen.
const edgeListeners = store.registry(new Set<TransportStatusListener>());

function publish(next: TransportStatusSnapshot): void {
  snapshot.current = next;
  for (const listener of edgeListeners) listener(next);
}

wsClient.onStatusChange(publish);

export function getTransportStatus(): TransportStatusSnapshot {
  return snapshot.current;
}

// ---------------------------------------------------------------------------
// Per-backend status
// ---------------------------------------------------------------------------

// The same shape for the hello frame, and for the same reason: it is one
// fact per connection, and the shell's bundle sync reads every attached
// backend's rather than home's alone.
const helloByBackend = createKeyedSignalRegistry<TransportHello | null>(null);
const protocolMismatchByBackend = createKeyedSignalRegistry<ProtocolMismatch | null>(null);
// Mirrors the attached backends through the onBackendsChanged wiring below,
// which outlives a reset: clearing it would orphan a live socket's
// subscription that nothing makes again.
const backendStatusSubscriptions = new Map<BackendKey, () => void>();

type BackendHelloListener = (backendId: BackendKey, hello: TransportHello | null) => void;
type BackendProtocolMismatchListener = (backendId: BackendKey, mismatch: ProtocolMismatch | null) => void;

// Declared here rather than beside `onBackendHelloChange` below, because
// the module-load sweep publishes into it: a `const` further down the
// file would be in its temporal dead zone when the first hello lands. It and
// the status listeners are filled by other modules' wiring and by surfaces
// while they listen.
const helloEdgeListeners = store.registry(new Set<BackendHelloListener>());
const protocolMismatchEdgeListeners = store.registry(new Set<BackendProtocolMismatchListener>());
type BackendStatusListener = (backend: BackendKey, status: TransportStatusSnapshot) => void;
const backendStatusListeners = store.registry(new Set<BackendStatusListener>());

// Whether each attached computer has been in an outage
// (`isTransportOutage`) for UNREACHABLE_SETTLE_MS without a break. A
// computer that answered and is still starting is not in one, and neither
// is a first connect still in flight; either clears the count. Everything that shows a computer as unreachable without
// being asked waits for it: the rows that dim or relabel its threads, a
// paired computer's banner, and the Projects list, which stops waiting for
// that computer's lists before it says it is empty. So a connection that
// drops for a moment, or keeps dropping and coming back, changes nothing on
// screen. The composer does not wait: a message cannot be sent the moment
// the computer is unreachable. The transport refuses calls on the same
// measure (transport/wsClient.ts UNREACHABLE_SETTLE_MS).
export { UNREACHABLE_SETTLE_MS };
const unreachableSettled = createKeyedSignalRegistry<boolean>(false);
/** Each computer's armed settle timer, as its release. */
const settleTimers = store.collection(new Map<BackendKey, () => void>());
// A reset forgets every hello and settled outage, and the status of every
// computer but home, silently: a status edge here would reach every
// listener as a reconnect. The subscriptions stay: they follow the attached
// backends, whose next edge fills the boxes again.
store.onReset(() => {
  const home = statusByBackend.get(HOME_BACKEND);
  statusByBackend.reset();
  statusByBackend.set(HOME_BACKEND, home);
  helloByBackend.reset();
  protocolMismatchByBackend.reset();
  unreachableSettled.reset();
});

function trackReachability(id: BackendKey, next: TransportStatusSnapshot): void {
  if (!isTransportOutage(next.status)) {
    forgetReachability(id);
    return;
  }
  if (settleTimers.has(id) || unreachableSettled.get(id)) return;
  settleTimers.set(id, store.lifetime.timeout(() => {
    settleTimers.delete(id);
    unreachableSettled.set(id, true);
  }, harnessInterval('unreachable-settle', UNREACHABLE_SETTLE_MS)));
}

function forgetReachability(id: BackendKey): void {
  settleTimers.get(id)?.();
  settleTimers.delete(id);
  unreachableSettled.set(id, false);
}

/**
 * Whether `backendId` has been unreachable for UNREACHABLE_SETTLE_MS without
 * a break. Reactive on that computer's box alone.
 */
export function backendUnreachableSettled(backendId: BackendKey): boolean {
  return unreachableSettled.get(backendId);
}

function publishBackendStatus(id: BackendKey, next: TransportStatusSnapshot): void {
  trackReachability(id, next);
  const previous = statusByBackend.get(id);
  statusByBackend.set(id, next);
  if (previous.status === next.status) return;
  for (const listener of backendStatusListeners) {
    try { listener(id, next); }
    catch (err) { console.warn('transportStatus: a status listener threw', err); }
  }
}

/** Connection edges for entity resources. Initial state is read per key. */
export function onBackendStatusChange(listener: BackendStatusListener): () => void {
  backendStatusListeners.add(listener);
  return () => { backendStatusListeners.delete(listener); };
}

function publishHello(id: BackendKey, next: TransportHello | null): void {
  for (const listener of helloEdgeListeners) {
    try {
      listener(id, next);
    } catch (err) {
      console.warn('transportStatus: a hello listener threw', err);
    }
  }
}

function publishProtocolMismatch(id: BackendKey, next: ProtocolMismatch | null): void {
  for (const listener of protocolMismatchEdgeListeners) {
    try {
      listener(id, next);
    } catch (err) {
      console.warn('transportStatus: a protocol mismatch listener threw', err);
    }
  }
}

function watchBackendStatus(id: BackendKey): void {
  if (backendStatusSubscriptions.has(id)) return;
  const client = backendById(id)?.client;
  if (client === undefined) return;
  const cancelStatus = client.onStatusChange((next) => {
    publishBackendStatus(id, next);
  });
  const cancelHello = client.onHelloChange((next) => {
    const prevMismatch = protocolMismatchByBackend.get(id);
    const nextMismatch = protocolMismatchFromHello(next);
    protocolMismatchByBackend.set(id, nextMismatch);
    helloByBackend.set(id, next);
    if (!sameProtocolMismatch(prevMismatch, nextMismatch)) {
      publishProtocolMismatch(id, nextMismatch);
    }
    publishHello(id, next);
  });
  backendStatusSubscriptions.set(id, () => {
    cancelStatus();
    cancelHello();
  });
}

function syncBackendStatusSubscriptions(): void {
  const live = new Set<BackendKey>();
  for (const backend of attachedBackends()) {
    live.add(backend.id);
    watchBackendStatus(backend.id);
  }
  for (const [id, cancel] of backendStatusSubscriptions) {
    if (live.has(id)) continue;
    cancel();
    backendStatusSubscriptions.delete(id);
    publishBackendStatus(id, DISCONNECTED);
    forgetReachability(id);
    unreachableSettled.drop(id);
    statusByBackend.drop(id);
    helloByBackend.drop(id);
    publishHello(id, null);
    protocolMismatchByBackend.drop(id);
    publishProtocolMismatch(id, null);
  }
}

// The transport's registry, not another store: followed from module load,
// as the page's own socket is above.
onBackendsChanged(syncBackendStatusSubscriptions);
syncBackendStatusSubscriptions();

/**
 * One backend's connection state. Reactive on that backend's box alone, so
 * a machine reconnecting does not invalidate a surface rendering another.
 *
 * Omitting the id answers for the page's own backend, which is what
 * `getTransportStatus()` answers and what the banner renders.
 */
export function getTransportStatusFor(
  backendId: BackendKey = HOME_BACKEND,
): TransportStatusSnapshot {
  return statusByBackend.get(backendId);
}

/**
 * Whether any attached backend is reporting that it is starting
 * (status 'starting', with its report in the snapshot's `startup`).
 */
export function anyBackendStarting(): boolean {
  return attachedBackends().some((entry) => statusByBackend.get(entry.id).status === 'starting');
}

/**
 * One backend's hello, or null before it has sent one. Reactive on that
 * backend's box alone.
 *
 * Omitting the id answers for the page's own backend, which is what
 * `getTransportHello()` answers.
 */
export function getTransportHelloFor(
  backendId: BackendKey = HOME_BACKEND,
): TransportHello | null {
  return helloByBackend.get(backendId);
}

/**
 * Subscribe to every attached backend's hello, imperatively.
 *
 * Fires once per attached backend with what it has said so far — which
 * may be null — and then on every change, including the null a detached
 * backend publishes on its way out.
 *
 * This is the door the shell's bundle sync uses, and it is here rather
 * than in `native/` because a wire subscription belongs in `stores/`
 * (frontend/AGENTS.md, and `lib/architecture.test.ts` rule 2). For
 * RENDERING, read `getTransportHelloFor()` from a `$derived`; this is
 * for a consumer that acts on the edge and paints nothing.
 */
export function onBackendHelloChange(listener: BackendHelloListener): () => void {
  for (const backend of attachedBackends()) {
    listener(backend.id, helloByBackend.get(backend.id));
  }
  helloEdgeListeners.add(listener);
  return () => {
    helloEdgeListeners.delete(listener);
  };
}

/**
 * One backend's wire protocol mismatch verdict, or null when compatible or
 * before hello has arrived. Reactive on that backend's box alone.
 */
export function getProtocolMismatchFor(
  backendId: BackendKey = HOME_BACKEND,
): ProtocolMismatch | null {
  return protocolMismatchByBackend.get(backendId);
}

/**
 * Subscribe to wire protocol mismatch changes for every attached backend.
 * Fires synchronously with each backend's current verdict, then on every change.
 */
export function onBackendProtocolMismatchChange(
  listener: BackendProtocolMismatchListener,
): () => void {
  for (const backend of attachedBackends()) {
    listener(backend.id, protocolMismatchByBackend.get(backend.id));
  }
  protocolMismatchEdgeListeners.add(listener);
  return () => {
    protocolMismatchEdgeListeners.delete(listener);
  };
}

export { isProtocolMismatchError, type ProtocolMismatch };

// The hello frame's contents, mirrored into runes for the same reason as
// the status snapshot: it changes on a connection edge, and consumers
// render from it. Subscribed at module load so a $derived can read it
// without mutating state inside a derive.
const hello = store.raw<TransportHello | null>(() => null);

wsClient.onHelloChange((next) => {
  hello.current = next;
});

/** What the attached backend said about itself, or null before any hello
 *  has arrived. Reactive; safe to read from a `$derived`. */
export function getTransportHello(): TransportHello | null {
  return hello.current;
}

/**
 * Whether the attached backend advertises `capability`.
 *
 * The one compatibility question feature code is allowed to ask. No
 * hello and an unrecognised name both answer false, so a feature
 * degrades rather than being attempted against a backend that cannot
 * serve it. Reactive, unlike `wsClient.hasCapability`, so a UI written
 * against it re-evaluates when a reconnect lands on a backend with a
 * different answer.
 *
 * There is deliberately no protocol-version accessor here: gating on a
 * version guesses at what a number implies, gating on a flag asks
 * (docs/specs/remote-access.md §9). A flag is also never authorization —
 * the backend re-checks every RPC regardless.
 */
export function backendHasCapability(capability: string): boolean {
  return hello.current?.capabilities.includes(capability) ?? false;
}

/**
 * Subscribe to connection-state changes imperatively. Fires once
 * immediately with the current snapshot, then on every change.
 *
 * For RENDERING, read `getTransportStatus()` from a `$derived` — that is the
 * reactive surface. This is for stores that must act on the EDGE: a
 * reconnect silently invalidates every subscription the backend was holding
 * for the old socket, so the owning store has to re-acquire them. An
 * `$effect` would work but needs an owning root and only fires a microtask
 * later, which is pure overhead for a listener that renders nothing.
 */
export function onTransportStatusChange(listener: TransportStatusListener): () => void {
  listener(snapshot.current);
  edgeListeners.add(listener);
  return () => {
    edgeListeners.delete(listener);
  };
}

/**
 * Test seam: drive the connection snapshot without a live socket, through
 * the same publish path the wsClient uses so edge listeners see it.
 *
 * The unit suite has no transport, so the module-load snapshot is
 * `disconnected` — which is not the state any test means to exercise.
 * `src/test/setup.ts` pins it to `connected` before each test; tests that
 * care about an outage drive it themselves.
 */
export function __setTransportStatusForTest(next: TransportStatusSnapshot): void {
  publishBackendStatus(HOME_BACKEND, next);
  publish(next);
}

export function __setBackendStatusForTest(id: BackendKey, next: TransportStatusSnapshot): void {
  publishBackendStatus(id, next);
}

/**
 * Whether a call failed before anything left this page: its computer's
 * outage was settled, so the transport refused it at once (reason
 * `offline`, transport/wsClient.ts). A write refused so did not happen, and
 * there is no outcome to ask the computer for.
 */
export function isUnsentConnectionFailure(err: unknown): boolean {
  return err instanceof DisconnectedError && err.reason === 'offline';
}

/**
 * Whether an RPC rejection means "the wire broke", as opposed to "the
 * backend answered and refused".
 *
 * The distinction matters to any caller whose RPC has side effects: a
 * refusal is a definite "nothing happened", while a transport-class
 * failure leaves the caller epistemically crash-equivalent — the request
 * may have been fully executed on the far side and only its answer lost.
 * A timed-out RPC is in the same class for a stronger reason: the server
 * is still holding it, so it can complete AFTER the rejection.
 *
 * Feature code classifies through this predicate rather than importing
 * the transport's error classes, which stay behind `stores/` per
 * `frontend/AGENTS.md`.
 */
export function isTransportClassError(err: unknown): boolean {
  return err instanceof DisconnectedError
    || (err instanceof TransportError && err.code === 'timeout');
}

/**
 * Whether an RPC rejection leaves the call's FATE UNKNOWN in the strong
 * sense: the socket broke while the request was outstanding, the transport
 * has already spent whatever retry the call was allowed
 * (`RETRY_ON_TRANSIENT_CLOSE`), and nothing on this side can say whether the
 * far end ran it.
 *
 * Narrower than `isTransportClassError` on purpose. That predicate answers
 * "is this the wire rather than a refusal", which is what a re-fetching store
 * needs. This one is for a caller whose action CANNOT be repeated safely
 * without asking a person — today, the composer's send — so it excludes the
 * TERMINAL disconnects (the client closing, a dead credential, pairing
 * required): those end the session rather than interrupting one call, and the
 * user is about to be shown a much larger problem than one message.
 */
export function isUndeliveredSendError(err: unknown): boolean {
  return err instanceof DisconnectedError && !err.terminal;
}

/** Whether the backend completed the RPC with a safe-to-retry transient error. */
export function isTemporarilyUnavailableError(err: unknown): boolean {
  return err instanceof TransportError && err.code === 'temporarily_unavailable';
}

/**
 * Whether an RPC rejection means "this backend exposes no such method to
 * this caller".
 *
 * One wire shape covers two causes, deliberately: a genuinely
 * unregistered method, and a method on a host-tooling receiver (the
 * harness's, registered `RegisterOptions{LocalOnly: true}`) refused to a
 * non-loopback peer. `internal/transport/dispatcher.go` returns the
 * identical `method_not_found` envelope for both so a scanner cannot
 * fingerprint which receivers exist. Only the harness bridge calls that
 * receiver, and only from a loopback page, so in the product the code
 * means the computer runs a different release. The error's message
 * already says so (transport/dispatchRefusal.ts): a caller with a
 * fallback (`orOlder`) or a passive read that goes quiet branches on this,
 * and any other caller shows the error as it is.
 *
 * Only the connected computer's own refusal counts: the frame's dispatch
 * mark, or an older release's exact text (transport/dispatchRefusal.ts). A
 * method that forwarded another computer's refusal under the same code ran
 * here and failed.
 *
 * It is NOT how an ordinary App method is refused for want of a grant:
 * that is `scope_required`, which names the missing capability and is
 * presented by ./transport/scopeRefusal.ts. A surface that wants to
 * degrade quietly on either reads both.
 *
 * The discriminator is the dispatch mark, or for a release before it the
 * whole of its dispatcher's text, never the code alone. Every other
 * failure carries a different code — a method that returned an error is
 * `method_error`, a decode failure is `bad_params`, an RPC timeout is
 * `timeout`, and a dead socket rejects with `DisconnectedError` (no code
 * at all) — so this cannot swallow a real backend or network failure.
 *
 * Duck-typed on `code` rather than `instanceof TransportError` so a
 * rejection that crossed a serialization boundary still classifies.
 *
 * Feature code classifies through this predicate rather than importing
 * the transport's error classes, which stay behind `stores/` per
 * `frontend/AGENTS.md`.
 */
export function isMethodUnavailableError(err: unknown): boolean {
  if (err instanceof TransportError) return err.dispatchRefusal === 'unsupported';
  if (typeof err !== 'object' || err === null) return false;
  const { code, message, dispatch } = err as { code?: unknown; message?: unknown; dispatch?: unknown };
  return dispatchRefusalKind(code, typeof message === 'string' ? message : '', parseDispatchMark(dispatch)) === 'unsupported';
}

/**
 * Resolves the next time the transport is connected — immediately when it
 * already is. One-shot: the subscription is dropped as soon as it fires,
 * so a caller awaiting it cannot leak a handler across reconnect cycles.
 *
 * Never rejects. A transport that never comes back leaves the promise
 * pending forever, which is the honest answer for "do this once we can
 * talk to the backend again" — the caller has nothing to do meanwhile.
 */
export function whenTransportConnected(backend?: BackendKey, signal?: AbortSignal): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    let unsubscribe: (() => void) | undefined;
    let settled = false;
    const finish = (error?: unknown) => {
      if (settled) return;
      settled = true;
      unsubscribe?.();
      signal?.removeEventListener('abort', abort);
      if (error) reject(error); else resolve();
    };
    const abort = () => finish(signal?.reason ?? new Error('Connection wait cancelled'));
    if (signal?.aborted) { abort(); return; }
    signal?.addEventListener('abort', abort, { once: true });
    if (backend !== undefined) {
      unsubscribe = onBackendStatusChange((id, next) => {
        if (id === backend && next.status === 'connected') finish();
      });
      if (getTransportStatusFor(backend).status === 'connected') finish();
    } else {
      unsubscribe = wsClient.onStatusChange((next) => {
        if (next.status === 'connected') finish();
      });
    }
    if (settled) unsubscribe();
  });
}

/** Force a reconnect attempt immediately. Wired to the banner's "Retry"
 * button; safe to call when already connected (no-op). This is also the
 * only way out of the terminal 'unauthorized' state — it un-latches the
 * client for one user-initiated attempt — so keep it reachable from any
 * surface that renders that state. */
export function retryTransport(): void {
  wsClient.triggerReconnect();
}

/**
 * Re-attach after this browser acquired a session it did not have — a
 * passkey sign-in from the terminal-refusal banner, the same way the
 * pairing screen re-attaches after redemption.
 *
 * Deliberately the SAME call rather than a second recovery path: the
 * socket that is up (or latched) predates the credential and would carry
 * the wrong identity, and the awaited settle is what stops the boot
 * fan-out being issued against a transport mid-transition
 * (transport/AGENTS.md § redialAfterPairing is AWAITED).
 */
export function redialAfterSignIn(): Promise<void> {
  return wsClient.redialAfterPairing();
}

/**
 * Test seam: drive the hello snapshot without a live socket. The unit
 * suite has no transport, so nothing would ever populate it; a test that
 * exercises a capability-gated path sets what it needs.
 */
export function __setTransportHelloForTest(next: TransportHello | null, backend: BackendKey = HOME_BACKEND): void {
  if (backend === HOME_BACKEND) hello.current = next;
  helloByBackend.set(backend, next);
}
