// Long-lived WebSocket client for one backend. The shim in ./runtime.ts
// re-exports the @wailsio/runtime surface and routes every call through
// a client, so the same generated bindings and event-store code work in
// a Wails webview and against a remote HTTP+WS server.
//
// Wire protocol is defined in /internal/transport/frame.go; the frame
// shapes live in ./frames.ts. Frames are JSON text messages of these
// shapes:
//
//   Client → Server:
//     {type:"rpc", id, methodId?, method?, params:[...]}
//     {type:"replay", lastSeqByChannel:{...}}
//
//   Server → Client:
//     {type:"rpc", id, result?}                              // success
//     {type:"rpc", id, error:{code, message}}                // error
//     {type:"event", channel, seq, data, gap?}               // push
//     {type:"batch", events:[{channel,seq,data,gap?},...]}   // coalesced push
//     {type:"replay", id?}                                  // replay complete
//     {type:"ping"}                                         // keepalive heartbeat
//
// The client owns:
//   - Its WebSocket connection and its lifecycle.
//   - In-flight RPC tracking, by request id.
//   - Per-channel last-seen seq: the replay-on-reconnect cursor, the
//     dedup check, AND mid-connection drop detection (a forward skip in
//     the seq of a channel we already saw on THIS connection means the
//     server's non-blocking fanout dropped what sat between).
//   - Subscriber fanout (Events.On registers here; the transport pumps
//     incoming event frames into the registered handlers).
//
// ./backends.ts holds one client per attached backend.

import { errString } from '../utils/errors';
import { presentAuthReason } from './authReason';
import { parseErrorDetail, type ErrorDetail } from './errorDetail';
import {
  captureRefusingComputer,
  dispatchDiagnostic,
  dispatchRefusalKind,
  dispatchRefusalMessage,
  forwardedRefusal,
  parseDispatchMark,
  UNREADABLE_SENTENCE,
  UNSUPPORTED_SENTENCE,
  type DispatchRefusalKind,
} from './dispatchRefusal';
import { createNetworkSocket } from './networkSocket';
import { networkFetch } from './networkFetch';
import { DamagedTrustError } from '../native/networkTrust';
import { documentHidden } from '../utils/pageVisibility';
import {
  type Bootstrap,
  BootstrapRejectedError,
  defaultBootstrap,
  pageServedOverLoopback,
} from './bootstrap';
import {
  type ClientFrame,
  MAX_REPLAY_CHANNELS,
  type ClientRPCFrame,
  type ClientWatchFrame,
  type LeaseState,
  type WatchScope,
  type ServerEventFrame,
  type ServerHelloFrame,
  type ServerRPCFrame,
  type ServerFrame,
  clampString,
  extractRpcIdFromOversizedFrame,
} from './frames';
import { isEntityFilteredChannel } from './entityFilteredChannels';
import { isNullablePayloadEventChannel } from '../generated/eventContracts';
import {
  DEFAULT_METHOD_BUDGET_MS,
  METHOD_ANSWER_MARGIN_MS,
  METHOD_BUDGETS_MS,
  isBridgeMethod,
} from './methodRoutes';
import {
  BRIDGE_EVENT_CHANNELS,
  protocolMismatchErrorMessage,
  protocolMismatchFromHello,
  type ProtocolMismatch,
} from './protocol';
import {
  RECONNECT_FLOOR_MS,
  RECONNECT_INITIAL_MS,
  RECONNECT_MAX_LOCAL_MS,
  RECONNECT_MAX_REMOTE_MS,
  REPLAY_RETIRED_WARNING,
  REPLAY_TIMEOUT_MS,
  RPC_TIMEOUT_MS,
  STALE_CHECK_INTERVAL_MS,
  STALE_TRAFFIC_THRESHOLD_MS,
} from '../pageTiming';
import { getConnectionId, getDeviceId } from './clientIdentity';
import { hasPairedSession, mintDialTicketResult, renewPairedSessionIfDue, type DialTicketResult } from './deviceSession';
import { HOME_BACKEND, type BackendKey } from './backendKey';
import { harnessInterval } from './harnessMode';
import { disconnectSentence, type DisconnectReason } from './disconnectWording';
import { homeWsUrl } from './homeEndpoint';
import { refreshGrantedScopes } from './scopes';
import { randomId } from '../utils/randomId';
import { createLifetime, type Lifetime, type WebSocketEventTarget } from '../utils/lifetime';
import { ignoreRejection, ignoreThrow } from '../utils/ignoreFailure';
import { ReplayBuffer } from './replayBuffer';
import { parseBootFailures, sameBootFailures, type BootFailure } from './bootFailures';
import { mergeComputerRoutes, type ComputerRoute } from './computerRoute';
import {
  BackendStartingError,
  sameTransportStartup,
  transportStartup,
  type StartupProgress,
  type TransportStartup,
} from './startupProgress';

/**
 * Append this screen's identity to the upgrade URL. Kept as a function rather
 * than a captured constant so a reconnect after a device-id change (the launcher
 * pinning a bucket via ?cid=) uses the current value.
 *
 * Failing to parse the URL is not fatal: the identity is an attribution
 * nicety, and refusing to connect over it would trade a working session for a
 * missing label.
 */
function withClientIdentity(wsUrl: string): string {
  try {
    const url = new URL(wsUrl);
    url.searchParams.set('did', getDeviceId());
    url.searchParams.set('conn', getConnectionId());
    return url.toString();
  } catch {
    return wsUrl;
  }
}

// The socket's timers live in pageTiming.ts, which the end-to-end suite
// reads too; they are re-exported here so the transport's callers and
// tests derive boundaries from the same source rather than hard-coding
// numerals.
//
// Every elapsed-time check here reads Date.now(), not nowMs(): watchdog
// silence, replay and RPC deadlines, backoff stability, demand floors,
// dormancy and sleep gaps must all count time the OS spent suspended,
// which performance.now() does not on WebKit, Linux or Android.
export {
  RECONNECT_FLOOR_MS,
  RECONNECT_INITIAL_MS,
  RECONNECT_MAX_LOCAL_MS,
  RECONNECT_MAX_REMOTE_MS,
  REPLAY_TIMEOUT_MS,
  RPC_TIMEOUT_MS,
  STALE_CHECK_INTERVAL_MS,
  STALE_TRAFFIC_THRESHOLD_MS,
};
// Paired-session renewal. The backend judges every call on the session's
// current access window, and an open socket outlives one (15 minutes for
// a browser). Each tick renews the stored session once it is inside
// deviceSession's renewal margin, so the socket stays authorized without
// a re-dial. Coarse on purpose: the check is one localStorage read.
export const SESSION_RENEWAL_CHECK_INTERVAL_MS = 30_000;
// Consecutive close-before-open failures that invalidate the cached
// bootstrap (see preOpenFailures).
export const BOOTSTRAP_INVALIDATE_AFTER_FAILURES = 2;
// How often the sleep-gap watcher samples Date.now() while a reconnect is
// queued, and how large a wall-clock jump counts as OS sleep/suspension.
// The threshold sits safely above Chrome/Safari's 1-minute hidden-tab timer
// throttling so background tabs never false-trigger while real laptop/phone
// sleeps reset the ladder immediately on wake.
export const SLEEP_WATCH_INTERVAL_MS = 10_000;
export const SLEEP_GAP_THRESHOLD_MS = 90_000;

// How long a connection must survive before it counts as STABLE and
// earns a backoff reset. Resetting on `open` alone let an
// accept-then-immediately-close server (a backend that upgrades then
// dies on the first frame, a relay that tears the tunnel down right
// after the handshake) pin the delay at the 50ms jitter floor — a 10Hz
// connect storm that looks like a working reconnect ladder. A
// connection that lasted this long proves the far side was actually
// serving, which is what the ladder is supposed to measure.
export const BACKOFF_RESET_AFTER_MS = 30_000;
// How long an outage lasts before it counts as settled: the computer is
// shown as unreachable (stores/transportStatus.svelte.ts) and a call to it
// is refused at once instead of waiting on another attempt (sendRPC). A
// connection that drops for a moment, or a backend restarting, stays
// under it, so calls made meanwhile wait and then go through.
//
// Thirty seconds is the reconnect ladder's own measure of a connection
// that held (BACKOFF_RESET_AFTER_MS) and its longest wait between attempts
// to a remote computer (RECONNECT_MAX_REMOTE_MS). A harness boot may
// shorten it ('unreachable-settle').
export const UNREACHABLE_SETTLE_MS = 30_000;
// How many floor-delay retries an outage gets for sockets that OPENED and
// then died inside the stability window. A completed upgrade proves route,
// credential and ticket all work, so the likely cause is a transient reset
// under an established connection (a phone's VPN rebuilding its tunnel as
// Tailscale settles) — worth two immediate retries before the ladder
// treats it as the accept-then-close storm and climbs. Refilled only by a
// connection that stays up past BACKOFF_RESET_AFTER_MS.
export const OPEN_FLAP_FAST_RETRIES = 2;
// How long the ladder may climb before it goes DORMANT.
//
// The exponential ladder is sized for an outage measured in seconds: a
// relay flap, a backend restart, a laptop lid. Five minutes of unbroken
// failure is a different situation — the backend is off, the machine is
// asleep, the phone left the network — and nothing about dialing it every
// 30 seconds for the rest of the day helps. On a phone it is the opposite
// of help: a radio wake per attempt, all night.
//
// Dormancy is about DIALING and nothing else. No client is sent less, no
// surface renders differently, nothing is skipped because something is
// off-view — the connection that does come up carries exactly what it
// always did.
export const DORMANT_AFTER_MS = 5 * 60_000;
// The dormant cadence: one probe, this far apart, forever. Deliberately
// flat rather than a continued doubling — an hour-long backoff would mean a
// backend that came back at minute 6 stays unnoticed until minute 60, and
// the whole point of still probing is that this state is recoverable
// without the user doing anything.
export const DORMANT_PROBE_MS = 5 * 60_000;
// Spread the probes of several clients that went dormant together (a relay
// dying takes every attached backend's ladder with it) so they do not all
// dial on the same second.
export const DORMANT_PROBE_JITTER_MS = 30_000;
// How often a client asks a starting backend again. A starting report
// proves the backend is up, so this is a flat poll rather than a rung of
// the reconnect ladder: the first attempt after the backend becomes ready
// connects within this interval.
export const STARTING_POLL_MS = 500;
// How long redialAfterPairing waits for the transport to become usable
// before handing back anyway. The app mounts on the other side of that
// call, so the wait has to be long enough to cover a manifest fetch, a
// ticket mint and an upgrade over a phone's link, and short enough that
// an unreachable backend does not strand the person on the pairing
// screen. Past it the app mounts into its ordinary reconnecting state,
// which is the designed surface for a backend that is not answering.
export const REDIAL_SETTLE_BUDGET_MS = 5_000;
const TRANSPORT_GAP_CHANNEL = 'transport:gap';
// Cap matches server-side MaxReplayChannels (frame.go) so the replay
// frame can't exceed the wire limit.
export { MAX_REPLAY_CHANNELS } from './frames';

// Mirrors internal/transport/frame.go MaxWatchThreads. A set past this is
// refused by the backend, so the client checks it rather than sending one.
export const MAX_WATCH_THREADS = 256;
// Mirrors internal/transport/frame.go MaxWatchThreadIDBytes, which bounds
// every id a watch set, and so a gap's thread list, can hold.
const MAX_WATCH_THREAD_ID_LENGTH = 256;
// Mirrors internal/transport/frame.go MaxWatchScopes: the pairs one watch
// frame names. A larger set is stated compactly (composeWatchScopes).
export const MAX_WATCH_SCOPES = 256;

// sameStringList compares two already-sorted lists elementwise. The watch
// set is small (panes on a screen), so a loop beats building a Set per
// composition change on what is a per-pane-open path.
function sameStringList(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

const utf8 = new TextEncoder();

// The backend bounds an id in BYTES; only an id long enough to exceed the
// bound in some encoding pays for measuring.
function withinWatchIdBound(id: string): boolean {
  if (id.length > MAX_WATCH_THREAD_ID_LENGTH) return false;
  return id.length * 3 <= MAX_WATCH_THREAD_ID_LENGTH
    || utf8.encode(id).byteLength <= MAX_WATCH_THREAD_ID_LENGTH;
}

// The scope half of a watch: sorted and deduped like the thread half, so the
// dedup compare is a sequence equality. Any set is stated: past
// MAX_WATCH_SCOPES pairs, the threads with the most open scopes are named
// whole in `scopeThreads`, which admits every scope of a thread, until the
// pairs left fit; a scope root past the id bound names its thread whole
// too. The compact form costs those threads' other scopes, never a surface
// that stops receiving. `null` is a set with a scope thread id past the
// bound, or more whole threads than MAX_WATCH_THREADS, neither of which a
// real screen reaches (the watched threads bound both); the frame then
// omits the field, which the backend reads as "every scope of a watched
// thread". An empty id names no transcript and is dropped rather than
// sent: the backend refuses the whole frame for one.
type WatchScopeSet = { scopes: WatchScope[]; scopeThreads: string[]; keys: string[] } | null;

function composeWatchScopes(scopes: readonly WatchScope[]): WatchScopeSet {
  const rootsByThread = new Map<string, Set<string>>();
  const whole = new Set<string>();
  for (const scope of scopes) {
    if (!scope.threadId || !scope.scopeRootId) continue;
    if (!withinWatchIdBound(scope.threadId)) return null;
    if (!withinWatchIdBound(scope.scopeRootId)) whole.add(scope.threadId);
    let roots = rootsByThread.get(scope.threadId);
    if (!roots) rootsByThread.set(scope.threadId, roots = new Set());
    roots.add(scope.scopeRootId);
  }
  let pairs = 0;
  for (const [threadId, roots] of rootsByThread) {
    if (!whole.has(threadId)) pairs += roots.size;
  }
  if (pairs > MAX_WATCH_SCOPES) {
    const heaviest = [...rootsByThread]
      .filter(([threadId]) => !whole.has(threadId))
      .sort(([a, aRoots], [b, bRoots]) => bRoots.size - aRoots.size || (a < b ? -1 : a > b ? 1 : 0));
    for (const [threadId, roots] of heaviest) {
      if (pairs <= MAX_WATCH_SCOPES) break;
      whole.add(threadId);
      pairs -= roots.size;
    }
  }
  if (whole.size > MAX_WATCH_THREADS) return null;
  const byKey = new Map<string, WatchScope>();
  for (const [threadId, roots] of rootsByThread) {
    if (whole.has(threadId)) continue;
    for (const scopeRootId of roots) byKey.set(`${threadId}\u0000${scopeRootId}`, { threadId, scopeRootId });
  }
  const keys = [...byKey.keys()].sort();
  return { scopes: keys.map(key => byKey.get(key)!), scopeThreads: [...whole].sort(), keys };
}

function sameWatchScopes(a: WatchScopeSet, b: WatchScopeSet): boolean {
  if (a === null || b === null) return a === b;
  return sameStringList(a.keys, b.keys) && sameStringList(a.scopeThreads, b.scopeThreads);
}

function watchFrame(watch: { threads: string[]; scopes: WatchScopeSet }): ClientWatchFrame {
  if (watch.scopes === null) return { type: 'watch', threads: watch.threads };
  return watch.scopes.scopeThreads.length === 0
    ? { type: 'watch', threads: watch.threads, scopes: watch.scopes.scopes }
    : { type: 'watch', threads: watch.threads, scopes: watch.scopes.scopes, scopeThreads: watch.scopes.scopeThreads };
}
// Native notification activation can arrive before the SPA makes its first
// WS connection (notably a cold launch from a Windows toast). Seed this
// channel at sequence zero so the first replay request drains the transport
// ring into eventsNotification's bounded pre-hydration queue.
const NOTIFICATION_ACTIVATED_CHANNEL = 'notification:activated';
const NOTIFICATION_ACTIVATION_SEQ_KEY = 'ao:notification-activation-seq';
let notificationCheckpointLoadWarningLogged = false;
let notificationCheckpointStoreWarningLogged = false;
const MAX_TRACKED_REPLAY_CHANNELS = MAX_REPLAY_CHANNELS - 1;
// Defensive cap on outstanding client RPCs, written or queued. At 10_000,
// something pathological is happening.
export const MAX_PENDING_RPCS = 10_000;
// How many RPC frames one socket may have written and unanswered. The
// server refuses a call above DefaultMaxConcurrentRPCs
// (internal/transport/conn.go) with client_overloaded, and it writes a
// reply before it releases that call's slot, so a client that refills a
// slot on reply at exactly the server's cap can still be refused. Calls
// past this wait in PendingRPCs and are written as answers arrive. A
// contract test keeps it below the server's value.
export const MAX_WIRE_RPCS = 48;
// Protects the main thread from oversized server frames.
// Symmetric with the server's DefaultReadLimit
// (internal/transport/conn.go) so a frame that fits the server cap
// also fits the client cap — keep both values in lockstep. 75 MiB is
// sized for the worst legitimate load: a long thread's
// ListThreadSliceAround response (items.meta + payload metadata across
// a whole window), where spending the memory once per thread switch
// is the right tradeoff vs. forcing pagination on every load.
export const MAX_FRAME_BYTES = 75 * 1024 * 1024;
// Matches the server's DefaultInboundReadLimit (internal/transport/conn.go):
// any outbound client frame above this would trigger WebSocket close 1009
// (StatusMessageTooBig) and disconnect every surface sharing this socket.
// Rejecting locally before ws.send fails only the oversized RPC and keeps the
// shared connection alive for subsequent calls.
export const MAX_OUTBOUND_FRAME_BYTES = 16 * 1024 * 1024;

// DisconnectedErrorInit carries the preserved cause of a transport
// failure onto the error the caller sees. Every field is optional: a
// path that knows nothing (a client closed under it) supplies none.
export interface DisconnectedErrorInit {
  /** WebSocket close code, when a close event produced this failure. */
  closeCode?: number;
  /** Close reason verbatim from the peer. Remote text — clamped before
   *  it reaches the message. */
  closeReason?: string;
  /** The error underneath: a socket `error` event, a thrown WebSocket
   *  constructor, or the bootstrap rejection that stopped the attempt. */
  cause?: unknown;
  /** True when the automatic reconnect ladder is STOPPED, so nothing
   *  will retry the work behind this call without user action. False
   *  during an ordinary reconnect, where the entity stores' suspension
   *  re-sources every key on the next connect. */
  terminal?: boolean;
  /** The computer whose connection failed. With it, `message` is the
   *  sentence ./disconnectWording.ts words for `reason`, naming that
   *  computer. */
  backend?: BackendKey;
  /** Why, for the sentence. Defaults to `lost`. */
  reason?: DisconnectReason;
}

// Close reasons are peer-supplied text that lands in logs, toasts, and
// the diagnostics sink. The WS spec caps a reason at 123 UTF-8 bytes, so
// this only ever truncates a peer that does not conform.
const CLOSE_REASON_MAX = 123;

// Distinct kinds of unrecognized wire input tracked for the debug tally.
// Bounded because the kind label can be a frame type the peer chose: a
// backend naming a new type on every frame must not be able to grow the
// map. Past the cap the total still counts.
const MAX_TRACKED_UNKNOWN_KINDS = 8;
// Kind labels come off the wire, so they are clamped before they reach a
// console line or the stats object.
const UNKNOWN_KIND_LABEL_MAX = 64;

// DisconnectedError is what we reject pending RPCs with when the socket
// closes underneath them. Subclassing Error keeps `instanceof` checks
// working at call sites; the `name` field is what most frontend code
// branches on.
//
// Around 150 call sites render a failure as `err.message`, so the message
// is what a person reads: for an error the transport raised about one
// computer (`backend`), the sentence that names it (./disconnectWording.ts),
// so no surface shows a connection failure without saying which computer.
// The CAUSE (the transport's own account, close code, peer reason, the
// underlying error's prose) is `diagnostic`, which error reports list
// under Details (utils/errorReport.ts) and logs print. An error built
// without a backend (a store's own check) keeps the caller's message as
// both. `cause` and the discrete fields remain for callers that branch
// rather than render.
export class DisconnectedError extends Error {
  /** WS close code when a close event produced this, else undefined. */
  readonly closeCode: number | undefined;
  /** Clamped close reason when the peer supplied one. */
  readonly closeReason: string | undefined;
  /** See DisconnectedErrorInit.terminal. */
  readonly terminal: boolean;
  /** The computer whose connection failed, when the transport knows it. */
  readonly backend: BackendKey | undefined;
  /** Why the sentence says what it does; set with `backend`. */
  readonly reason: DisconnectReason | undefined;
  /** The transport's technical account of the failure, for Details and logs. */
  readonly diagnostic: string;

  constructor(message = 'transport disconnected', init: DisconnectedErrorInit = {}) {
    const diagnostic = describeDisconnect(message, init);
    const { backend } = init;
    const reason = backend === undefined ? undefined : init.reason ?? 'lost';
    super(backend === undefined ? diagnostic : disconnectSentence(reason ?? 'lost', backend), { cause: init.cause });
    this.name = 'DisconnectedError';
    this.closeCode = init.closeCode;
    this.closeReason = init.closeReason === undefined
      ? undefined
      : clampString(init.closeReason, CLOSE_REASON_MAX);
    this.terminal = init.terminal === true;
    this.backend = backend;
    this.reason = reason;
    this.diagnostic = diagnostic;
  }
}

// describeDisconnect renders the preserved cause into the message. Kept
// out of the constructor body so the no-detail case (the common one)
// returns the caller's own string without building anything.
function describeDisconnect(message: string, init: DisconnectedErrorInit): string {
  const reason = init.closeReason === undefined || init.closeReason === ''
    ? ''
    : clampString(init.closeReason, CLOSE_REASON_MAX);
  // Comma, not colon, between code and reason. `userFacingError` strips
  // everything before the last ": " to unwrap Go-style error chains, so a
  // colon here would render this as "Backend restarting)" — the cause
  // shorn of what it is the cause OF, plus a stray bracket. The formatter
  // is right for wrapped errors; this string just must not look like one.
  if (init.closeCode !== undefined) {
    return reason === ''
      ? `${message} (code ${init.closeCode})`
      : `${message} (code ${init.closeCode}, ${reason})`;
  }
  if (reason !== '') return `${message} (${reason})`;
  // No close detail: fall back to the underlying error's own prose so a
  // thrown constructor or a failed manifest fetch still names itself.
  if (init.cause instanceof Error && init.cause.message !== '') {
    return `${message}: ${clampString(init.cause.message)}`;
  }
  return message;
}

// RetryOnTransientCloseEntry names ONE RPC the client may re-send once
// after a transient socket close instead of rejecting it.
//
// This is a seam, not a policy. A blanket "retry on disconnect" is
// forbidden by construction: an RPC that reached the backend may have
// executed, so retrying a lost ANSWER would duplicate the ACTION —
// exactly the crash-equivalence that `isTransportClassError` exists to
// warn callers about. An entry is admissible only when the call is
// idempotent on the backend AND its loss falls inside a KNOWN transient
// window — the bundle-swap reconnect of docs/specs/remote-access.md §9,
// where a just-updated backend drops every socket seconds after serving
// it.
//
// Match by `methodId` for generated bindings (which never carry a name)
// or by `method` for the by-name call sites. `why` is the decision and is
// mandatory: an entry nobody can justify in one sentence does not belong.
export interface RetryOnTransientCloseEntry {
  methodId?: number;
  method?: string;
  why: string;
}

// The production allowlist. Three entries, and the rule that admitted them
// is the one stated above: a call is admissible only when it is IDEMPOTENT
// ON THE BACKEND. These are, and not by luck — each send carries a
// client-minted `sendId` and the backend answers a repeated id from the
// record the first arrival left behind, without sending anything
// (internal/app/app_send_idempotency.go); a composer shell command carries
// a `runId` the backend answers the same way (internal/shellrun). The retry re-sends the RETAINED
// frame, so the id is the same one; a retry that rebuilt its options would
// mint a second id and defeat the whole mechanism.
//
// They are also the calls where the weaker guarantee is worth having: a
// send whose socket died is indistinguishable, on this side, from one that
// never landed, so without a retry the composer has to ask a person to
// decide — which is what `composerSend.ts` does when the retry ALSO fails.
//
// Everything else stays out. Every store that must survive a reconnect
// does so through the suspend/re-source observable
// (stores/entityStore.svelte.ts), which re-asks for CURRENT state rather
// than replaying a stale request.
export const RETRY_ON_TRANSIENT_CLOSE: readonly RetryOnTransientCloseEntry[] = Object.freeze([
  {
    methodId: 3632185196,
    why: 'SendMessageWithOptions carries a client-minted sendId; a repeated arrival is answered from the message it already created',
  },
  {
    methodId: 1034543696,
    why: 'RegisterQueueItem carries the same sendId and is answered from the durable queue row the first arrival wrote',
  },
  {
    methodId: 651196145,
    why: 'RunThreadShellCommand carries a client-minted runId; a repeated arrival is answered from the running command, the message it became, or how the run settled',
  },
]);

// matchesRetryAllowlist answers whether a dispatch spec is on `list`.
// Consulted once per RPC at DISPATCH time, never on the close path, so
// a non-retryable call never retains its frame (see PendingFlight.retry).
function matchesRetryAllowlist(
  list: readonly RetryOnTransientCloseEntry[],
  spec: { methodId?: number; method?: string },
): boolean {
  if (list.length === 0) return false;
  for (const entry of list) {
    if (entry.methodId !== undefined && entry.methodId === spec.methodId) return true;
    if (entry.method !== undefined && entry.method === spec.method) return true;
  }
  return false;
}

// TransportError wraps a server-side FrameError. The `code` is exposed
// so callers can branch on the stable token strings declared in
// internal/transport/frame.go (method_not_found, bad_params,
// temporarily_unavailable, etc).
export class TransportError extends Error {
  code: string;
  // Local deadline on a silent socket still recovering its event stream.
  // A timeout returned by the peer never sets this.
  silentReplay = false;
  // reason is set only on code 'auth_failed' and names which credential
  // check refused the call. authReason.ts translates it for the message.
  reason?: string;
  // scope is set only on code 'scope_required' and names the capability
  // this session was not granted (./scopes.ts's set). Same shape and same
  // rule as reason: prose is redacted for a non-loopback caller, so the
  // field is the whole answer, and ./scopeRefusal.ts is the one place it
  // becomes a sentence.
  scope?: string;
  /** Registry key of the backend that returned this error. */
  readonly backend: BackendKey;
  transfer?: { operationId: string; backendId: string };
  // backgroundAgents is set only on code 'background_agents_running' (a
  // refused Stop) and is the frame's payload as received: the element
  // shape belongs to the method that refused, so ./backgroundKillRefusal.ts
  // validates it before anything renders it.
  backgroundAgents?: unknown;
  // reserve and resumeAt are set only on code 'forge_rate_limited':
  // whether the forge's quota was kept for the user's own actions, and
  // when the forge may be asked again (RFC 3339).
  reserve?: boolean;
  resumeAt?: string;
  // detail is the backend's diagnostic record of a failure: its log
  // reference, method and, for a same-machine caller, the wrap chain.
  detail?: ErrorDetail;
  // dispatchRefusal is set when the computer's dispatcher refused the call
  // before any method ran (./dispatchRefusal.ts): the one place a surface
  // reads that from.
  dispatchRefusal?: DispatchRefusalKind;
  // forwardedRefusal is true when a computer passed on another computer's
  // refusal of the call (./dispatchRefusal.ts's forwardedRefusal): its
  // message names that computer and says what to do, so a surface shows it
  // whole, the one place a surface reads that from.
  forwardedRefusal = false;
  constructor(code: string, message: string, fields: TransportErrorFields = {}) {
    const { reason, scope, transfer, backgroundAgents, reserve, resumeAt, detail, dispatch, backend = HOME_BACKEND } = fields;
    const parsedDetail = parseErrorDetail(detail, backend);
    const mark = parseDispatchMark(dispatch);
    const refusal = dispatchRefusalKind(mark);
    // The dispatcher's own refusal is worded once here for every surface
    // (./dispatchRefusal.ts). What did not fit is the cause, which Details
    // and a copied report list. The sentence is built when the message is
    // first read: a caller that recovers from the refusal never reads it,
    // and nothing the wording does can stop the call settling.
    if (refusal !== null) {
      const diagnostic = dispatchDiagnostic(mark!);
      super(refusal === 'unsupported' ? UNSUPPORTED_SENTENCE : UNREADABLE_SENTENCE, { cause: diagnostic || undefined });
      // Facts about the computer as it was when it refused: a reconnect on
      // another release, or a detach, before the message is read does not
      // change what it says about that refusal.
      const computer = captureRefusingComputer(backend);
      let worded: string | undefined;
      Object.defineProperty(this, 'message', {
        configurable: true,
        enumerable: false,
        get: () => (worded ??= dispatchRefusalMessage(refusal, computer)),
        set: (value: string) => { worded = value; },
      });
      this.dispatchRefusal = refusal;
    } else {
      super(code === 'auth_failed' ? presentAuthReason(reason).title : message);
      this.forwardedRefusal = forwardedRefusal(code, mark);
    }
    this.name = 'TransportError';
    this.code = code;
    this.reason = reason;
    this.scope = scope;
    this.backend = backend;
    if ((code === 'thread_moved' || code === 'thread_transfer_pending') &&
      typeof transfer?.operationId === 'string' && transfer.operationId.length <= 128 &&
      typeof transfer.backendId === 'string' && transfer.backendId.length <= 128) {
      this.transfer = transfer;
    }
    if (code === 'background_agents_running' && backgroundAgents !== undefined) {
      this.backgroundAgents = backgroundAgents;
    }
    if (code === 'forge_rate_limited') {
      this.reserve = reserve === true;
      if (typeof resumeAt === 'string' && resumeAt.length <= 64 && Number.isFinite(Date.parse(resumeAt))) this.resumeAt = resumeAt;
    }
    this.detail = parsedDetail;
  }
}

export type { ProtocolMismatch };

export function isProtocolMismatchError(err: unknown): boolean {
  return err instanceof TransportError && err.code === 'protocol_mismatch';
}

/** The rejection for an RPC frame's `error` from `backend`. */
export function transportErrorFromFrame(error: NonNullable<ServerRPCFrame['error']>, backend: BackendKey): TransportError {
  return new TransportError(error.code, clampString(error.message ?? ''), {
    reason: error.reason,
    scope: error.scope,
    transfer: error.transfer,
    backgroundAgents: error.backgroundAgents,
    reserve: error.reserve,
    resumeAt: error.resumeAt,
    detail: error.detail,
    dispatch: error.dispatch,
    backend,
  });
}

/** The optional fields a FrameError carries beside its code and message. */
export interface TransportErrorFields {
  reason?: string;
  scope?: string;
  transfer?: { operationId: string; backendId: string };
  backgroundAgents?: unknown;
  reserve?: unknown;
  resumeAt?: unknown;
  detail?: unknown;
  /** The dispatcher's mark of its own refusal (./dispatchRefusal.ts). */
  dispatch?: unknown;
  /** The backend that answered, stamped onto detail. Defaults to HOME. */
  backend?: BackendKey;
}

// StepUpProver is the seam that turns a step-up refusal into a proof, and
// the client-side mirror of the backend's `transport.Config.StepUpProof`:
// the connection owns the slot, and the module that knows how to satisfy
// the gate fills it once at boot (./stepUp.ts, from src/main.ts).
//
// INSTALLED rather than imported, because satisfying the gate is itself
// two RPCs through the generated bindings, which route back through this
// client. Importing the ceremony from here would be that cycle, and it
// would drag the refusal vocabulary (./scopeRefusal.ts) in with it.
//
// Two members, because the two questions are asked at different moments
// and only one of them may cost anything. `wants` is asked about every
// rejected RPC, so it is a synchronous predicate over the error; `prove`
// runs only for the refusals it claims, and may put a biometric prompt on
// somebody's screen.
export interface StepUpProver {
  /** Whether a fresh proof could satisfy this refusal on `backend`. */
  wants(err: unknown, backend?: BackendKey): boolean;
  /**
   * Run the ceremony and answer the single-use token it minted.
   *
   * A rejection means "there was nothing to try" — an abandoned prompt, a
   * backend that refused the ceremony — and the caller is then settled
   * with the ORIGINAL refusal rather than with whatever happened in here.
   */
  prove(target: StepUpTarget, backend?: BackendKey): Promise<string>;
}

// StepUpTarget is the connection that REFUSED, handed to the ceremony so
// it runs where the token will be spent.
//
// A step-up token is minted for the session that began the ceremony and
// judged against the session of the connection presenting it
// (transport.Config.StepUpProof). One client is one backend and one
// session, so a ceremony that issued its two RPCs through the generated
// bindings would run them on whichever backend those methods ROUTE to,
// `home` for both, and a refusal on any attached machine would be
// answered with a proof minted somewhere else, which that machine refuses
// on a wire nobody can read the reason off. Passing the refusing handle
// is what makes the mint and the spend one session by construction rather
// than by the route table happening to agree.
//
// Minimal on purpose: the ceremony needs to issue two calls and nothing
// else, and a wider surface would invite a second thing to be done with
// the connection that just refused somebody.
//
// `callByID`, never `callByName`: a ceremony reaching for a name would be
// one more place a method rename fails silently, and the ids are pinned to
// the generated bindings (./stepUp.ts).
export interface StepUpTarget {
  callByID(methodId: number, args: unknown[]): Promise<unknown>;
}

// DispatchSpec names one outgoing call: the method, by id or by name, and
// its arguments. Held for the length of the call by the step-up
// interception, which may have to dispatch it a second time.
interface DispatchSpec {
  methodId?: number;
  method?: string;
  params: unknown[];
}

/**
 * How long a call to `methodId` waits for its answer: the server budget the
 * method declares (`//ao:budget`, mirrored into methodRoutes.ts by
 * methodgen) and the answer margin, so the server's answer, a timeout of its
 * own included, always arrives first. A method without a budget, or a call
 * by name (harness methods, which the table does not list), has the default.
 */
export function rpcWaitMs(methodId: number | undefined): number {
  const budget = methodId === undefined ? undefined : METHOD_BUDGETS_MS[methodId];
  return (budget ?? DEFAULT_METHOD_BUDGET_MS) + METHOD_ANSWER_MARGIN_MS;
}

// PendingFlight is what a caller may read and adjust on an outstanding
// RPC without claiming it.
interface PendingFlight {
  // The frame to re-send if a TRANSIENT close kills this call, or null:
  // every call off the retry allowlist, and a call that already used its
  // one re-send. Holding it costs a reference to the params the caller
  // already owns, so it is populated only for allowlisted calls: an
  // ordinary RPC's arguments (a full prompt, an attachment manifest) stay
  // collectable the moment the send completes.
  retry: ClientRPCFrame | null;
  // When the frame was last written, or 0 while it waits in the queue.
  // The staleness watchdog reads it to tell "a response may still be
  // arriving" from "nothing has come back for a long time".
  sentAt: number;
}

interface Pending extends PendingFlight {
  resolve: (value: unknown) => void;
  reject: (reason: unknown) => void;
  // Cancels the call's timeout; a no-op once it has fired.
  disarm: () => void;
  // When the timeout fires (Date.now() at admission plus the call's wait).
  deadline: number;
}

type ClaimedCall = Pick<Pending, 'resolve' | 'reject'>;

declare const wireSlot: unique symbol;
// An RPC frame PendingRPCs.nextForWire released for writing. sendFrame
// accepts no other RPC frame, so every RPC write goes through the queue.
type SlottedRPCFrame = ClientRPCFrame & { readonly [wireSlot]: true };
type WireFrame = Exclude<ClientFrame, ClientRPCFrame> | SlottedRPCFrame;

// PendingRPCs holds the outstanding RPCs by id and paces their frames onto
// the socket. `claim` is the only way an entry leaves, so removal, timer
// disarm, dequeue and wire-slot release cannot be separated and a call
// cannot be settled twice: the caller that claims it settles it.
class PendingRPCs {
  private readonly byId = new Map<string, Pending>();
  // Frames waiting to be written, oldest first (Map insertion order). A
  // frame leaves when nextForWire hands it out or its call is claimed.
  private readonly unsent = new Map<string, ClientRPCFrame>();
  // Calls written on the current socket and not yet settled. Each holds
  // one of MAX_WIRE_RPCS slots. The slots belong to one socket:
  // releaseWire empties the set when that socket is retired or replaced.
  private readonly onWire = new Set<string>();

  // slotFreed runs synchronously inside claim when the claimed call held a
  // slot, so the owner can write the next queued frame.
  constructor(private readonly slotFreed: () => void) {}

  get size(): number {
    return this.byId.size;
  }

  add(id: string, call: Pending): void {
    this.byId.set(id, call);
  }

  claim(id: string): ClaimedCall | undefined {
    const call = this.byId.get(id);
    if (call === undefined) return undefined;
    this.byId.delete(id);
    this.unsent.delete(id);
    call.disarm();
    if (this.onWire.delete(id)) this.slotFreed();
    return call;
  }

  // queue schedules a call's frame for writing. A settled call has given
  // its answer, so its frame must never be written.
  queue(id: string, frame: ClientRPCFrame): void {
    if (this.byId.has(id)) this.unsent.set(id, frame);
  }

  queued(): MapIterator<string> {
    return this.unsent.keys();
  }

  claimQueued(predicate: (frame: ClientRPCFrame) => boolean): ClaimedCall[] {
    const claimed: ClaimedCall[] = [];
    for (const [id, frame] of this.unsent) {
      if (!predicate(frame)) continue;
      const call = this.claim(id);
      if (call !== undefined) claimed.push(call);
    }
    return claimed;
  }

  // Whether a call's frame has never been written: it waits in the queue
  // or for a connection. Such a call never reached the server.
  neverWritten(id: string): boolean {
    return this.byId.get(id)?.sentAt === 0;
  }

  // nextForWire hands out the oldest queued frame while a wire slot is
  // free, moves its call onto the wire and stamps its sentAt. The caller
  // must write it. A call past its deadline leaves the queue unwritten:
  // its timer is due and rejects it as never sent, so writing it would run
  // a call whose caller is about to hear it timed out. That happens when
  // calls sharing one deadline time out together and each settle refills
  // a slot, or after a sleep that outlasted the deadline.
  nextForWire(): SlottedRPCFrame | undefined {
    if (this.onWire.size >= MAX_WIRE_RPCS) return undefined;
    const now = Date.now();
    for (const [id, frame] of this.unsent) {
      this.unsent.delete(id);
      const call = this.byId.get(id)!;
      if (call.deadline <= now) continue;
      this.onWire.add(id);
      call.sentAt = now;
      return frame as SlottedRPCFrame;
    }
    return undefined;
  }

  // releaseWire frees every slot without settling a call. A call written
  // on a retired socket either settles on its own exit or, if allowlisted,
  // is queued again; either way it holds no slot on the next socket.
  releaseWire(): void {
    this.onWire.clear();
  }

  // Claiming the entry being visited is safe: Map iteration tolerates
  // deleting the current key.
  flights(): MapIterator<[string, PendingFlight]> {
    return this.byId.entries();
  }
}

// `replayed` marks a frame delivered out of the reconnect replay window
// rather than as it happened. A subscriber that only converges state ignores
// it; one that INTERRUPTS a person reads it, because the same frame means two
// different things — "this just happened" and "this is what you missed". See
// `stores/browserNotificationPresenter.svelte.ts`, which re-raises a banner
// for a replayed send (the tag dedupes it) and plays no cue for it.
type EventHandler = (data: unknown, sequence?: number, replayed?: boolean) => void;

// Reusable subscriber-fanout copy. dispatchToSubscribers snapshots a
// channel's handler set before iterating; doing that into one shared
// scratch array (truncated after each fanout) removes a per-event
// allocation from the streaming drain. Module-level is safe because
// fanouts never nest — dispatch is driven solely by WS onmessage — and
// `fanoutScratchInUse` falls back to a fresh copy if that ever changes.
const fanoutScratch: EventHandler[] = [];
let fanoutScratchInUse = false;

// TransportStatus describes the current connectivity to the wsClient.
// 'connected' means the socket is OPEN and serving traffic.
// 'reconnecting' means a backoff timer is queued or a connect attempt is
// in-flight after a previous close. nextAttemptAt is the wall-clock
// millis when the next attempt is scheduled — null if the attempt is
// already in flight.
// 'starting' means the backend answered its manifest with a starting
// report (internal/startupprogress): it is up and booting, not failing.
// The snapshot's `startup` carries the report, and the client asks again
// every STARTING_POLL_MS without climbing the reconnect ladder.
// Two states are TERMINAL: the backend answered, the answer will not
// change while this page sits there, and the automatic ladder stops
// rather than burn a device's radio and battery on attempts that cannot
// succeed. They differ in what the person has to do, which is why they
// are two.
//
// 'unauthorized' means the backend positively refused our bootstrap
// credential (BootstrapRejectedError — internal/transport/server.go
// handleBootstrap answers an unrecognised credential with 404) AND this
// session has no way to obtain a fresh one because it was served over
// the network. The page cookie is minted per backend launch, so a
// LAN/remote client whose backend restarted holds one that will be
// refused identically forever. Recovery is re-opening the share link —
// a fresh page load with a fresh ticket.
//
// 'pairing-required' means the opposite half: the manifest SERVES, so
// the credential is fine, but this page's socket would arrive at the
// backend as an off-host peer and this browser holds no paired session
// to name on the upgrade — which that backend refuses (spec §4 "Local
// clients", internal/transport/AGENTS.md). Dialing would produce one
// unfingerprintable 404 per attempt, so the ladder does not start.
// Recovery is pairing this device. The same latch holds a phone whose
// saved certificate trust for the computer is unreadable
// (native/networkTrust.DamagedTrustError): no request can be addressed
// at that computer until it is paired again, and pairing again is the
// one action that rewrites the store, so the remedy is the same sentence.
//
// The banner's Retry works out of both (see triggerReconnect), which is
// what recovers a refusal that was a lie from something in the path, and
// what picks up a pairing completed in another tab of this browser.
// A loopback session never enters either state: the embedded webview and
// the --connect stub load a page URL minted by the shell that owns the
// backend, and their sockets reach a backend on this machine.
// 'disconnected' is the zero-value before any connect has been
// attempted; we never re-enter it once a connect cycle starts (we stay
// in 'reconnecting' across attempts) because a still-running loop must
// not present itself as settled.
export type TransportStatus =
  | 'connected'
  | 'starting'
  | 'reconnecting'
  | 'unauthorized'
  | 'pairing-required'
  | 'disconnected';

/**
 * The subset of TransportStatus the automatic ladder stops on. Exported
 * because ./connectionRefusal.ts is the one module that phrases them and
 * has to be exhaustive over exactly this set.
 */
export type TerminalTransportStatus = Extract<
  TransportStatus,
  'unauthorized' | 'pairing-required'
>;

/**
 * Whether this status is an outage: the ladder retrying a lost
 * connection, or stopped on a refusal. `starting` is a backend that
 * answered and is not ready (enterStarting keeps it off the ladder), and
 * `disconnected` is the first connect still in flight; neither is one.
 */
export function isTransportOutage(status: TransportStatus): boolean {
  switch (status) {
    case 'reconnecting':
    case 'unauthorized':
    case 'pairing-required':
      return true;
    case 'connected':
    case 'starting':
    case 'disconnected':
      return false;
  }
}

// TerminalLatch is what the client holds while the ladder is stopped:
// which terminal state, and the account every rejection issued from
// under it carries as its `diagnostic`; its `message` is the terminal
// state's sentence naming the computer (./disconnectWording.ts).
interface TerminalLatch {
  status: TerminalTransportStatus;
  /** The diagnostic a caller awaiting the transport is rejected with. */
  message: string;
  /** The refusal that produced the latch, when there was one. */
  cause?: unknown;
}

// TransportHello is what the connection's opening frame told us about
// the backend on the other end, plus the one thing only the client can
// compute: the clock skew between the two machines.
//
// Null until a hello arrives. Consumers classify wire compatibility from
// `protocolVersion` (via `protocolMismatchFromHello`) and check deployment
// capabilities on `hello.capabilities`.
export interface TransportHello {
  /** Sequence numbers belong to this server process. */
  launchId?: string;
  /** The backend's wire dialect version (absent/0 normalizes to 1).
   *  Checked on every connection's opening hello by the protocol gate. */
  protocolVersion: number;
  /** Behaviors this backend advertises. Possibly empty. */
  capabilities: readonly string[];
  /** Backend identity, or '' when the store had not opened yet. Empty
   *  means unknown and must never be treated as a wildcard. */
  backendId: string;
  /** The backend's editable display name (hostname by default)
   *  (docs/specs/remote-access.md §10, "Machine name"). Display only:
   *  nothing is keyed on it, two backends may answer the same one, and
   *  `backendId` stays the identity. '' when the backend published
   *  none. */
  backendName: string;
  /** The backend's wall clock when it accepted this connection, in Unix
   *  millis. */
  serverTimeMs: number;
  /** serverTimeMs minus the client's clock at receipt. Positive means
   *  the backend is ahead. Captured here because it is only measurable
   *  at the instant the frame lands, and a signed-credential failure
   *  from clock skew is undebuggable without it. Includes one-way
   *  network latency, so it is an indication, not a measurement. */
  clockSkewMs: number;
  /** The content id of the SPA this backend serves, or '' when it
   *  serves none. The phone shell compares it against what it is
   *  running (lib/native/bundleSync.ts); every other client ignores it.
   *  '' is "no bundle here", never a wildcard. */
  bundleId: string;
  /** That bundle's app version, or ''. Compared to pick the newest among
   *  several attached backends, and to word a version mismatch
   *  (stores/versionMismatch.ts); nothing gates on it. */
  bundleVersion: string;
  /** The lowest Android `versionCode` the bundle's native seams can run
   *  on, or 0 for "no floor stated". */
  minShellBuild: number;
  /** The Android `versionCode` published with this backend's release, or 0
   *  when it names none (lib/native/apkUpdate.ts). */
  shellBuild: number;
  /** Each boot phase of this backend process that failed without
   *  stopping the boot, in order. Absent or empty when none did. */
  bootFailures?: readonly BootFailure[];
  /** Validated HTTPS/pinned routes advertised on the opening hello frame. */
  routes?: readonly ComputerRoute[];
}

export interface TransportStatusSnapshot {
  status: TransportStatus;
  /** An open socket has not yet delivered traffic after platform resume. */
  checkingConnection?: boolean;
  /** Wall-clock millis when the next reconnect attempt fires. null when
   *  the attempt is already in flight or no attempt is scheduled. */
  nextAttemptAt: number | null;
  /** True while the reconnect ladder is DORMANT: it has been failing for
   *  DORMANT_AFTER_MS and has dropped to one probe every
   *  DORMANT_PROBE_MS (or, on a backgrounded client, to none at all).
   *  Still an ordinary `'reconnecting'` status — dormancy is a cadence,
   *  not a state of its own, and every demand path still probes
   *  immediately. Absent means false. */
  dormant?: boolean;
  /** Wall-clock millis when this client was last known connected, from
   *  the LOCAL clock — it is compared against `Date.now()` to render
   *  "last seen", never against a backend timestamp. null when this
   *  client has never connected. */
  lastConnectedAt?: number | null;
  /** The backend's latest starting report. Present only on 'starting'. */
  startup?: TransportStartup;
}

type StatusHandler = (snapshot: TransportStatusSnapshot) => void;
/** `resumed`: the connection replaced an earlier one of this client, so the
 *  replay recovers what that connection had delivered. */
type ReplayHandler = (phase: 'start' | 'complete' | 'cancel', resumed: boolean) => void;
type HelloHandler = (hello: TransportHello | null) => void;

// WSConstructor matches the global WebSocket signature plus enough state
// to drive a fake in tests. We keep this typed (not `any`) so the test
// harness can pass a hand-rolled MockWebSocket that satisfies the same
// shape.
type WSConstructor = new (url: string) => WSLike;

interface WSLike extends WebSocketEventTarget {
  readyState: number;
  send(data: string): void;
  close(code?: number, reason?: string): void;
}

// closeSocket closes a socket this client has already retired. A socket
// that is already closing may throw, and there is nothing left to tell.
function closeSocket(ws: WSLike, code?: number, reason?: string): void {
  ignoreThrow(() => ws.close(code, reason), 'best-effort');
}

// WS_OPEN is the readyState constant for an open socket. We use the
// numeric literal so MockWebSocket in tests doesn't have to expose the
// global WebSocket constants.
const WS_OPEN = 1;

// BootstrapFetcher is the indirection that lets tests inject a fake
// bootstrap without poking at window.location. Every fetch is a real
// round-trip to /bootstrap.json on the page's own origin — there is no
// short-circuit for any mode — which is what makes the refetch after a
// run of failures able to observe that the credential is no longer
// honoured.
type BootstrapFetcher = (opts?: { probe?: boolean }) => Promise<Bootstrap>;

interface WSClientOptions {
  // For tests: a constructor that yields a fake WSLike.
  WebSocketCtor?: WSConstructor;
  // For tests: a function returning the bootstrap manifest.
  bootstrap?: BootstrapFetcher;
  // For tests: skip the auto-connect on first call so a test can drive
  // events into an explicit harness instead.
  autoConnect?: boolean;
  // For tests: override the "was this page served over loopback?" probe
  // that gates the terminal 'unauthorized' state. Production reads
  // window.location through bootstrap.ts's pageServedOverLoopback.
  loopbackOrigin?: () => boolean;
  // Which backend's credential slot this client presents. Home for the
  // page's own connection, which is every client on a desktop; a phone's
  // attached machines each name their own, because a session credential
  // names a session on ONE backend (./deviceSession.ts, sessionStoreKey).
  // Production passes it from ./backends.ts; everything else defaults to
  // home, which is what every existing call site meant.
  backend?: BackendKey;
  // For tests: override MAX_FRAME_BYTES. Production code MUST NOT pass
  // this — the cap matters as a defence and the symmetry with the
  // server's DefaultReadLimit is the contract. Tests pass a small
  // value (~4 KiB) so the oversized-frame regression case can be
  // exercised without allocating tens of MiB per run.
  maxFrameBytes?: number;
  // For tests: override MAX_OUTBOUND_FRAME_BYTES. Production code MUST NOT pass
  // this — symmetry with the server's DefaultInboundReadLimit keeps oversized
  // client RPCs from closing the shared WebSocket.
  maxOutboundFrameBytes?: number;
  // For tests: override the retry-on-transient-close allowlist. The
  // production list (RETRY_ON_TRANSIENT_CLOSE) holds real send methods,
  // so a test of the retry path itself names a method of its own here
  // rather than staging a real send.
  // Production code MUST NOT pass this.
  retryOnTransientClose?: readonly RetryOnTransientCloseEntry[];
}

// ChannelCursor is one channel's seq bookkeeping: the last seq we
// accepted plus the connection generation that observation belongs to.
// Both are read on the event hot path and must move together — two
// parallel maps would be one forgotten write away from a cursor whose
// epoch lies — so they live in one mutable record per channel.
//
// `epoch` is what scopes drop detection to a SINGLE connection. Across a
// reconnect the server's replay answer is the authority on what was
// missed: it either delivers the missed events, sends an explicit
// `gap:true` marker, or deliberately sends nothing (channels excluded
// from ring retention, and whole-state channels whose newest frame
// supersedes everything before it — see internal/transport/
// event_visibility.go). In those last cases the next live frame's seq
// legitimately jumps far past our cursor, and treating that as a drop
// would fire a spurious resync on every reconnect. Within one
// connection there is no such ambiguity: every event on a visible
// channel is delivered or dropped, so a skip IS a drop.
interface ChannelCursor {
  seq: number;
  epoch: number;
}

// ActiveSocket is one dialed socket and everything that lives exactly as
// long as it does. connect() installs it as `WSClient.socket` and
// retireSocket() removes it; its listeners and timers belong to `life`,
// so retiring it is the whole per-socket teardown and a fresh socket
// starts from fresh state.
interface ActiveSocket {
  readonly ws: WSLike;
  readonly life: Lifetime;
  readonly bootstrap: Bootstrap;
  // Whether the upgrade named the PAIRED session (it dialed with a
  // ticket) rather than riding whatever cookie the browser had. Only
  // redialAfterPairing reads it: the ticket is spent and the URL gone, so
  // the two are otherwise indistinguishable.
  readonly namedPairedSession: boolean;
  // True once this socket's opening hello frame has been classified and
  // its post-hello handshake (watch/lease/presence/replay/flush) ran.
  handshakeDone: boolean;
  // The connect attempt this socket settles. `settled` flips once the
  // attempt's promise has been resolved or rejected.
  settled: boolean;
  readonly resolve: () => void;
  readonly reject: (reason: unknown) => void;
  // The most recent socket `error` event, so the close that follows can
  // name what killed the connection. The browser event carries no detail
  // by spec, but a `--connect` shell and the test fake deliver a real
  // Error here.
  lastError: unknown;
  // Whether the session renewal check runs for this socket: it named a
  // paired session when it opened.
  renewsSession: boolean;
  // Date.now() of the open, 0 until then. The backoff ladder resets from
  // this at close (BACKOFF_RESET_AFTER_MS) rather than on open.
  connectedAt: number;
  // Date.now() of the last inbound frame or watchdog refresh.
  lastFrameAt: number;
  // True from a resume onto this open socket until the first frame after
  // it. A socket that survived a phone's sleep only in the browser's
  // opinion delivers nothing, ever, and the waking screen re-issues its
  // RPCs at once, so the watchdog's recently-issued-call alibi applies
  // only once the socket has proven itself since the resume.
  awaitingFrameSinceResume: boolean;
  // In-flight ordered delivery-boundary ping for wake catch-up, if any.
  deliveryProbe: {
    id: string;
    promise: Promise<void>;
    resolve: () => void;
  } | null;
  nextPingSeq: number;
  // Live frames buffered behind the reconnect replay, null outside it.
  replayBuffer: ReplayBuffer | null;
  replayStartedAt: number;
}

// One outage's bookkeeping for the diagnostics sink: opened by the
// first failure, a socket close or an attempt that died before a socket
// existed, and settled (formatted + cleared) when a reconnect lands.
// Keeping the fields in one nullable record means "reset every field"
// is a single assignment. closeCode is null until a socket has closed
// during this outage: a backend that never answered has no code to name.
// preSocketAttempts counts the attempts that died before a socket existed;
// the first of them is the one the console and the diagnostics sink see.
interface OutageRecord {
  startedAt: number;
  closeCode: number | null;
  attempts: number;
  preSocketAttempts: number;
}

// WSClient is the single transport client. Instances are stateful — the
// module exports a singleton at the bottom; tests can construct a fresh
// instance via `createWSClient` if they want a sandboxed one.
export class WSClient {
  private readonly fetchBootstrap: BootstrapFetcher;
  private readonly createSocket: (url: string) => WSLike;
  private readonly maxFrameBytes: number;
  private readonly maxOutboundFrameBytes: number;
  private readonly probeLoopbackOrigin: () => boolean;
  private readonly retryAllowlist: readonly RetryOnTransientCloseEntry[];
  private readonly backend: BackendKey;

  // Cached bootstrap. The socket URL is the manifest's wsUrl, carried
  // onto the home endpoint only when this page is not its backend's
  // (./homeEndpoint.ts); for every same-origin client it is verbatim,
  // and the session cookie authenticates the upgrade with nothing added.
  private bootstrap: Bootstrap | null = null;
  private bootstrapPromise: Promise<Bootstrap> | null = null;
  // Set by explicit triggerReconnect so the next desktop proxy manifest fetch
  // carries `?probe=1` and bypasses Go's cached unreachable state.
  private nextBootstrapForced = false;

  // Owns everything this client acquires: the page-lifecycle listeners,
  // each RPC's timeout, and the socket and queued-attempt lifetimes as
  // children. Disposed by close(), which is what `disposed` reports.
  private readonly life = createLifetime();
  // Connection state. `connectPromise` is the in-flight connect; it
  // resolves once the socket reaches OPEN. `socket` is the installed one.
  private socket: ActiveSocket | null = null;
  private connectPromise: Promise<void> | null = null;
  private reconnectAttempt = 0;
  // Floor-delay retries spent on connections that OPENED and then died
  // inside the stability window (a VPN reconfiguring under an established
  // socket resets it seconds after a successful upgrade). Bounded so an
  // accept-then-close backend still climbs the ladder after the
  // allowance, and refilled only by a connection that proved stable.
  private openFlapRetries = 0;
  // Non-null exactly while an attempt is queued and not yet in flight.
  // Its timers may be disarmed (a backgrounded dormant ladder) while it
  // stays queued. fire() disposes them and runs the attempt NOW, settling
  // the same connectPromise the timer would have, so awaiters queued
  // behind the backoff are carried through instead of stranded. Cleared
  // when the attempt fires, from the timer, demand or close(). This is how
  // fresh demand (a user RPC, a page resume, the banner's Retry) skips
  // the remaining backoff instead of waiting it out.
  private queuedAttempt: {
    // Owns the backoff timer and the sleep-gap watch. Disposed when the
    // attempt fires, or early to disarm it while it stays queued.
    life: Lifetime;
    fire: () => void;
    // This rung's un-jittered delay. See collapseBackoffForDemand.
    demandFloorMs: number;
    // Wall-clock deadline for the timer; detects suspension even if this
    // overdue timeout fires before the sleep-watch interval or visibilitychange.
    scheduledFor: number;
  } | null = null;
  // Wall-clock start of the most recent connect attempt. Passive
  // demand-collapse refuses to fire a queued attempt sooner than
  // RECONNECT_INITIAL_MS after the previous attempt began, so an
  // RPC-issuing background loop (the diagnostics flush itself is an
  // RPC) can't turn the backoff into a tight retry storm.
  private lastAttemptStartedAt = 0;
  // Wall-clock time of the last backoff that PASSIVE demand collapsed.
  // Separate from lastAttemptStartedAt because the two answer different
  // questions: that one bounds how closely two dials may sit, this one
  // bounds how often demand may be the reason for one. See
  // collapseBackoffForDemand.
  private lastDemandCollapseAt = 0;

  // Consecutive connect attempts that died before reaching OPEN. Every
  // BOOTSTRAP_INVALIDATE_AFTER_FAILURES failures, the cached bootstrap
  // is dropped (and the counter reset) so the next attempt refetches —
  // a backend that restarted (new token) is unreachable forever on the
  // stale credentials, and one refetch per couple of outage-retries is
  // cheap. Reset on open.
  private preOpenFailures = 0;
  // Sticky locality from the last resolved bootstrap. Read by the
  // backoff-cap selection instead of `this.bootstrap` so invalidating
  // the bootstrap cache mid-outage doesn't flip a remote client onto
  // the aggressive local retry cadence.
  private remoteBackend = false;
  // The terminal latch, null when the ladder is running (see
  // enterTerminal). While set, the automatic reconnect ladder is stopped
  // and the status reads whichever terminal state latched it. Cleared
  // only by an explicit triggerReconnect (the banner's Retry) or by
  // evidence that the condition has lifted — never by the passive loop,
  // which is the whole point.
  //
  // One field rather than one flag per state: every reader asks "is the
  // ladder stopped, and what do I tell the caller", and a second boolean
  // would be a second thing each of the five call sites could forget.
  private terminal: TerminalLatch | null = null;
  // Date.now() of the last moment bytes actually crossed, 0 when they never
  // have. Written on open and again on EVERY inbound frame — one integer
  // store beside the watchdog's own refresh, which is as cheap as it sounds.
  //
  // It is deliberately NOT derived at close from lastFrameAt: that field is
  // also bumped by handleLifecycleResume, on a socket that may have been
  // dead since the machine went to sleep, so a close after an overnight
  // outage would date "last seen" to the moment the lid opened and the
  // banner would say the backend was there a minute ago.
  private lastConnectedAt = 0;
  // The last sample of the wall-clock sleep-gap watch, which runs while a
  // reconnect is queued and detects process suspension regardless of which
  // DOM events a webview fires.
  private sleepWatchLastTickAt = 0;
  private pendingSleepWake = false;

  // Date.now() of the close that began the CURRENT reconnecting run, 0
  // while connected or before the first failure. The ladder's age, which
  // is what dormancy is decided on — distinct from reconnectAttempt,
  // because a demand-collapsed attempt advances the counter without
  // meaning any time has passed.
  //
  // Cleared on a connection that proved STABLE, a manual Retry, true sleep/
  // thaw (`resume`, BFCache `pageshow`, or a detected wall-clock sleep gap),
  // connectivity returning (`online`), or a native lease going active. Not on
  // `open`: an accept-then-close backend would otherwise leave dormancy every
  // five minutes and re-earn a full ladder each time, which is the storm
  // BACKOFF_RESET_AFTER_MS exists to refuse. Not on ordinary `visibilitychange`
  // without a sleep gap: window/Space switching is passive demand.
  private ladderStartedAt = 0;

  // The sink (wired by frontendErrorCapture at install) persists one
  // summary line per outage into the always-on ui-trace error log.
  // `message` is a fixed string (it is the dedupe signature on the
  // other side); the varying numbers travel in `detail`.
  private diagnosticsSink: ((message: string, detail?: string) => void) | null = null;
  private outage: OutageRecord | null = null;
  // attemptFailed: a connection attempt in this outage has failed and
  // nothing since says the computer may be back. Once the computer has also
  // been unreachable UNREACHABLE_SETTLE_MS (unreachableSince), a call is
  // refused at once (sendRPC) instead of waiting on an attempt that will
  // most likely fail the same way, which against a computer that is asleep
  // is a route probe's whole deadline. Set by a failed attempt; cleared by
  // an open socket, a starting backend, and every wake (Retry, resume,
  // online, sleep gap, the host's reachable event, a new pairing). So the
  // only attempts a call waits on during a settled outage are ones a wake
  // started: they have a reason to succeed that a ladder rung does not.
  private attemptFailed = false;
  // unreachableSince: when this computer last became unreachable, by the
  // same measure the page shows it with (stores/transportStatus.svelte.ts):
  // the first close or failed attempt of an outage, restarted when the
  // backend answers that it is starting, 0 while connected or starting.
  // Separate from `outage`, whose start the reconnect summary reports.
  private unreachableSince = 0;

  // RPC state.
  private readonly pending = new PendingRPCs(() => this.flushRPCs());
  // Set while flushRPCs writes. A write failure settles its call inside
  // the loop and frees its slot; the running loop takes that slot.
  private flushingRPCs = false;
  // The installed proof seam (see StepUpProver) and the ceremony's own
  // bookkeeping. `ceremonyInFlight` is the recursion guard, read at
  // DISPATCH time; `ceremonyQueue` is what keeps two prompts off one
  // screen. Both are read in dispatchRPC below.
  private stepUpProver: StepUpProver | null = null;
  private ceremonyInFlight = false;
  private ceremonyQueue: Promise<void> = Promise.resolve();
  private readonly subscribers = new Map<string, Set<EventHandler>>();
  private readonly statusHandlers = new Set<StatusHandler>();
  private readonly helloHandlers = new Set<HelloHandler>();
  private readonly replayHandlers = new Set<ReplayHandler>();
  private readonly inboundProgressHandlers = new Set<() => void>();
  private recoveringReplay = false;
  // The most recent hello. Survives a disconnect on purpose: the same
  // backend is what the ladder is trying to reach, so clearing it would
  // make every capability read flap to "unsupported" for the length of
  // an outage and back. A reconnect to a DIFFERENT backend overwrites it
  // with that backend's frame, which is the only case where the old
  // answer was wrong.
  private helloSnapshot: TransportHello | null = null;
  private protocolMismatch: ProtocolMismatch | null = null;

  // Forward-tolerance accounting: how much wire input this build could
  // not address, and of what kinds. See noteUnknownInput.
  private unknownInputTotal = 0;
  private readonly unknownInputKinds = new Map<string, number>();
  private statusSnapshot: TransportStatusSnapshot = {
    status: 'disconnected',
    nextAttemptAt: null,
  };

  // Per-channel cursor, replayed to the server on reconnect. Map
  // iteration order is insertion-ordered, so we evict the oldest entry
  // once we hit MAX_REPLAY_CHANNELS — the cap mirrors the server's own
  // clamp and keeps the reconnect frame within the channel-count limit.
  private readonly lastSeqByChannel: Map<string, ChannelCursor> = new Map();
  // Channel sequence numbers belong to one server process, not the durable
  // backend ID. A restarted process can already have overtaken an old cursor,
  // so numeric above-head gap detection alone cannot establish continuity.
  private replayLaunchId = '';
  // Channels a launch change left without a trusted cursor. Each needs one
  // unattributed gap before the replay completes; emitGap removes a channel
  // once any producer has dispatched that gap, so it is not dispatched twice.
  private readonly restartRecoveryChannels = new Set<string>();
  // The channel currently at lastSeqByChannel's insertion-order tail —
  // lets recordChannelSeq skip the LRU delete/re-insert for the common
  // consecutive-events-on-one-channel case. Only recordChannelSeq
  // mutates the map, so the hint cannot go stale.
  private lastSeqTailChannel: string | null = null;
  // Bumped by every socket open. Stamped onto a channel's cursor when we
  // accept an event, so handleEventEntry can tell "this channel's last
  // event arrived on the connection I am on now" (a forward skip is a
  // drop) from "…on a previous one" (the replay answer already settled
  // what was missed). See ChannelCursor.
  private connectionEpoch = 0;
  // True only while the buffered replay is draining, which is what stamps
  // `replayed` on the frames that drain out of it. It is not a non-null
  // `replayBuffer`: frames can arrive live DURING the window and are buffered
  // with the replayed ones, and the honest answer for those is "may have
  // been missed" — a presenter that treats one of them as live would make a
  // noise for a moment the person already lived through.
  private drainingReplay = false;
  private notificationCheckpointScope: string | null = null;
  // The watched set this client is DESIRING: its threads, sorted, and its
  // subagent scopes (`WatchScopeSet`). `null` means no set has ever been
  // composed, which is the wildcard state the backend starts every
  // connection in, so a client that never composes one behaves exactly as
  // it did before the frame existed.
  //
  // The desired set, not the set last written to a socket: it is recorded
  // before the frame is sent, and a send that fails (a closed or
  // still-connecting socket) leaves it holding the new value anyway. That
  // is safe because it is RESTATED on every open, ahead of the replay
  // request and on the same socket, so a dropped frame costs nothing past
  // the current connection and a reconnect always re-establishes what this
  // client is actually looking at. Tracking the sent set instead would
  // make a failed send re-send on the NEXT composition change, which is
  // the same restatement one arbitrary delay later.
  //
  // It is also the dedup key, so an unchanged composition writes nothing.
  private watch: { threads: string[]; scopes: WatchScopeSet } | null = null;
  // This connection's lease state (./frames.ts). `'active'` is BOTH the
  // never-set value and the resting one, deliberately: the backend starts
  // every connection active, so the two are the same fact on the wire and a
  // client that never calls `setLease` sends nothing and restates nothing.
  private lease: LeaseState = 'active';
  // What this screen last said it was doing (./frames.ts ClientPresenceFrame).
  // `null` means nothing has been stated, which the backend treats as
  // UNATTENDED — the same answer every client predating the frame gives, and
  // the reason a client that never composes one is unaffected by it.
  //
  // The desired state, not the state last written to a socket, on exactly the
  // terms `watch` is: it is restated after every hello, so a send
  // that lost a closing socket costs nothing past that connection.
  //
  // It is also the dedup key. A window focus event fires on every alt-tab and
  // a pane recompute on every open, so an unchanged screen writes no bytes.
  private presence: { focused: boolean; active: boolean; threads: string[] } | null = null;

  constructor(opts: WSClientOptions = {}) {
    this.fetchBootstrap = opts.bootstrap ?? defaultBootstrap;
    this.backend = opts.backend ?? HOME_BACKEND;
    // Defer the global WebSocket lookup until first use so tests that
    // never connect don't trip on a missing global.
    this.createSocket = opts.WebSocketCtor
      ? (url) => new opts.WebSocketCtor!(url)
      : (url) => createNetworkSocket(url, this.backend);
    this.maxFrameBytes = opts.maxFrameBytes ?? MAX_FRAME_BYTES;
    this.maxOutboundFrameBytes = opts.maxOutboundFrameBytes ?? MAX_OUTBOUND_FRAME_BYTES;
    this.probeLoopbackOrigin = opts.loopbackOrigin ?? pageServedOverLoopback;
    this.remoteBackend = this.backend !== HOME_BACKEND || !this.probeLoopbackOrigin();
    this.retryAllowlist = opts.retryOnTransientClose ?? RETRY_ON_TRANSIENT_CLOSE;
    this.listenForPageLifecycle();
  }

  // listenForPageLifecycle wires page thaw/restore signals into the
  // reconnect path. A suspended webview's socket dies and its throttled
  // reconnect attempts fail without meaning, so on thaw the client would
  // otherwise sit out a full backoff before the next scheduled attempt.
  // `visibilitychange` covers restore-from-minimise; `resume` (Page
  // Lifecycle API) covers thaw without a visibility flip. Connectivity
  // returning (`online`) is the same signal from the network's side, and
  // only a BFCache restore needs `pageshow` (an initial load fires it
  // with persisted === false).
  private listenForPageLifecycle(): void {
    if (typeof document === 'undefined') return;
    this.life.listen(document, 'visibilitychange', () => this.handleLifecycleResume('visibilitychange'));
    this.life.listen(document, 'resume', () => this.handleLifecycleResume('resume'));
    this.life.listen(window, 'online', () => this.handleLifecycleResume('online'));
    this.life.listen(window, 'pageshow', (event) => {
      if (event.persisted) this.handleLifecycleResume('pageshow');
    });
  }

  // handleLifecycleResume responds when the page becomes interactive again or
  // connectivity returns. Real suspension (a wall-clock sleep gap, `resume`,
  // persisted `pageshow`) and network restoration (`online`) reset the ladder
  // so Wi-Fi/VPN bring-up after sleep rides the full fast ladder. Plain
  // `visibilitychange` with no sleep gap is just a window/Space switch and
  // goes through rate-limited passive demand (`collapseBackoffForDemand`) so
  // it never resets dormancy or storms on rapid Alt-Tabbing.
  private handleLifecycleResume(source: 'visibilitychange' | 'resume' | 'online' | 'pageshow'): void {
    if (documentHidden() || this.lease === 'background') {
      this.setAwaitingFrameSinceResume(false);
      this.retireDeliveryProbe();
      // WebView2's Resume() (Windows minimise restore) and Chrome's
      // frozen->hidden transition deliver `resume` before the page becomes
      // visible; `online` and persisted `pageshow` can also land while hidden.
      // Remember them so the following `visibilitychange` wakes the ladder
      // immediately instead of sitting out a demand floor or dormant interval.
      if (source !== 'visibilitychange') {
        this.pendingSleepWake = true;
      }
      return;
    }
    if (this.openSocket() !== null) {
      // The watchdog's interval clock froze with the page; judge
      // staleness from fresh post-thaw evidence, otherwise every thaw
      // whose socket survived suspension force-closes it spuriously.
      this.resumeWatchdog();
      // The renewal ticks froze too, and the window may have closed
      // while the page slept.
      void this.renewSessionIfDue();
    }
    const slept = this.consumeSleepGap();
    if (slept || source !== 'visibilitychange') {
      this.wakeReconnectLadder();
      return;
    }
    this.collapseBackoffForDemand();
  }

  // One tick of the sleep-gap watch a queued attempt runs. A wall-clock
  // jump past SLEEP_GAP_THRESHOLD_MS between ticks is OS suspension.
  private sampleSleepGap(): void {
    const now = Date.now();
    const gap = now - this.sleepWatchLastTickAt;
    this.sleepWatchLastTickAt = now;
    if (gap < SLEEP_GAP_THRESHOLD_MS) return;
    if (documentHidden() || this.lease === 'background') {
      this.pendingSleepWake = true;
      return;
    }
    this.pendingSleepWake = false;
    this.wakeReconnectLadder();
  }

  private consumeSleepGap(): boolean {
    let slept = this.pendingSleepWake;
    this.pendingSleepWake = false;
    if (this.sleepWatchLastTickAt !== 0) {
      const now = Date.now();
      if (now - this.sleepWatchLastTickAt >= SLEEP_GAP_THRESHOLD_MS) {
        slept = true;
      }
      this.sleepWatchLastTickAt = now;
    }
    return slept;
  }

  // callByID sends an `rpc` frame with a numeric methodId and resolves
  // the returned promise with the server's `result`. Rejects with a
  // TransportError on a server-side FrameError, or DisconnectedError if
  // the socket dies before the response arrives.
  callByID(methodId: number, args: unknown[]): Promise<unknown> {
    return this.dispatchRPC({ methodId, params: args });
  }

  // callByName mirrors callByID but identifies the method by FQN. Used
  // by hand-written code paths that don't have a methodId — the
  // generated bindings always use ByID.
  callByName(method: string, args: unknown[]): Promise<unknown> {
    return this.dispatchRPC({ method, params: args });
  }

  /**
   * Install the seam that satisfies a step-up refusal on this connection,
   * or clear it. One installation, at boot, and nothing at a call site
   * opts in.
   *
   * That is the whole point of it being here. Wrapping each gated call
   * instead is a wrapper the next `//ao:stepup` method's UI forgets, and
   * the forgetting is invisible where it is written: on the owner's own
   * machine host presence satisfies the gate, so no ceremony ever runs
   * and the missing wrapper costs nothing until somebody is holding a
   * phone.
   */
  installStepUpProver(prover: StepUpProver | null): void {
    this.stepUpProver = prover;
  }

  // subscribe registers a handler for `channel`. Returns the
  // unsubscribe function; matches Wails' Events.On contract.
  subscribe(channel: string, handler: EventHandler): () => void {
    let set = this.subscribers.get(channel);
    if (!set) {
      set = new Set();
      this.subscribers.set(channel, set);
    }
    set.add(handler);
    // A new subscriber is live demand, exactly as an RPC is: a pane
    // opening wants the stream NOW, and while a backoff (dormant or
    // ordinary) is queued, ensureConnected would only hand back the
    // pending promise. Paced exactly as the RPC path is, so a pane that
    // remounts in a loop cannot turn the ladder into a dial storm.
    this.collapseBackoffForDemand();
    // Connect lazily on first subscribe so an event-only listener
    // doesn't have to wait for an explicit RPC to bring the socket up.
    // A failure is the connect path's to report, once per outage; a line
    // per subscriber would print once per store on every boot against a
    // computer that is off.
    void ignoreRejection(this.ensureConnected(), 'owner-reports');
    return () => {
      const current = this.subscribers.get(channel);
      if (!current) return;
      current.delete(handler);
      if (current.size === 0) {
        this.subscribers.delete(channel);
      }
    };
  }

  /**
   * Name the threads this connection is looking at, narrowing the
   * entity-filtered channels (./entityFilteredChannels.ts) server-side,
   * and the subagent transcripts it is viewing, which narrow
   * `provider:item_event` further: a child row arrives only for a scope
   * named here (./frames.ts ClientWatchFrame).
   *
   * Both sets are ABSOLUTE and idempotent: an identical pair sends nothing,
   * and EMPTY ones are legal values meaning "no panes open" and "no agent
   * open". Composed from surface EXISTENCE and never from visibility — an
   * off-screen pane, a hidden document and a background tab all keep
   * watching, because a surface that stopped receiving would render
   * wrongly the moment it is looked at.
   *
   * A scope set past MAX_WATCH_SCOPES is not truncated: its heaviest
   * threads are named whole (composeWatchScopes). Wider delivery costs
   * bytes; a truncated set would silently stop an open agent view.
   *
   * Nothing here is authorization. It reduces what this client asks to be
   * sent; what it is ALLOWED to be sent is the per-connection origin and
   * grant filters, which the backend applies regardless.
   *
   * Returns silently when disconnected: the set is retained and restated on
   * the next open, ahead of the replay frame.
   */
  setWatchedThreads(threadIds: readonly string[], scopes: readonly WatchScope[]): void {
    // Sorted + deduped so the dedup compare is a plain sequence equality
    // and the wire bytes are stable for an unchanged composition — pane
    // registries iterate in insertion order, which reshuffles on a reorder
    // that changes nothing about what is being watched.
    const next = [...new Set(threadIds)].sort();
    if (next.length > MAX_WATCH_THREADS) {
      // Unreachable by construction: the set is bounded by the number of
      // open thread surfaces, orders of magnitude below this. If it ever happens, the backend
      // would refuse the frame anyway, so report it and leave the previous
      // set standing rather than sending a truncated one — a truncated set
      // silently stops watching a thread that IS open, which is the one
      // outcome this whole mechanism must not produce.
      console.warn(`wsClient: watch set of ${next.length} exceeds ${MAX_WATCH_THREADS}; not narrowing`);
      this.diagnosticsSink?.(
        'transport: watched-thread set exceeded the wire bound',
        `${next.length} threads`,
      );
      return;
    }
    const nextScopes = composeWatchScopes(scopes);
    if (this.watch !== null && sameStringList(this.watch.threads, next)
      && sameWatchScopes(this.watch.scopes, nextScopes)) return;
    if (nextScopes === null) {
      console.warn(`wsClient: watch scope set of ${scopes.length} cannot be stated; admitting every scope`);
      this.diagnosticsSink?.(
        'transport: watched-scope set exceeded the wire bound',
        `${scopes.length} scopes`,
      );
    }
    this.watch = { threads: next, scopes: nextScopes };
    if (this.readySocket() !== null && this.protocolMismatch === null) {
      this.sendFrame(watchFrame(this.watch));
    }
  }

  /**
   * State whether this CLIENT is in the foreground, for this connection.
   *
   * The whole-app native lifecycle — the phone shell's pause/resume — and
   * nothing finer. Never a pane, never document visibility, never focus:
   * off-view work shedding is a rejected design here, and a surface that
   * stopped receiving would render wrongly the moment it is looked at. A
   * backgrounded whole client is the one case where nothing on it is being
   * looked at at all.
   *
   * Idempotent, and `'active'` is the resting state: a client that never
   * calls this never puts a byte on the wire, which is every desktop and
   * browser client. The one door meant for callers is
   * ./lease.ts `setClientLease`, which states it to every attached backend.
   *
   * Returns silently when disconnected: the state is retained and restated
   * on the next open, beside the watch set.
   */
  setLease(state: LeaseState): void {
    if (this.lease === state) return;
    this.lease = state;
    if (this.readySocket() !== null && (this.protocolMismatch === null || this.protocolMismatch.compatibility === 'peer-outdated')) {
      this.sendFrame({ type: 'lease', state });
    }
    if (state === 'active') this.resumeWatchdog();
    else {
      this.setAwaitingFrameSinceResume(false);
      this.retireDeliveryProbe();
    }
    this.applyLeaseToDormantLadder();
  }

  // applyLeaseToDormantLadder controls probing while the native app is paused.
  // The two directions are deliberately not symmetric.
  //
  // BACKGROUND touches only a DORMANT ladder: cancel the probe timer,
  // because a phone in a pocket has nothing to keep current. An ordinary
  // ladder is left climbing — an outage measured in seconds resolves itself
  // before the distinction matters, and stopping it would make a
  // five-second app switch cost a reconnect.
  //
  // ACTIVE wakes WHATEVER ladder is running, dormant or not. Coming back to
  // the foreground is a person acting, and the first thing they do is look;
  // waking a ladder that was already climbing costs one attempt per
  // transition, because setLease ignores a state that did not change.
  private applyLeaseToDormantLadder(): void {
    if (this.life.disposed || this.terminal !== null) return;
    if (this.openSocket() !== null) return;
    if (this.lease === 'background') {
      if (!this.isDormant()) return;
      // Only the timers: the attempt stays queued, so demand still fires
      // it and its promise keeps an owner.
      this.queuedAttempt?.life.dispose();
      this.setReconnecting(null);
      return;
    }
    this.wakeReconnectLadder();
  }

  /**
   * State whether this screen is being looked at, and which threads it shows.
   *
   * THIS IS NOT THE WATCH SET AND NOT THE LEASE. The watch set is pane
   * EXISTENCE and narrows what this connection is sent; the lease is the
   * whole-client native lifecycle. This is neither: it changes nothing about
   * delivery or rendering, and is read for one decision on the backend —
   * whether to raise an OS notification about something already on screen
   * (`internal/app/app_notifications.go`). Nothing here sheds work.
   *
   * Both halves replace the last frame together, so a screen that blurs and
   * closes its pane stops being attended in one frame rather than keeping
   * whichever half it stopped restating.
   *
   * Idempotent, and silent when disconnected: the state is retained and
   * restated on the next open, beside the watch set and the lease. The door
   * meant for callers is `stores/screenPresence.ts`, which states it to every
   * attached backend.
   */
  setPresence(focused: boolean, threadIds: readonly string[], active = false): void {
    // Sorted + deduped for the same reason the watch set is: pane registries
    // iterate in insertion order, and a reorder that changes nothing about
    // what is on screen must not write a frame.
    const threads = [...new Set(threadIds)].sort();
    if (threads.length > MAX_WATCH_THREADS) {
      // Unreachable by construction — this set is a subset of the open panes,
      // which the watch set already bounds. The backend would refuse the
      // frame, so leave the previous presence standing rather than send a
      // truncated one: a truncated set claims a thread is off screen when it
      // is not, and the notification it costs is the one about that thread.
      console.warn(`wsClient: presence set of ${threads.length} exceeds ${MAX_WATCH_THREADS}; not stating it`);
      return;
    }
    const previous = this.presence;
    if (
      previous !== null &&
      previous.focused === focused &&
      previous.active === active &&
      sameStringList(previous.threads, threads)
    ) {
      return;
    }
    this.presence = { focused, active, threads };
    if (this.readySocket() !== null && this.protocolMismatch === null) {
      this.sendFrame({ type: 'presence', focused, active, threads });
    }
  }

  /** Current transport status snapshot. Cheap; safe to call repeatedly. */
  getStatus(): TransportStatusSnapshot {
    return this.statusSnapshot;
  }

  /**
   * Subscribe to transport status changes. Handler is invoked
   * synchronously with the current snapshot so the caller can seed
   * state without a separate `getStatus` race.
   */
  onStatusChange(handler: StatusHandler): () => void {
    this.statusHandlers.add(handler);
    handler(this.statusSnapshot);
    return () => {
      this.statusHandlers.delete(handler);
    };
  }

  /** Replay boundaries for every connection, including initial attachment. */
  onReplay(handler: ReplayHandler): () => void {
    this.replayHandlers.add(handler);
    return () => { this.replayHandlers.delete(handler); };
  }

  /**
   * Fires when meaningful inbound progress arrives (hello, events, batches,
   * replay completion, RPC replies, or matched wake probes). Unsolicited
   * bare keepalive pings do not fire this, so a stalled sync cannot mask
   * itself behind heartbeats.
   */
  onInboundProgress(handler: () => void): () => void {
    this.inboundProgressHandlers.add(handler);
    return () => { this.inboundProgressHandlers.delete(handler); };
  }

  private notifyInboundProgress(): void {
    for (const handler of this.inboundProgressHandlers) {
      try { handler(); }
      catch (err) { console.warn('wsClient: inbound progress handler threw', err); }
    }
  }

  private isProgressEventEntry(entry: { channel?: unknown; watermark?: unknown } | null | undefined): boolean {
    if (!entry || entry.watermark === true) return false;
    return typeof entry.channel === 'string' && entry.channel !== 'system:stats';
  }

  private retireDeliveryProbe(): void {
    const socket = this.openSocket();
    if (!socket?.deliveryProbe) return;
    socket.deliveryProbe.resolve();
    socket.deliveryProbe = null;
  }

  /**
   * Establish an ordered delivery boundary on an open, ready socket by
   * sending a tagged ping (reusing an in-flight probe within the same wake).
   * Resolves when the server echoes the tag through its ordered event pump,
   * when the socket closes or backgrounds, or after `fallbackMs` (for older
   * peers or silent links). Presentation-only: never disconnects or resets
   * cursors.
   */
  probeDeliveryBoundary(fallbackMs = 1_500): Promise<void> {
    const socket = this.readySocket();
    if (socket === null) return Promise.resolve();
    if (socket.deliveryProbe !== null) return socket.deliveryProbe.promise;
    const id = `p${++socket.nextPingSeq}`;
    let settled = false;
    let cancelTimer: () => void = () => {};
    let resolvePromise!: () => void;
    const finish = (): void => {
      if (settled) return;
      settled = true;
      cancelTimer();
      if (socket.deliveryProbe?.id === id) socket.deliveryProbe = null;
      resolvePromise();
    };
    const promise = new Promise<void>((resolve) => {
      resolvePromise = resolve;
    });
    cancelTimer = socket.life.timeout(finish, fallbackMs);
    socket.deliveryProbe = {
      id,
      promise,
      resolve: finish,
    };
    this.sendFrame({ type: 'ping', id });
    return promise;
  }

  private publishReplay(phase: 'start' | 'complete' | 'cancel'): void {
    if (phase !== 'start' && !this.recoveringReplay) return;
    this.recoveringReplay = phase === 'start';
    const resumed = this.connectionEpoch > 1;
    for (const handler of Array.from(this.replayHandlers)) {
      try { handler(phase, resumed); }
      catch (err) { console.warn('wsClient: replay handler threw', err); }
    }
  }

  /** What the backend said about itself in its hello frame, or null if
   *  none has arrived (including against a backend too old to send one). */
  getHello(): TransportHello | null {
    return this.helloSnapshot;
  }

  /**
   * Subscribe to hello changes. Fires synchronously with the current
   * value, then whenever a connection reports a different one.
   */
  onHelloChange(handler: HelloHandler): () => void {
    this.helloHandlers.add(handler);
    handler(this.helloSnapshot);
    return () => {
      this.helloHandlers.delete(handler);
    };
  }

  /** Current wire protocol mismatch verdict for this backend, or null when compatible/unknown. */
  getProtocolMismatch(): ProtocolMismatch | null {
    return this.protocolMismatch;
  }

  private rpcAllowedUnderMismatch(spec: { methodId?: number; method?: string }): boolean {
    return this.protocolMismatch?.compatibility === 'peer-outdated'
      && isBridgeMethod(spec.methodId, spec.method);
  }

  private protocolMismatchError(mismatch: ProtocolMismatch): TransportError {
    return new TransportError('protocol_mismatch', protocolMismatchErrorMessage(mismatch), {
      backend: this.backend,
    });
  }

  /**
   * Force a reconnect attempt immediately. Cancels any queued backoff
   * timer and kicks off a fresh connect. Safe to call from a UI button
   * — when an attempt is already in flight, this is a no-op.
   *
   * This is also the manual escape hatch out of both terminal latches.
   * Un-latching on an explicit user action keeps the stop-the-ladder
   * decision about the AUTOMATIC loop: one attempt per click can't storm
   * anything, and if the refusal was a lie told by something in the path
   * (a proxy 404-ing while the backend was down, a pairing completed in
   * another tab of this browser) this is what recovers. A condition that
   * still holds re-latches within one round trip.
   */
  triggerReconnect(): void {
    if (this.life.disposed) return;
    this.clearTerminal();
    if (this.openSocket() !== null) {
      if (this.statusSnapshot.checkingConnection) {
        this.forceReconnect('retry while checking resumed connection');
        this.wakeReconnectLadder();
        return;
      }
      // A half-open socket also reads as OPEN. An explicit retry
      // deserves the watchdog's staleness verdict now rather than at
      // its next interval; on a genuinely live socket this is a no-op.
      this.checkStaleness();
      return;
    }
    // Reset the backoff so a manual retry starts at the lowest delay, and
    // the ladder's age with it — a person clicking Retry is the clearest
    // demand there is, so a dormant ladder becomes an ordinary one again.
    // Going through fire() (rather than cancelling the timer and starting
    // a fresh connect) settles the scheduled connectPromise, so RPCs
    // already queued behind the backoff ride the retried attempt instead
    // of hanging on an abandoned promise until their 60s timeout.
    // Drop any cached attached-backend manifest on explicit Retry so the user's
    // click fetches `/bootstrap/<id>.json?probe=1` immediately (bypassing Go's
    // offline cache and resetting its prober) instead of burning cached wsUrl
    // dials and then falling back to a passive cached-offline manifest fetch.
    if (this.backend !== HOME_BACKEND) {
      this.bootstrap = null;
      this.bootstrapPromise = null;
    }
    if (this.queuedAttempt !== null) {
      this.wakeReconnectLadder();
      return;
    }
    this.attemptFailed = false;
    this.reconnectAttempt = 0;
    this.ladderStartedAt = 0;
    this.lastDemandCollapseAt = 0;
    this.pendingSleepWake = false;
    this.nextBootstrapForced = true;
    if (this.connectPromise !== null) {
      // An attempt is in flight. Racing a second connect against it
      // would mint a parallel socket and orphan one of the two — let
      // it finish; its close path reschedules on failure.
      return;
    }
    void this.ensureConnected().catch((err) => {
      console.warn('wsClient: triggerReconnect failed', err);
    });
  }

  /**
   * Probe immediately when the local host reports that this backend answered
   * `/healthz` (`backend:set-changed` `reachable`). Unlike `triggerReconnect`,
   * this never clears terminal auth/pairing latches, never disturbs an already
   * open socket, respects a backgrounded native lease, and preserves
   * accumulated outage age (`ladderStartedAt`) until real WebSocket traffic
   * succeeds — so a peer that answers `/healthz` while dropping upgrades
   * cannot reset browser dormancy.
   */
  notifyBackendReachable(): void {
    if (this.life.disposed || this.terminal !== null || this.lease === 'background') return;
    if (this.openSocket() !== null) return;
    if (this.queuedAttempt === null) return;
    this.attemptFailed = false;
    this.queuedAttempt.fire();
  }

  /**
   * Re-dial so the upgrade names the session this browser just paired,
   * and resolve once the transport has settled under it.
   *
   * Called once, when the pairing flow completes: any socket opened
   * before the credential existed dialed without a ticket, so its
   * upgrade named whatever the page cookie did — on a browser that also
   * holds the local page cookie, that is the LOCAL channel, and
   * revoking the new device would never reach it.
   *
   * It returns a promise because the app mounts on the other side of it
   * (`src/main.ts`): boot RPCs issued mid-transition would be failed by
   * the retiring socket or by a first post-pairing attempt that fails
   * once, for a pairing that worked. The wait is bounded
   * (`REDIAL_SETTLE_BUDGET_MS`): a backend that is down must still mount
   * the app, whose reconnecting banner is the designed surface for it.
   */
  async redialAfterPairing(): Promise<void> {
    // The credential that just landed published the grants it carries, and
    // this page's screens key off them. Re-read before the dial rather
    // than after: the pairing screen unmounts into the ordinary app on the
    // same tick, and a surface that mounted against the pre-pairing answer
    // would sit disabled until something else happened to invalidate it.
    refreshGrantedScopes(this.backend);
    if (this.life.disposed) return;
    this.clearTerminal();
    this.attemptFailed = false;
    this.reconnectAttempt = 0;

    // Settle whatever the pre-pairing page left running first, so the
    // dial below is the only attempt in flight. A queued backoff is
    // FIRED rather than waited out: its delay was priced for a failure,
    // not for a credential that just arrived, and firing settles the
    // same promise the timer would have.
    this.queuedAttempt?.fire();
    const inFlight = this.connectPromise;
    // Guarded rather than awaiting null: a detach below must stay
    // synchronous with this call when nothing is in flight.
    if (inFlight !== null) await ignoreRejection(inFlight, 'owner-reports');
    if (this.life.disposed) return;

    // Retire a socket that did not name the paired session on its
    // upgrade. An attempt fired above may have produced a correct one
    // already, and closing that would cost a needless round trip.
    if (this.socket !== null && !this.socket.namedPairedSession) this.detachSocket();

    // Hand back once the transport is usable, once the budget is spent,
    // or once the client closes: disposing `wait` is the settlement.
    // Every outcome resolves: this call reports that the transport has
    // had its chance, never whether it took it.
    await new Promise<void>((resolve) => {
      const wait = this.life.child();
      wait.add(resolve);
      wait.timeout(wait.dispose, REDIAL_SETTLE_BUDGET_MS);
      void this.ensureConnected().then(wait.dispose, wait.dispose);
    });
  }

  // detachSocket retires the live socket WITHOUT routing its death
  // through the reconnect path. Only redialAfterPairing needs that:
  // every other close is a real one the ladder must answer. Retiring
  // detaches the socket's listeners, so its close event reaches nothing.
  //
  // It owes `connectPromise` its own null: a detach has no replacement
  // attempt yet, and a promise left set would hand every later
  // ensureConnected a promise for a socket that is gone.
  private detachSocket(): void {
    const retired = this.retireSocket();
    if (retired === null) return;
    this.connectPromise = null;
    closeSocket(retired.ws, 1000, 'redial');
  }

  // retireSocket uninstalls the current socket and disposes its
  // lifetime: its listeners, stale watchdog and session renewal stop in
  // one call, and its replay window is cancelled. Returns the retired
  // socket so the caller can settle its attempt and close it.
  private retireSocket(): ActiveSocket | null {
    const current = this.socket;
    if (current === null) return null;
    this.socket = null;
    // A late async continuation may still hold the record; the buffered
    // replay must not outlive the socket with it.
    current.replayBuffer = null;
    current.deliveryProbe?.resolve();
    current.deliveryProbe = null;
    current.life.dispose();
    this.publishReplay('cancel');
    return current;
  }

  // openSocket answers the installed socket when it is OPEN.
  private openSocket(): ActiveSocket | null {
    const socket = this.socket;
    return socket !== null && socket.ws.readyState === WS_OPEN ? socket : null;
  }

  // readySocket answers the installed socket once it is OPEN and its opening
  // hello frame has been classified.
  private readySocket(): ActiveSocket | null {
    const socket = this.openSocket();
    return socket !== null && socket.handshakeDone ? socket : null;
  }

  private eventAllowedUnderMismatch(channel: string): boolean {
    if (this.protocolMismatch === null) return true;
    return this.protocolMismatch.compatibility === 'peer-outdated' && BRIDGE_EVENT_CHANNELS.has(channel);
  }

  /**
   * Register the sink that persists transport diagnostics (one summary
   * line per outage on reconnect, watchdog force-closes). Wired to the
   * always-on frontend error log by installFrontendErrorCapture;
   * injected rather than imported so the transport package stays free
   * of stores/bindings dependencies (which call back into this client).
   * `message` must be a stable string — it feeds the log's per-signature
   * dedupe — with the varying numbers in `detail`.
   */
  setDiagnosticsSink(sink: ((message: string, detail?: string) => void) | null): void {
    this.diagnosticsSink = sink;
  }

  // One renewal check. A renewal that did not land while the session is
  // still held is retried on the next tick, and the next dial renews too;
  // the sink records it so a persistent failure has a trace.
  private async renewSessionIfDue(): Promise<void> {
    const socket = this.socket;
    if (socket === null || !socket.renewsSession) return;
    const outcome = await renewPairedSessionIfDue(networkFetch, this.backend);
    // A retired socket's late answer must not act on its successor.
    if (socket.life.disposed) return;
    if (outcome === 'retryable-failure') {
      this.diagnosticsSink?.('transport: paired session renewal did not land');
    } else if (outcome === 'ended') {
      this.enterPairingRequired();
      this.forceReconnect('paired session ended');
    }
  }

  // Whether any in-flight RPC was issued inside the silence threshold,
  // and so could still be the response this socket is mid-way through
  // receiving. Scanned rather than tracked as a max: the map holds the
  // handful of calls a screen has outstanding, the scan runs once per
  // watchdog tick (10s) and stops at the first recent entry, and a
  // maintained maximum would have to be recomputed on every settle
  // anyway.
  private hasRecentlyIssuedRPC(): boolean {
    if (this.pending.size === 0) return false;
    const cutoff = Date.now() - STALE_TRAFFIC_THRESHOLD_MS;
    for (const [, flight] of this.pending.flights()) {
      if (flight.sentAt > cutoff) return true;
    }
    return false;
  }

  // Only an open socket has a deadline to refresh: a resume onto a closed
  // or connecting one changes nothing until it opens.
  private resumeWatchdog(): void {
    const socket = this.openSocket();
    // Native resume, visibilitychange and online may describe the same wake.
    // Repeated signals must not postpone the deadline without inbound traffic.
    if (socket === null || socket.awaitingFrameSinceResume) return;
    socket.lastFrameAt = Date.now();
    if (socket.replayBuffer) socket.replayStartedAt = socket.lastFrameAt;
    this.setAwaitingFrameSinceResume(true);
    if (socket.handshakeDone) void this.probeDeliveryBoundary();
  }

  private setAwaitingFrameSinceResume(value: boolean): void {
    const socket = this.socket;
    if (socket === null || socket.awaitingFrameSinceResume === value) return;
    socket.awaitingFrameSinceResume = value;
    if (this.statusSnapshot.status === 'connected') {
      this.setStatus({
        ...this.statusSnapshot,
        checkingConnection: value,
      });
    }
  }

  // One open-socket watchdog checks hello arrival, replay completion, and
  // traffic staleness after handshake.
  private checkStaleness(): void {
    // A hidden renderer may throttle both this interval and WebSocket message
    // delivery, so silence there says nothing about the socket. The visibility
    // resume path refreshes lastFrameAt before verdicts resume.
    if (documentHidden() || this.lease === 'background') return;
    const socket = this.openSocket();
    if (socket === null) return;
    if (!socket.handshakeDone) {
      if (Date.now() - socket.lastFrameAt >= REPLAY_TIMEOUT_MS) {
        this.diagnosticsSink?.('transport: hello did not arrive; forcing reconnect');
        this.forceReconnect('hello did not arrive');
      }
      return;
    }
    if (socket.replayBuffer && Date.now() - socket.replayStartedAt >= REPLAY_TIMEOUT_MS) {
      this.diagnosticsSink?.('transport: replay did not complete; forcing reconnect');
      console.warn(REPLAY_RETIRED_WARNING);
      this.forceReconnect('replay did not complete');
      return;
    }
    // Replay can itself be one large frame; let its full transfer budget
    // arbitrate until completion instead of the shorter silence threshold.
    if (socket.replayBuffer) return;
    // A single huge response frame on a slow remote link yields no
    // message event until fully received — and it blocks the
    // heartbeats queued behind it on the wire. So a RECENTLY issued RPC
    // against a remote backend suspends the verdict, and its own
    // timeout arbitrates instead of this killing a socket mid-transfer.
    //
    // Recently, not merely outstanding: a half-open remote socket keeps
    // its in-flight calls pending forever, so an outstanding call would
    // switch the watchdog off on exactly the connections it exists for.
    // A call issued longer ago than the silence threshold cannot be the
    // transfer holding the heartbeats back; it is the stall itself.
    //
    // And not at all until a socket a resume found open has delivered one
    // frame since: the calls a waking screen issues are the ones a
    // half-open socket swallows, and they must not be its alibi.
    if (this.remoteBackend && !socket.awaitingFrameSinceResume && this.hasRecentlyIssuedRPC()) return;
    const idleMs = Date.now() - socket.lastFrameAt;
    if (idleMs <= STALE_TRAFFIC_THRESHOLD_MS) return;
    const idleSeconds = Math.round(idleMs / 1000);
    console.warn(`wsClient: no traffic for ${idleSeconds}s on an open socket; forcing reconnect`);
    this.diagnosticsSink?.(
      'transport: no traffic on an open socket; forcing reconnect',
      `idle ${idleSeconds}s`,
    );
    this.forceReconnect('no traffic on an open socket');
  }

  // A failed socket is retired immediately rather than when its close event
  // lands: a browser close handshake can wait on the same broken peer.
  // Retiring detaches its listeners, so late frames and that close event
  // reach nothing.
  private forceReconnect(reason: string): void {
    const socket = this.socket;
    if (socket === null) return;
    this.handleSocketClose(socket, { code: 1006, reason });
    closeSocket(socket.ws);
  }

  // close shuts the client down permanently. After this returns, calls
  // and subscribes reject / no-op, and nothing reopens it: the phone
  // shell closes the singleton at boot when no home pairing is stored
  // (`native/boot.ts`), and a registry asked to restore a closed home
  // client throws instead (`backends.restoreHomeBackend`).
  //
  // Everything is settled before the socket is closed, and the socket is
  // retired first, so a socket whose close event fires synchronously (the
  // native shell's) reaches nothing: every caller hears the terminal
  // 'client closed', never a transient socket close.
  close(): void {
    const retired = this.retireSocket();
    this.restartRecoveryChannels.clear();
    this.life.dispose();
    this.sleepWatchLastTickAt = 0;
    this.pendingSleepWake = false;
    // Terminal by construction: a closed client runs no ladder, so a
    // call queued for a transient re-send is settled here with the rest.
    const closed = this.disconnected('closed', 'client closed', { terminal: true });
    // A queued attempt fired on a closed client rejects its promise, so
    // whoever awaits the backoff hears the close.
    this.queuedAttempt?.fire();
    if (retired !== null && !retired.settled) {
      retired.settled = true;
      retired.reject(closed);
    }
    this.failPending(closed);
    this.subscribers.clear();
    if (retired !== null) closeSocket(retired.ws, 1000, 'client close');
  }

  /** Whether `close()` has run. A closed client never reconnects, so a
   * registry must not re-register it. */
  isClosed(): boolean {
    return this.life.disposed;
  }

  // dispatchRPC is the single path both callByID and callByName route
  // through, and therefore the ONE place a step-up refusal becomes a
  // proof. A call refused for want of one runs the ceremony and is sent
  // once more with the token; its caller only ever sees the outcome.
  //
  // **Whether this call may be retried under a proof is decided HERE,
  // synchronously, before anything is sent — and that is the recursion
  // guard.** The ceremony's own RPCs are issued while `ceremonyInFlight`
  // is set, so they take the un-intercepted path by construction rather
  // than by anybody matching their names; a ceremony call refused for
  // want of a proof would otherwise wait on the ceremony waiting on it.
  //
  // The interception closure retains this call's `spec` — its params
  // included — for as long as the call is outstanding, and no longer.
  // That is the price of closing the class at one point rather than at
  // every gated call site, and it is the same window the awaiting caller
  // already holds its own arguments for.
  private dispatchRPC(spec: DispatchSpec): Promise<unknown> {
    const prover = this.ceremonyInFlight ? null : this.stepUpProver;
    const settled = this.sendRPC(spec);
    if (prover === null) return settled;
    return settled.catch((err: unknown) => {
      if (!prover.wants(err, this.backend)) throw err;
      return this.retryUnderProof(prover, spec, err);
    });
  }

  // retryUnderProof runs the ceremony and dispatches the refused call
  // once more with the token armed.
  //
  // EXACTLY once, and structurally: the retry goes through sendRPC rather
  // than dispatchRPC, so a second refusal is the answer rather than a
  // second prompt. A call refused after a proof was accepted was refused
  // for a different reason than the first time, and asking for another
  // touch would train somebody to approve prompts that do not work.
  //
  // Anything that goes wrong in the ceremony settles the caller with the
  // ORIGINAL refusal. What happened from where they sit is that the
  // change did not go through, and ./scopeRefusal.ts owns that sentence;
  // a WebAuthn error would name a fault they did not commit.
  private async retryUnderProof(
    prover: StepUpProver,
    spec: DispatchSpec,
    refusal: unknown,
  ): Promise<unknown> {
    let token: string;
    try {
      token = await this.proveInTurn(prover);
    } catch {
      throw refusal;
    }
    if (this.life.disposed) throw refusal;
    // Pass the single-use token explicitly to this retry's sendRPC call so it
    // cannot leak onto any other concurrent or subsequent frame.
    return this.sendRPC(spec, token);
  }

  // proveInTurn runs one ceremony at a time. Two calls refused at once —
  // a screen with two gated writes in flight — must not put two prompts
  // on one screen: the second is unattributable, and on most platforms it
  // simply replaces the first.
  //
  // They are SERIALIZED rather than sharing one proof, because a token
  // proves ONE call: the second refusal needs a ceremony of its own, and
  // it asks for it once the first prompt has been answered. The queue
  // tracks order and nothing else, so a ceremony that failed hands the
  // next caller its turn rather than its failure.
  private proveInTurn(prover: StepUpProver): Promise<string> {
    const turn = this.ceremonyQueue.then(() => this.runCeremony(prover));
    this.ceremonyQueue = ignoreRejection(turn, 'observed-elsewhere');
    return turn;
  }

  // runCeremony holds `ceremonyInFlight` for the whole of the ceremony,
  // which is what puts its RPCs on the un-intercepted path in
  // dispatchRPC. Set before `prove` is called and cleared after it
  // settles, so there is no window where one of its calls is dispatched
  // without the guard.
  private async runCeremony(prover: StepUpProver): Promise<string> {
    this.ceremonyInFlight = true;
    try {
      // `this`, so the ceremony's calls ride the connection that refused:
      // the token is bound to the session that began the ceremony, and
      // that has to be the session about to spend it. It is also what
      // makes the guard above cover them, since it is per client.
      return await prover.prove(this, this.backend);
    } finally {
      this.ceremonyInFlight = false;
    }
  }

  // offlineSettled: the outage has lasted UNREACHABLE_SETTLE_MS and its
  // last attempt failed with no wake since (see attemptFailed).
  private offlineSettled(): boolean {
    return this.attemptFailed && this.terminal === null && this.unreachableSince !== 0
      && this.openSocket() === null
      && Date.now() - this.unreachableSince >= harnessInterval('unreachable-settle', UNREACHABLE_SETTLE_MS);
  }

  // disconnected builds the error a failure of this computer's connection
  // rejects with: its message names this computer (./disconnectWording.ts)
  // and `diagnostic` keeps the transport's account of why.
  private disconnected(reason: DisconnectReason, diagnostic: string, init: DisconnectedErrorInit = {}): DisconnectedError {
    return new DisconnectedError(diagnostic, { ...init, backend: this.backend, reason });
  }

  // sendRPC generates an id, registers the pending entry, and either
  // sends immediately (socket open) or after the in-flight connect
  // resolves (socket connecting). One send, one settlement: the step-up
  // retry above is the only caller that ever issues a second one.
  private sendRPC(spec: DispatchSpec, stepUpToken?: string): Promise<unknown> {
    if (this.life.disposed) {
      return Promise.reject(this.disconnected('closed', 'client closed'));
    }
    if (this.protocolMismatch !== null && !this.rpcAllowedUnderMismatch(spec)) {
      return Promise.reject(this.protocolMismatchError(this.protocolMismatch));
    }
    // A call can be the first thing to run after the machine slept, ahead of
    // the sleep watch's tick and the overdue attempt: a gap it finds wakes
    // the ladder now, so the call waits on that attempt.
    if (this.sleepWatchLastTickAt !== 0) this.sampleSleepGap();
    if (this.offlineSettled()) {
      // Refuse now, naming the computer, rather than hold the caller
      // through another attempt. The call is still demand, so a queued
      // backoff collapses under the same pacing as any call's, and a
      // computer that came back connects on it.
      this.collapseBackoffForDemand();
      return Promise.reject(this.disconnected('offline', 'computer offline: its last connection attempt failed'));
    }
    if (this.pending.size >= MAX_PENDING_RPCS) {
      return Promise.reject(
        new TransportError('client_overloaded', `too many concurrent RPCs (>=${MAX_PENDING_RPCS})`),
      );
    }
    const id = generateId();
    const timeoutMs = rpcWaitMs(spec.methodId);
    return new Promise<unknown>((resolve, reject) => {
      const disarm = this.life.timeout(() => {
        const unsent = this.pending.neverWritten(id);
        const error = new TransportError('timeout', unsent
          ? `RPC ${id} timed out after ${timeoutMs}ms before it was sent`
          : `RPC ${id} timed out after ${timeoutMs}ms`);
        // Replay has the ordinary RPC's budget. Its watchdog can run
        // one tick later, after automatic reads have already expired.
        const socket = this.openSocket();
        error.silentReplay = !!socket?.replayBuffer && Date.now() - socket.lastFrameAt > STALE_TRAFFIC_THRESHOLD_MS;
        this.pending.claim(id)?.reject(error);
      }, timeoutMs);

      const frame: ClientRPCFrame = {
        type: 'rpc',
        id,
        params: spec.params,
      };
      // Treat methodId === 0 as "fall through to method name" — Wails'
      // generated bindings reserve 0 as a sentinel. Including it on the
      // wire would force the server to look up id 0 and miss the named
      // method.
      if (typeof spec.methodId === 'number' && spec.methodId !== 0) frame.methodId = spec.methodId;
      if (typeof spec.method === 'string') frame.method = spec.method;
      if (stepUpToken !== undefined) frame.stepUpToken = stepUpToken;
      // Allowlist resolved HERE, once, so a call that will never be
      // retried does not pin its params for the RPC's lifetime.
      const retry = matchesRetryAllowlist(this.retryAllowlist, spec) ? frame : null;
      this.pending.add(id, { resolve, reject, disarm, deadline: Date.now() + timeoutMs, retry, sentAt: 0 });

      // An RPC is live demand: if reconnection is sitting in a queued
      // backoff, run the attempt now instead of making the caller wait
      // it out (up to the backoff cap of nothing-visibly-happening for
      // whatever UI action issued this call). Paced, so an RPC-issuing
      // background loop cannot defeat the backoff by repeating; the
      // attempt counter is deliberately NOT reset either, so against a
      // genuinely down server the ladder keeps its height and this only
      // collapses the idle wait.
      this.collapseBackoffForDemand();
      this.ensureConnected().then(
        () => {
          if (this.protocolMismatch !== null && !this.rpcAllowedUnderMismatch(spec)) {
            this.pending.claim(id)?.reject(this.protocolMismatchError(this.protocolMismatch));
            return;
          }
          // queue ignores a call already settled (a close, its timeout, or
          // close()): its frame must not be written after its answer.
          this.pending.queue(id, frame);
          this.flushRPCs();
        },
        (err) => {
          this.pending.claim(id)?.reject(err);
        },
      );
    });
  }

  // ensureConnected returns a promise that resolves once the socket is
  // OPEN. Multiple concurrent callers share the in-flight promise; the
  // promise is replaced each time the socket transitions back to
  // closed/connecting so reconnect attempts are observable.
  /** Join the client's existing bootstrap/dial, including its one-use page ticket. */
  ready(): Promise<void> { return this.ensureConnected(); }

  private ensureConnected(): Promise<void> {
    if (this.life.disposed) {
      return Promise.reject(this.disconnected('closed', 'client closed'));
    }
    if (this.readySocket() !== null) {
      return Promise.resolve();
    }
    if (this.terminal !== null) {
      // Terminal: refuse without touching the network. Passive demand
      // (a background poll, a subscribe from a remounting pane) must not
      // turn the stopped ladder back into one fetch per caller.
      return Promise.reject(
        this.disconnected(this.terminal.status, this.terminal.message, {
          cause: this.terminal.cause,
          terminal: true,
        }),
      );
    }
    if (this.connectPromise) {
      return this.connectPromise;
    }
    this.connectPromise = this.connect();
    return this.connectPromise;
  }

  // connect performs one connection attempt. On open it resolves the
  // outer promise; on close it triggers the reconnect schedule.
  //
  // Pre-socket failures (bootstrap, ticket mint, URL or constructor throws)
  // null `this.connectPromise` on the way out so a fresh ensureConnected
  // call after the failure starts a new attempt rather than re-awaiting
  // a permanently-rejected Promise. A bootstrap failure also schedules a
  // reconnect — without that, a transient 5xx on the manifest fetch would
  // leave the client permanently broken until the next user-initiated
  // RPC.
  private async connect(): Promise<void> {
    this.lastAttemptStartedAt = Date.now();
    let bootstrap: Bootstrap;
    let dialTicket: string | null = null;
    let ws: WSLike;
    try {
      bootstrap = await this.getBootstrap();
      // A PAIRED device holds its session credential in script (it arrived
      // in the /auth/pair response body, not as a cookie), so the upgrade
      // names its session through the single-use ticket instead
      // (docs/specs/remote-access.md §4). Minted fresh per attempt — a
      // ticket lives seconds and is spent whether or not the upgrade
      // succeeds. Mint BEFORE evaluating pairingRequired so a session proved
      // dead during the mint latches 'pairing-required' immediately instead
      // of dialing unpaired and flipping to 'unauthorized'. The unpaired path
      // (every embedded and local page: their cookie rides the upgrade by
      // itself) stays fully synchronous.
      let ticketOutcome: DialTicketResult = { kind: 'unpaired' };
      if (hasPairedSession(this.backend)) {
        ticketOutcome = await mintDialTicketResult(networkFetch, this.backend);
      }
      if (this.life.disposed) {
        throw this.disconnected('closed', 'client closed', { terminal: true });
      }
      if (ticketOutcome.kind === 'minted') {
        dialTicket = ticketOutcome.ticket;
      }
      // Both terminal conditions are decided here, against the manifest
      // that just landed, and in this order. The pairing rule is asked
      // FIRST so a page that is going to latch on it never publishes a
      // moment of 'reconnecting' on the way: clearTerminal below is
      // evidence that a latched condition has lifted, and for an unpaired
      // networked page it has not.
      if (ticketOutcome.kind === 'ended' || this.pairingRequired(bootstrap.remote === true)) {
        this.enterPairingRequired();
        throw this.disconnected('pairing-required', 'this backend admits paired devices only', {
          terminal: true,
        });
      }
      // A manifest in hand means the credential was accepted, and the
      // pairing rule just answered no, so a latched refusal is history.
      // Republishing here rather than at socket-open means the banner stops
      // naming a cause that no longer holds as soon as we have the
      // evidence.
      this.clearTerminal();
      if (ticketOutcome.kind === 'transient') {
        // No ticket, session still held: the mint could not prove the
        // stored session right now (endpoint unreachable, transient key read
        // failure, or the owner has not confirmed the pairing yet) and did NOT
        // conclude it is dead. Dialing anyway would let a page cookie this
        // browser may also hold ride the upgrade and admit this screen as the
        // LOCAL channel — a socket that revoking this device never reaches.
        // Fail the attempt instead; the ladder retries.
        throw this.disconnected('unreachable', 'paired session has no dial ticket');
      }
      // No credential is appended: the upgrade is same-origin, so the
      // browser attaches the session cookie itself. Non-browser clients
      // (the harness client, the e2e suite) present the session token as
      // a query parameter against the same validation instead.
      //
      // What IS appended is this screen's identity, so bound methods can
      // attribute a write and so this client can recognize the echo of its own
      // change. It rides the URL rather than a post-open frame because it has to
      // be in place before the first RPC lands: a draft saved in the window
      // before a handshake completed would echo back into the composer that
      // typed it. Both ids are opaque and the backend re-validates their shape.
      // The manifest's wsUrl, carried onto the home endpoint when this
      // client's page is not its backend's (./homeEndpoint.ts). The
      // identity for every same-origin client, and for an ATTACHED
      // backend's socket in every client — homeWsUrl leaves an absolute
      // url naming another host exactly as it found it.
      let url = withClientIdentity(homeWsUrl(bootstrap.wsUrl));
      if (dialTicket !== null) {
        const withTicket = new URL(url);
        withTicket.searchParams.set('ticket', dialTicket);
        url = withTicket.toString();
      }

      // A socket still installed here is closing: its peer began the close
      // handshake and demand started this attempt before the event landed.
      // Retired, its late close reaches nothing; its calls exit as a
      // detached socket's do. Retiring notifies replay handlers, which may
      // close the client.
      this.retireSocket();
      if (this.life.disposed) {
        throw this.disconnected('closed', 'client closed', { terminal: true });
      }
      ws = this.createSocket(url);
    } catch (err) {
      this.connectPromise = null;
      if (err instanceof BackendStartingError) {
        // The backend answered and is booting. Not a preparation failure
        // and not an outage rung: publish its progress and ask again.
        this.enterStarting(err.progress);
        throw this.disconnected('starting', 'backend is starting', { cause: err });
      }
      // A refused credential is not a transient failure. For a session
      // that can't mint a new token it is terminal — latch it BEFORE
      // scheduleReconnect below, which is what reads the latch and
      // declines to queue another attempt.
      if (err instanceof BootstrapRejectedError && this.isRemoteSession()) {
        if (err.paired || !this.probeLoopbackOrigin()) this.enterPairingRequired();
        else this.enterCredentialDead(err);
      } else if (err instanceof DamagedTrustError) {
        // Decided before any request left (networkTrust.certificatePin,
        // consulted by the manifest fetch and the dial alike), and no
        // retry reads the store back. Only pairing again rewrites it, so
        // the pairing latch is the answer here too.
        this.enterPairingRequired(err);
      }
      this.recordPreSocketFailure(err);
      // Re-raise so the awaiter sees the rejection, but also kick off a
      // reconnect so a transient bootstrap failure recovers without
      // requiring fresh user input.
      this.scheduleReconnect();
      // Wrapped, not re-thrown raw. A failed manifest fetch rejects with
      // whatever fetch threw (a bare TypeError, "Failed to fetch"), and
      // that is a TRANSPORT failure that isTransportClassError could not
      // recognise — so a caller with side effects read it as a definite
      // "nothing happened" when the request may in fact never have been
      // sent. Wrapping puts every connect-stage failure in the one class
      // callers classify on, with the original preserved as `cause`.
      if (err instanceof DisconnectedError) throw err;
      throw this.disconnected(this.terminal?.status ?? 'unreachable', 'transport unreachable', {
        cause: err,
        terminal: this.terminal !== null,
      });
    }
    return await new Promise<void>((resolve, reject) => {
      const socket: ActiveSocket = {
        ws,
        life: this.life.child(),
        bootstrap,
        namedPairedSession: dialTicket !== null,
        handshakeDone: false,
        settled: false,
        resolve,
        reject,
        lastError: null,
        renewsSession: false,
        connectedAt: 0,
        lastFrameAt: 0,
        awaitingFrameSinceResume: false,
        deliveryProbe: null,
        nextPingSeq: 0,
        replayBuffer: null,
        replayStartedAt: 0,
      };
      this.socket = socket;
      socket.life.listen(ws, 'open', () => this.handleSocketOpen(socket));
      socket.life.listen(ws, 'message', (ev) => this.handleSocketMessage(socket, ev));
      socket.life.listen(ws, 'error', (errEv) => {
        // The browser-spec WebSocket error event fires before close.
        // We don't reject here — the close event delivers the canonical
        // signal and the reconnect path takes over. Logging the event
        // leaves a debug breadcrumb for environments where the close
        // reason is opaque.
        //
        // Retained as the close's `cause`: on the browser the event
        // carries no detail, but a `--connect` shell and the test fake
        // deliver a real Error here, and the close code alone (1006 for
        // every abnormal end) cannot distinguish them.
        socket.lastError = errEv;
        console.warn('wsClient: socket error', errEv);
      });
      socket.life.listen(ws, 'close', (ev) => this.handleSocketClose(socket, ev));
    });
  }

  // handleSocketOpen arms the staleness watchdog and waits for this socket's
  // opening hello frame. State frames, replay, and queued RPCs stay held until
  // applyHello classifies hello.protocolVersion and runs completeHandshake so
  // a mismatched peer never receives ordinary traffic on either a fresh page
  // load or a reconnect after an upgrade.
  private handleSocketOpen(socket: ActiveSocket): void {
    socket.lastFrameAt = Date.now();
    socket.life.interval(() => this.checkStaleness(), STALE_CHECK_INTERVAL_MS);
  }

  // completeHandshake finishes a socket's opening handshake once hello has
  // been classified: restates watch/lease/presence, issues replay (full when
  // compatible, bridge-only on peer-outdated, omitted on self-outdated),
  // rejects disallowed queued RPCs, flushes allowed RPCs, settles outages,
  // and resolves ensureConnected.
  private completeHandshake(socket: ActiveSocket, mismatch: ProtocolMismatch | null): void {
    socket.handshakeDone = true;
    socket.settled = true;
    // New connection generation: every cursor carried across the
    // reconnect now reads as "observed on a previous connection", so the
    // seq jump the replay answer may legitimately produce on this
    // channel isn't mistaken for a mid-connection drop (see ChannelCursor).
    this.connectionEpoch += 1;
    // Slots held on a socket this client detached (redialAfterPairing)
    // are not this socket's.
    this.pending.releaseWire();
    // NOT a backoff reset: reaching OPEN only proves the handshake
    // succeeded, and an accept-then-close server would pin the ladder
    // at its floor. handleSocketClose resets it once the connection
    // proved stable (BACKOFF_RESET_AFTER_MS).
    socket.connectedAt = Date.now();
    this.lastConnectedAt = socket.connectedAt;

    if (mismatch === null) {
      this.publishReplay('start');
      if (this.watch !== null) {
        this.sendFrame(watchFrame(this.watch));
      }
      if (this.lease !== 'active') {
        this.sendFrame({ type: 'lease', state: this.lease });
      }
      if (this.presence !== null) {
        this.sendFrame({
          type: 'presence',
          focused: this.presence.focused,
          active: this.presence.active,
          threads: this.presence.threads,
        });
      }
      const scope = socket.bootstrap.launchId ?? '';
      const replay: Record<string, number> = {};
      if (!this.isRemoteSession(socket.bootstrap.remote === true)) {
        replay[NOTIFICATION_ACTIVATED_CHANNEL] = loadNotificationActivationSeq(scope);
        this.notificationCheckpointScope = scope;
      } else {
        this.notificationCheckpointScope = null;
      }
      socket.replayBuffer = new ReplayBuffer();
      socket.replayStartedAt = Date.now();
      for (const [channel, cursor] of this.lastSeqByChannel) {
        replay[channel] = cursor.seq;
      }
      this.sendFrame({
        type: 'replay',
        lastSeqByChannel: replay,
      });
    } else if (mismatch.compatibility === 'peer-outdated') {
      // Narrow server delivery to zero watched threads (not wildcard) and
      // replay only the bridge update channels.
      this.sendFrame({ type: 'watch', threads: [], scopes: [] });
      if (this.lease !== 'active') {
        this.sendFrame({ type: 'lease', state: this.lease });
      }
      const err = this.protocolMismatchError(mismatch);
      for (const call of this.pending.claimQueued((queued) => !this.rpcAllowedUnderMismatch(queued))) {
        call.reject(err);
      }
      this.publishReplay('start');
      const replay: Record<string, number> = {};
      for (const channel of BRIDGE_EVENT_CHANNELS) {
        const cursor = this.lastSeqByChannel.get(channel);
        if (cursor !== undefined) replay[channel] = cursor.seq;
      }
      socket.replayBuffer = new ReplayBuffer();
      socket.replayStartedAt = Date.now();
      this.sendFrame({
        type: 'replay',
        lastSeqByChannel: replay,
      });
    } else {
      // self-outdated: bound the server stream with empty watch + background
      // lease, reject every queued RPC, and skip replay.
      this.sendFrame({ type: 'watch', threads: [], scopes: [] });
      this.sendFrame({ type: 'lease', state: 'background' });
      const err = this.protocolMismatchError(mismatch);
      for (const call of this.pending.claimQueued(() => true)) {
        call.reject(err);
      }
    }

    // After the replay frame, so the connection's event cursor is
    // reconciled before queued work, including re-sends, lands on it.
    this.flushRPCs();
    this.connectPromise = null;
    this.preOpenFailures = 0;
    this.sleepWatchLastTickAt = 0;
    this.pendingSleepWake = false;
    // An open socket outlives a paired session's access window; see
    // SESSION_RENEWAL_CHECK_INTERVAL_MS.
    if (hasPairedSession(this.backend)) {
      socket.renewsSession = true;
      socket.life.interval(() => void this.renewSessionIfDue(), SESSION_RENEWAL_CHECK_INTERVAL_MS);
    }
    this.attemptFailed = false;
    this.unreachableSince = 0;
    this.setStatus({ status: 'connected', nextAttemptAt: null });
    if (this.outage !== null) {
      const downSeconds = ((Date.now() - this.outage.startedAt) / 1000).toFixed(1);
      const cause = this.outage.closeCode === null ? 'no socket opened' : `close code ${this.outage.closeCode}`;
      const detail = `down ${downSeconds}s, ${cause}, ${this.outage.attempts} failed attempts`;
      // Console too, not just the sink: remote clients can't persist
      // through ReportFrontendErrorBatch (host-scoped), and the console
      // line is then the only surviving evidence of the outage.
      console.info(`wsClient: reconnected after outage (${detail})`);
      this.diagnosticsSink?.('transport: reconnected after outage', detail);
      this.outage = null;
    }
    socket.resolve();
  }

  private handleSocketMessage(socket: ActiveSocket, ev: MessageEvent): void {
    // Any inbound frame is proof of life — refresh the staleness
    // watchdog before any validation can reject the frame. A frame is
    // also the only thing that proves the far side was there, so it is
    // what "last seen" is measured from.
    socket.lastFrameAt = Date.now();
    this.lastConnectedAt = socket.lastFrameAt;
    this.setAwaitingFrameSinceResume(false);
    const text = typeof ev.data === 'string' ? ev.data : '';
    if (!text) return;
    if (text.length > this.maxFrameBytes) {
      // Not dropped silently: the matching RPC would wait out its
      // timeout. Extract its id with a tolerant regex (a full JSON parse
      // of an oversized payload would itself fail), reject it, and
      // fail loud.
      const id = extractRpcIdFromOversizedFrame(text);
      const err = new TransportError(
        'frame_too_large',
        `frame ${text.length} bytes exceeds cap ${this.maxFrameBytes} (rpc=${id ?? 'unknown'})`,
      );
      console.error('wsClient:', err.message);
      if (id !== null) this.pending.claim(id)?.reject(err);
      return;
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(text);
    } catch {
      // Rate-limited, and NOT an error-level log: a peer emitting
      // unparseable frames would otherwise write one console line per
      // frame, and console spam during a wire problem buries the one
      // line that explains it.
      this.noteUnknownInput('unparseable');
      return;
    }
    // A frame is an object with a string `type`. Anything else — a JSON
    // primitive, an array, null — is not addressable by this client and
    // is counted rather than thrown on. `null` in particular would make
    // every property read below throw.
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      this.noteUnknownInput('non-object');
      return;
    }
    const type = (parsed as { type?: unknown }).type;
    if (typeof type !== 'string') {
      this.noteUnknownInput('untyped');
      return;
    }
    this.handleFrame(socket, parsed as ServerFrame, text.length);
  }

  // recordPreSocketFailure books an attempt that died before a socket
  // existed (manifest fetch, dial-ticket mint) into the outage the ladder
  // is riding out, opening one when no socket close did. The outage's
  // first such failure is the one that reaches the console and the
  // diagnostics sink, because it carries the verdict a socket death does
  // not (the manifest's HTTP status, a refused credential); a backend
  // that is off answers every later attempt identically, and the
  // reconnect summary carries the tally.
  private recordPreSocketFailure(err: unknown): void {
    if (this.outage === null) {
      this.outage = { startedAt: Date.now(), closeCode: null, attempts: 0, preSocketAttempts: 0 };
    }
    this.outage.attempts += 1;
    this.outage.preSocketAttempts += 1;
    this.attemptFailed = true;
    if (this.unreachableSince === 0) this.unreachableSince = Date.now();
    if (this.outage.preSocketAttempts !== 1) return;
    console.warn('wsClient: connection preparation failed', err);
    this.diagnosticsSink?.(
      'transport: connection preparation failed',
      errString(err),
    );
  }

  // handleSocketClose tears down after a socket dies: outage
  // bookkeeping, pending-RPC rejection, bootstrap-cache invalidation,
  // attempt settlement, and the reconnect schedule.
  private handleSocketClose(socket: ActiveSocket, ev: Pick<CloseEvent, 'code' | 'reason'>): void {
    // Read before retiring, which drops the buffer.
    const replayCompleted = socket.replayBuffer === null;
    this.retireSocket();
    // Backoff reset on STABILITY, not on open: a connection that
    // served for BACKOFF_RESET_AFTER_MS proves the far side is
    // healthy, so its eventual drop deserves a fresh ladder. A socket
    // that opened and died immediately keeps climbing — that is the
    // accept-then-close storm the ladder exists for.
    const opened = socket.connectedAt !== 0;
    const connectedFor = opened ? Date.now() - socket.connectedAt : 0;
    // Nothing to record here: lastConnectedAt was stamped on open and by
    // every frame since, so it already names the last moment bytes crossed.
    // A half-open socket the watchdog reaps was dead for up to
    // STALE_TRAFFIC_THRESHOLD_MS before this runs, and the close time would
    // tell the user the backend was there half a minute after it was not.
    if (connectedFor >= BACKOFF_RESET_AFTER_MS && replayCompleted) {
      this.reconnectAttempt = 0;
      // A connection that proved stable retires the ladder's age with its
      // height, and the demand budget with both: the next outage is a NEW
      // one and earns its own five minutes before going dormant again. It
      // also refills the flap allowance below — proof the far side serves
      // is what distinguishes a flapping network from an accept-then-close
      // backend.
      this.ladderStartedAt = 0;
      this.lastDemandCollapseAt = 0;
      this.openFlapRetries = 0;
    } else if (opened && connectedFor < BACKOFF_RESET_AFTER_MS
        && this.openFlapRetries < OPEN_FLAP_FAST_RETRIES) {
      // The socket completed its upgrade and then died young — the shape a
      // VPN rebuild (Tailscale settling on a phone) leaves behind. The path
      // just proved it works, so the next attempt goes out at the floor
      // instead of a climbed delay. Bounded per outage run: an
      // accept-then-close storm spends the allowance and climbs as before,
      // and only a stably served connection refills it.
      this.openFlapRetries += 1;
      this.reconnectAttempt = 0;
    }
    // Outage bookkeeping: the first close opens the outage record
    // (its code names the original cause — 1006 network death vs
    // 1000/1001 graceful); later closes during the same outage are
    // failed reconnect attempts.
    if (this.unreachableSince === 0) this.unreachableSince = Date.now();
    if (this.outage === null) {
      this.outage = { startedAt: Date.now(), closeCode: ev.code, attempts: 0, preSocketAttempts: 0 };
    } else if (this.outage.closeCode === null) {
      // Opened by a pre-socket failure; this is the first socket to die.
      this.outage.closeCode = ev.code;
    }
    // Drop pending RPCs from this socket; they will not get a
    // response on this connection. The reconnect path resends a
    // replay frame, but RPCs themselves are not retried (the caller
    // sees DisconnectedError and decides whether to retry at the
    // app layer) — except the explicitly allowlisted few, which
    // failPending holds for one re-send.
    //
    // The close code, the peer's reason, and any preceding socket error
    // ride the rejection: without them every caller in the app reports
    // the same "socket closed" for a relay teardown, a backend restart,
    // and a policy close, and the first question of any triage — WHY did
    // the wire go — has no answer left in the UI or the error log.
    this.failPending(this.disconnected(this.terminal?.status ?? 'lost', 'socket closed', {
      closeCode: ev.code,
      closeReason: ev.reason,
      cause: socket.lastError ?? undefined,
      terminal: this.terminal !== null,
    }));
    if (!socket.settled) {
      this.outage.attempts += 1;
      this.attemptFailed = true;
      this.preOpenFailures += 1;
      if (this.preOpenFailures >= BOOTSTRAP_INVALIDATE_AFTER_FAILURES && this.bootstrap !== null) {
        // Consecutive attempts died before OPEN: the cached bootstrap
        // may be stale — a restarted backend mints a new credential, and
        // reconnecting with the old one is refused forever. Drop the
        // cache so the next attempt refetches; if the server is simply
        // down, the refetch fails into the same backoff it would have
        // anyway. Counter resets so the refetch happens every
        // BOOTSTRAP_INVALIDATE_AFTER_FAILURES failures, not on every
        // failure from here on.
        this.bootstrap = null;
        this.bootstrapPromise = null;
        this.preOpenFailures = 0;
      }
      // First-attempt failure: surface to the awaiter so the call
      // that triggered ensureConnected sees the error rather than
      // hanging on a Promise that never resolves.
      socket.settled = true;
      this.connectPromise = null;
      socket.reject(this.disconnected(this.terminal?.status ?? 'unreachable', 'socket closed before open', {
        closeCode: ev.code,
        closeReason: ev.reason,
        cause: socket.lastError ?? undefined,
        terminal: this.terminal !== null,
      }));
    }
    // A replay handler retireSocket notified may have closed the client.
    if (this.life.disposed) return;
    this.setReconnecting(null);
    this.scheduleReconnect();
  }

  // isRemoteSession reports whether this session would have to be handed
  // a brand-new credential to reconnect after a backend restart. Two
  // independent signals, OR'd because either one alone leaves a real
  // case uncovered:
  //
  //   - `remoteBackend`, from the last manifest the server served us
  //     (`remote` is the server's own pre-upgrade loopback verdict —
  //     internal/transport/server.go handleBootstrap). Covers a session
  //     that connected fine and then lost its backend.
  //   - a non-loopback document origin. Covers the session that NEVER
  //     connected: a bookmarked share link opened against a rebooted
  //     backend has no manifest to have learned `remote` from.
  //
  // A session tunnelled over SSH satisfies neither (both ends read as
  // loopback, exactly as `loopback.PeerAddress` sees it) and keeps the
  // ordinary retry loop — honest-but-vague beats claiming a share link
  // that may not exist.
  //
  // `remoteBackend` defaults to the latched field, which is what the
  // failure-reporting callers want ("what do we currently believe"). A
  // caller holding the manifest that produced one specific socket passes
  // its verdict instead, so a superseded late fetch cannot decide a
  // question about a different connection.
  private isRemoteSession(remoteBackend: boolean = this.remoteBackend): boolean {
    return remoteBackend || !this.probeLoopbackOrigin();
  }

  // pairingRequired reports that this page's socket would arrive at the
  // backend as an off-host peer while this browser holds no paired
  // session to name on the upgrade — which that backend refuses (spec §4
  // "Local clients"). Asked BEFORE dialing, because the refusal is an
  // unfingerprintable 404 the browser surfaces as a bare 1006: dialing
  // would buy no information and cost one doomed socket per attempt.
  //
  // The AND of the two signals isRemoteSession ORs, and each term
  // excludes a case the other admits wrongly:
  //
  //   - `remote` is the backend's own pre-upgrade loopback verdict on
  //     THIS page's peer (handleWS captures it with the same predicate),
  //     so it is the exact mirror of the rule. It alone would be wrong
  //     for a `--connect` stub page, whose manifest sets `remote` from
  //     the UPSTREAM endpoint while the page's own socket goes to the
  //     stub on this machine.
  //   - a non-loopback document origin, which is false for exactly that
  //     stub page (the stub binds loopback only) and for the embedded
  //     webview. It alone would be wrong for Tailscale Serve or a
  //     same-host proxy, where the page origin is a public name and the
  //     backend still sees a loopback peer.
  private pairingRequired(remoteBackend: boolean): boolean {
    return remoteBackend && !this.probeLoopbackOrigin() && !hasPairedSession(this.backend);
  }

  // enterCredentialDead latches the terminal state for a refused
  // credential. The backend answered and refused this session's
  // credential, and this session cannot produce another one, so every
  // further attempt is structurally doomed: retrying would be a
  // battery-burning loop against a server that will refuse each attempt
  // identically.
  private enterCredentialDead(err: BootstrapRejectedError): void {
    this.enterTerminal(
      {
        status: 'unauthorized',
        message: 'backend refused this session credential; open a new link from Agent Overflow',
        cause: err,
      },
      `wsClient: backend refused this session's credential (${err.message}); ` +
        'reconnect stopped until this browser is signed in again with a new link',
    );
  }

  // enterPairingRequired latches the other terminal state. Without a
  // cause, the manifest served, so nothing is wrong with the credential;
  // the socket is what this backend will not open for an unpaired
  // off-host device. With one, this device's saved trust for the computer
  // is unreadable (DamagedTrustError): nothing can be addressed at it
  // before it is paired again, which is also the only repair. Awaiting
  // callers are told which, since the two are one remedy but two facts.
  private enterPairingRequired(cause?: DamagedTrustError): void {
    this.enterTerminal(
      {
        status: 'pairing-required',
        message: cause?.message ?? 'this backend admits paired devices only',
        cause,
      },
      cause
        ? `wsClient: saved trust for this computer is unreadable (${cause.message}); ` +
          'reconnect stopped until it is paired again'
        : 'wsClient: this backend admits paired devices only and this browser holds ' +
          'no paired session; reconnect stopped until one is paired',
    );
  }

  // enterTerminal is the ONLY place the automatic reconnect ladder is
  // stopped.
  //
  // The latch is deliberately not self-clearing — no timer un-sets it —
  // because nothing about waiting makes a per-launch credential valid or
  // pairs a device. It clears on exactly two events, both of them
  // evidence rather than hope: a manual triggerReconnect (bounded by the
  // user's finger) and a connect attempt that gets past the condition.
  //
  // A latch of a DIFFERENT status replaces the one held, because the two
  // conditions are answered by different evidence and the newer answer is
  // the one that just came off the wire.
  //
  // Leaves any queued attempt alone: whatever settles that attempt's
  // promise is what connect-awaiting RPCs wait on, and the attempt itself
  // re-enters this path and stops there.
  private enterTerminal(latch: TerminalLatch, log: string): void {
    if (this.terminal?.status === latch.status) return;
    this.terminal = latch;
    console.warn(log);
    // Nothing is coming back, so a call waiting to be written (including
    // one queued for its transient re-send) has nothing left to wait for.
    // Release it with the refusal as its cause instead of letting it sit
    // out the RPC timeout against a ladder that will never run again.
    this.rejectUnsent(this.disconnected(latch.status, latch.message, {
      cause: latch.cause,
      terminal: true,
    }));
    this.setReconnecting(null);
  }

  // clearTerminal is the single un-latch. Both callers are
  // evidence-driven — a connect attempt that got past the condition, or
  // a user asking for one more attempt — and both want the terminal
  // message to stop immediately rather than linger until a socket opens.
  private clearTerminal(): void {
    const held = this.terminal;
    if (held === null) return;
    this.terminal = null;
    if (this.statusSnapshot.status === held.status) this.setReconnecting(null);
  }

  // setReconnecting publishes a between-connections status. The terminal
  // latch wins over anything a caller asks for, and carries no
  // nextAttemptAt — there is no next attempt to count down to.
  private setReconnecting(nextAttemptAt: number | null): void {
    if (this.terminal !== null) {
      // A terminal latch carries neither field: there is no ladder to be
      // dormant, and "last seen" is not the sentence a person needs when
      // the answer is "sign in again".
      this.setStatus({ status: this.terminal.status, nextAttemptAt: null });
      return;
    }
    // Dormancy is derived here rather than passed in, so the several
    // callers that publish "attempt in flight" (`fire`, `clearTerminal`)
    // cannot drop it — a banner that flipped out of the dormant sentence
    // for the second a probe takes and back again would be the only
    // flicker on an otherwise still screen.
    this.setStatus({
      status: 'reconnecting',
      nextAttemptAt,
      dormant: this.isDormant(),
      lastConnectedAt: this.lastConnectedAt === 0 ? null : this.lastConnectedAt,
    });
  }

  // isDormant answers whether the ladder has been failing long enough to
  // drop to the slow cadence. A ladder that has not started is never
  // dormant, which is what makes the connected and first-failure states
  // ordinary.
  private isDormant(): boolean {
    if (this.ladderStartedAt === 0) return false;
    return Date.now() - this.ladderStartedAt >= DORMANT_AFTER_MS;
  }

  // collapseBackoffForDemand is passive demand: an RPC from a background
  // loader, a pane remounting its subscription. Demand still probes
  // immediately, which is the contract; what is bounded is how often
  // demand gets to be the reason for a dial.
  //
  // The bound has to run on demand's own clock. Floored against the last
  // ATTEMPT instead, a poll that arrives just after a ladder dial reads a
  // long-expired floor and collapses the next rung too, and the rung
  // after that, so a caller polling every few seconds paces the ladder
  // rather than the other way round: the height the ladder climbed
  // delays nothing and every poll costs a dial and a console line.
  // Measured from the last collapse, a sustained poll buys at most one
  // extra dial per rung. The first demand after a quiet stretch still
  // connects at once, because no collapse preceded it, which is what a
  // pane the user just opened and a call they just made both are.
  //
  // The attempt floor stays as the near-simultaneity guard: two dials
  // never sit closer together than the ladder's own first rung.
  //
  // A person acting takes wakeReconnectLadder instead, which resets the
  // ladder and is not floored at all.
  private collapseBackoffForDemand(): void {
    const queued = this.queuedAttempt;
    if (queued === null) return;
    const now = Date.now();
    if (now - this.lastAttemptStartedAt < RECONNECT_INITIAL_MS) return;
    if (now - this.lastDemandCollapseAt < queued.demandFloorMs) return;
    this.lastDemandCollapseAt = now;
    queued.fire();
  }

  // wakeReconnectLadder is the shared body of every DEMAND path that
  // deserves a fresh ladder: true page thaw (`resume` / BFCache `pageshow`),
  // connectivity returning (`online`), the banner's Retry, or the native app
  // coming back to the foreground. The ladder's accumulated pessimism (its
  // height, its age, and the budget passive demand has spent) is discarded
  // and the queued attempt runs now.
  //
  // Deliberately NOT what an RPC does: an RPC collapses the wait without
  // resetting anything, so a background poll cannot talk a genuinely
  // unreachable backend out of its dormancy.
  private wakeReconnectLadder(opts: { forceProbe?: boolean } = {}): void {
    this.attemptFailed = false;
    this.reconnectAttempt = 0;
    this.ladderStartedAt = 0;
    this.lastDemandCollapseAt = 0;
    this.pendingSleepWake = false;
    if (this.sleepWatchLastTickAt !== 0) {
      this.sleepWatchLastTickAt = Date.now();
    }
    if (opts.forceProbe !== false) {
      this.nextBootstrapForced = true;
    }
    if (this.queuedAttempt === null) return;
    this.queuedAttempt.fire();
  }

  // scheduleReconnect waits an exponentially-backoff'd delay and then
  // attempts a new connection. The next ensureConnected call (from a
  // queued RPC or a fresh subscribe) sees the in-flight connectPromise
  // and waits on it.
  private scheduleReconnect(): void {
    if (this.life.disposed) return;
    if (this.terminal !== null) {
      // Terminal (see enterTerminal): no timer, no ladder, no countdown
      // — just the state that says what the user has to do.
      this.setReconnecting(null);
      return;
    }
    if (this.queuedAttempt !== null) {
      // A reconnect is already queued — let it run; doubling up would
      // drop the pending close-handler attempt and risk synchronising
      // multiple reconnects on a flaky socket.
      return;
    }
    if (this.connectPromise !== null) {
      // An attempt is already in flight — its settlement owns the next
      // step (every failure path nulls connectPromise before it
      // reschedules, and success makes this schedule moot). Reached when
      // a dying socket's close event lands during the pre-socket stage of
      // a fresh connect: queuing beside that attempt would dial a second
      // socket.
      return;
    }
    if (this.consumeSleepGap()) {
      if (documentHidden() || this.lease === 'background') {
        this.pendingSleepWake = true;
      } else {
        this.attemptFailed = false;
        this.reconnectAttempt = 0;
        this.ladderStartedAt = 0;
        this.lastDemandCollapseAt = 0;
        this.nextBootstrapForced = true;
      }
    }
    const attempt = this.reconnectAttempt;
    this.reconnectAttempt = attempt + 1;
    if (this.ladderStartedAt === 0) this.ladderStartedAt = Date.now();
    const dormant = this.isDormant();
    let delay: number;
    // The rung's un-jittered delay, carried as the minimum gap between two
    // demand collapses. Un-jittered because jitter exists to spread dials
    // across clients; a poll that happens to land in a short draw must not
    // get to dial faster than the ladder's chosen cadence.
    let demandFloorMs: number;
    if (dormant) {
      // Flat cadence plus spread. No exponential growth past here — see
      // DORMANT_PROBE_MS.
      delay = DORMANT_PROBE_MS + Math.floor(Math.random() * DORMANT_PROBE_JITTER_MS);
      demandFloorMs = DORMANT_PROBE_MS;
    } else {
      const cap = this.remoteBackend ? RECONNECT_MAX_REMOTE_MS : RECONNECT_MAX_LOCAL_MS;
      const base = Math.min(RECONNECT_INITIAL_MS * 2 ** attempt, cap);
      // Full jitter — picked uniformly in [0, base], never below the floor.
      delay = Math.max(RECONNECT_FLOOR_MS, Math.floor(Math.random() * base));
      demandFloorMs = base;
    }
    // A dormant client whose whole app is BACKGROUNDED probes nothing at
    // all. The lease is the native pause/resume of the entire client
    // (setLease), so there is no surface to keep current and no person to
    // keep it current for; waking a phone's radio every five minutes to
    // find out is the cost with none of the benefit. It costs nothing to
    // recover from: coming back to the foreground probes immediately.
    const armed = !(dormant && this.lease === 'background');
    const nextAttemptAt = armed ? Date.now() + delay : null;
    this.setReconnecting(nextAttemptAt);
    // Switch to "in-flight attempt" when it fires — clear nextAttemptAt so
    // the UI stops counting down while the connect promise resolves.
    // Queued either way, so demand still has something to fire and the
    // promise still has an owner; only the timers are left unarmed.
    this.queueAttempt(delay, demandFloorMs, () => this.setReconnecting(null), armed);
  }

  // queueAttempt queues the next connect attempt `delay` from now and makes
  // it `connectPromise`. The attempt body is shared between the timer and
  // queuedAttempt.fire so early demand (an RPC, a page resume, the Retry
  // button) runs THIS scheduled attempt — settling this same promise for
  // anyone already awaiting connectPromise — rather than racing a second
  // connect against it. `beforeAttempt` publishes the in-flight status.
  private queueAttempt(delay: number, demandFloorMs: number, beforeAttempt: () => void, armed = true): void {
    const scheduledFor = Date.now() + delay;
    const life = this.life.child();
    const promise = new Promise<void>((resolve, reject) => {
      const fire = (): void => {
        this.queuedAttempt = null;
        life.dispose();
        if (this.life.disposed) {
          reject(this.disconnected('closed', 'client closed', { terminal: true }));
          return;
        }
        if (this.consumeSleepGap() || Date.now() - scheduledFor >= SLEEP_GAP_THRESHOLD_MS) {
          if (documentHidden() || this.lease === 'background') {
            this.pendingSleepWake = true;
          } else {
            this.attemptFailed = false;
            this.reconnectAttempt = 0;
            this.ladderStartedAt = 0;
            this.lastDemandCollapseAt = 0;
            this.nextBootstrapForced = true;
          }
        }
        beforeAttempt();
        this.connect().then(resolve, reject);
      };
      this.queuedAttempt = { life, fire, demandFloorMs, scheduledFor };
      if (this.sleepWatchLastTickAt === 0) this.sleepWatchLastTickAt = Date.now();
      if (!armed) return;
      life.timeout(fire, delay);
      life.interval(() => this.sampleSleepGap(), SLEEP_WATCH_INTERVAL_MS);
    });
    this.connectPromise = promise;
    // A passive close leaves nobody awaiting this attempt; the connect
    // path reports its failure through status and the outage record.
    void ignoreRejection(promise, 'owner-reports');
  }

  // enterStarting publishes a starting backend's report and queues the next
  // ask. The backend answered, so this is neither an outage rung nor a
  // preparation failure: the ladder resets instead of climbing and never
  // ages toward dormancy, and the status stays 'starting' while each ask is
  // in flight. A boot that spends minutes migrating connects within
  // STARTING_POLL_MS of becoming ready. The queued attempt is the ordinary
  // one, so demand fires it early exactly as it would a backoff rung.
  private enterStarting(progress: StartupProgress): void {
    if (this.life.disposed) return;
    this.attemptFailed = false;
    this.unreachableSince = 0;
    this.reconnectAttempt = 0;
    this.ladderStartedAt = 0;
    this.setStatus({
      status: 'starting',
      nextAttemptAt: null,
      lastConnectedAt: this.lastConnectedAt === 0 ? null : this.lastConnectedAt,
      startup: transportStartup(progress),
    });
    if (this.queuedAttempt !== null || this.connectPromise !== null) return;
    this.queueAttempt(STARTING_POLL_MS, STARTING_POLL_MS, () => {});
  }

  // getBootstrap caches the manifest fetch so a reconnect doesn't re-hit
  // /bootstrap.json on every attempt. The cache is NOT permanent, and
  // must not be: the credential is bound to one server launch, so a client
  // that keeps replaying a cached manifest at a restarted backend never
  // learns it has been refused. handleSocketClose drops the cache every
  // BOOTSTRAP_INVALIDATE_AFTER_FAILURES consecutive pre-open failures,
  // which is what turns a doomed reconnect loop into the observable
  // refusal that latches the terminal state. A rejected fetch is not
  // cached either: nulling the promise on rejection lets the next
  // reconnect retry instead of permanently re-throwing the cached error.
  private getBootstrap(): Promise<Bootstrap> {
    const probe = this.nextBootstrapForced;
    this.nextBootstrapForced = false;
    if (this.bootstrap) return Promise.resolve(this.bootstrap);
    if (!this.bootstrapPromise) {
      const p = this.fetchBootstrap(probe ? { probe: true } : undefined).then((b) => {
        // Only a still-current fetch may populate the cache: the close
        // handler nulls bootstrapPromise mid-flight when it invalidates
        // the cache, and a superseded fetch landing late must not
        // overwrite the newer fetch's result (or flip remoteBackend).
        if (this.bootstrapPromise === p) {
          this.bootstrap = b;
          this.remoteBackend = b.remote === true;
        }
        return b;
      });
      // Null the cached promise on rejection so the next call retries.
      // Without this, a cached transient 5xx on /bootstrap.json would fail
      // every subsequent connect attempt.
      p.catch(() => {
        if (this.bootstrapPromise === p) this.bootstrapPromise = null;
      });
      this.bootstrapPromise = p;
    }
    return this.bootstrapPromise;
  }

  // flushRPCs writes queued RPC frames, oldest first, while the socket is
  // open and a wire slot is free. A frame that waits keeps its place; the
  // next settle of a written call or the next open writes it.
  private flushRPCs(): void {
    if (this.flushingRPCs || this.readySocket() === null) return;
    this.flushingRPCs = true;
    try {
      // Rechecked per frame: a send can close the socket synchronously.
      while (this.readySocket() !== null) {
        const frame = this.pending.nextForWire();
        if (frame === undefined) break;
        if (this.protocolMismatch !== null && !this.rpcAllowedUnderMismatch(frame)) {
          this.pending.claim(frame.id)?.reject(this.protocolMismatchError(this.protocolMismatch));
          continue;
        }
        this.sendFrame(frame);
      }
    } finally {
      this.flushingRPCs = false;
    }
  }

  // sendFrame is the only path that writes to the socket. Marshals to
  // JSON, refuses frames whose serialized UTF-8 size exceeds the server's
  // inbound read limit (failing only that RPC so the shared socket stays
  // open), and writes; a synchronous send failure immediately fails the
  // matching pending RPC so the caller doesn't block on the RPC timeout.
  // RPC frames arrive only from flushRPCs, which checked the socket.
  private sendFrame(frame: WireFrame): void {
    // Without an open socket the frame is dropped silently.
    const socket = this.openSocket();
    if (socket === null) return;
    let payload: string;
    try {
      payload = JSON.stringify(frame);
    } catch (err) {
      console.warn('wsClient: serialize failed', err);
      if (frame.type === 'rpc') {
        this.pending.claim(frame.id)?.reject(new TransportError('bad_params', 'failed to serialize RPC frame'));
      }
      return;
    }
    // Every UTF-16 code unit encodes to at most 3 UTF-8 bytes (surrogate pairs
    // use 2 code units for 4 bytes), so only run TextEncoder when the fast
    // upper bound can cross maxOutboundFrameBytes.
    const byteLength = payload.length * 3 <= this.maxOutboundFrameBytes
      ? payload.length
      : utf8.encode(payload).byteLength;
    if (byteLength > this.maxOutboundFrameBytes) {
      if (frame.type === 'rpc') {
        this.pending.claim(frame.id)?.reject(new TransportError(
          'frame_too_large',
          `outbound frame ${byteLength} bytes exceeds cap ${this.maxOutboundFrameBytes} (rpc=${frame.id})`,
        ));
      } else {
        console.warn(`wsClient: dropping oversized outbound ${frame.type} frame (${byteLength} bytes > ${this.maxOutboundFrameBytes})`);
      }
      return;
    }
    try {
      socket.ws.send(payload);
    } catch (err) {
      console.warn('wsClient: send failed', err);
      // Recovery path: a thrown send means the socket already closed
      // underneath us. The close handler will fail-pending eventually,
      // but failing this RPC now lets the caller see the error before
      // the timeout expires.
      if (frame.type === 'rpc') {
        this.pending.claim(frame.id)?.reject(this.disconnected('lost', 'send failed', { cause: err }));
      }
    }
  }

  // A liveness refusal is evidence that this socket cannot serve work, even
  // when its heartbeat is fresh. Recovery belongs to this backend's client.
  private recoverSession(reason?: string): void {
    this.bootstrap = null;
    this.bootstrapPromise = null;
    const message = presentAuthReason(reason).title;
    this.diagnosticsSink?.('transport: session refused; reconnecting', reason);
    this.forceReconnect(message);
  }

  // handleFrame routes a parsed server frame. RPC responses are matched
  // by id; event pushes fan out to subscribers; batch frames iterate
  // their event array through the same per-event path.
  //
  // FORWARD TOLERANCE (docs/specs/remote-access.md §9): an unknown frame
  // type is ignored and counted, never thrown on and never logged per
  // frame. The swap window — an old bundle live against a just-updated
  // backend for minutes — is a normal operating state, not a fault, so
  // a client of this generation must run correctly against the next
  // one's wire. Unknown FIELDS need no handling at all: nothing here
  // enumerates a frame's properties.
  private handleFrame(socket: ActiveSocket, frame: ServerFrame, wireChars: number): void {
    if (socket.replayBuffer && (
      (frame.type === 'event' && typeof frame.channel === 'string' && this.eventAllowedUnderMismatch(frame.channel) && this.shouldBufferReplayChannel(frame.channel))
      || (frame.type === 'batch' && Array.isArray(frame.events)
        && frame.events.some((event) => typeof event?.channel === 'string' && this.eventAllowedUnderMismatch(event.channel) && this.shouldBufferReplayChannel(event.channel)))
    )) socket.replayBuffer.addFrameSize(wireChars);
    if (frame.type === 'ping') {
      // Server keepalive heartbeat or ordered delivery-boundary echo.
      // The message listener already refreshed lastFrameAt.
      const probe = socket.deliveryProbe;
      if (probe !== null && typeof frame.id === 'string' && frame.id === probe.id) {
        probe.resolve();
        this.notifyInboundProgress();
      }
      return;
    }
    if (frame.type === 'hello') {
      this.notifyInboundProgress();
      this.applyHello(socket, frame);
      return;
    }
    if (frame.type === 'session-ended') {
      if (frame.error?.code !== 'auth_failed') {
        this.noteUnknownInput('invalid-session-ended');
        return;
      }
      this.recoverSession(frame.error.reason);
      return;
    }
    if (frame.type === 'rpc') {
      this.notifyInboundProgress();
      const call = this.pending.claim(frame.id);
      if (!call) return;
      if (frame.error) {
        call.reject(transportErrorFromFrame(frame.error, this.backend));
        return;
      }
      call.resolve(frame.result);
      return;
    }
    if (frame.type === 'event') {
      if (this.isProgressEventEntry(frame)) this.notifyInboundProgress();
      this.receiveEventEntry(socket, frame);
      return;
    }
    if (frame.type === 'batch') {
      // A batch whose `events` is absent or not an array would throw on
      // iteration, and the throw would abandon the rest of the frame —
      // dispatching a prefix and losing the remainder is worse than
      // dropping the whole thing, because the seq cursor then lies.
      if (!Array.isArray(frame.events)) {
        this.noteUnknownInput('batch-without-events');
        return;
      }
      if (frame.events.some((evt) => this.isProgressEventEntry(evt))) {
        this.notifyInboundProgress();
      }
      for (const evt of frame.events) {
        this.receiveEventEntry(socket, evt);
      }
      return;
    }
    if (frame.type === 'replay') {
      this.notifyInboundProgress();
      if (!socket.handshakeDone || this.protocolMismatch?.compatibility === 'self-outdated') return;
      const buffered = socket.replayBuffer;
      socket.replayBuffer = null;
      this.drainingReplay = true;
      try {
        buffered?.drain(
          (event) => this.handleEventEntry(event),
          (heads) => {
            const channels = new Set([...this.lastSeqByChannel.keys(), ...this.subscribers.keys(), ...heads.keys()]);
            channels.delete(TRANSPORT_GAP_CHANNEL);
            for (const channel of channels) {
              const seq = heads.get(channel) ?? this.lastSeqByChannel.get(channel)?.seq ?? 0;
              this.recordChannelSeq(channel, seq);
              this.emitGap({ channel, seq });
            }
          },
        );
      } finally {
        // A subscriber that throws is already caught per handler, but the
        // recover callback and the buffer itself are not, and a flag left
        // set would mark every later live frame as replayed.
        this.drainingReplay = false;
      }
      // Start authoritative restart snapshots after the old buffered events
      // have been applied. Otherwise a fast snapshot can be overwritten by
      // the replay it was meant to reconcile. A channel the drain already
      // gapped (explicit marker or overflow) has left the set.
      for (const channel of this.restartRecoveryChannels) this.emitGap({ channel, seq: 0 });
      this.publishReplay('complete');
      return;
    }
    // A frame type this build has never heard of. Expected, not
    // exceptional: see the forward-tolerance note above.
    //
    // The cast is the point rather than a workaround: ServerFrame
    // enumerates the types THIS build knows, so the compiler narrows to
    // `never` here and would happily let the branch read nothing. The
    // whole reason the branch exists is that the runtime wire is not
    // limited to what the type declares.
    this.noteUnknownInput((frame as { type: string }).type);
  }

  private receiveEventEntry(socket: ActiveSocket, event: Omit<ServerEventFrame, 'type'>): void {
    if (!event || typeof event !== 'object' || typeof event.channel !== 'string') {
      this.noteUnknownInput('event-shape');
      return;
    }
    if (!socket.handshakeDone || !this.eventAllowedUnderMismatch(event.channel)) {
      return;
    }
    if (!Number.isSafeInteger(event.seq) || event.seq < 0) {
      this.noteUnknownInput('event-shape');
      return;
    }
    if (socket.replayBuffer && this.shouldBufferReplayChannel(event.channel)) {
      socket.replayBuffer.push(event);
    } else {
      this.handleEventEntry(event);
    }
  }

  private shouldBufferReplayChannel(channel: unknown): boolean {
    return this.connectionEpoch > 1 || channel === NOTIFICATION_ACTIVATED_CHANNEL;
  }

  // noteUnknownInput records one piece of wire input this build cannot
  // address, and is the ONLY reaction to it.
  //
  // Counted, so the condition is observable and a future-dialect test can
  // assert on it. Rate-limited to one console line per distinct kind, at
  // debug level, because the alternative — a line per frame — turns a
  // routine version skew into console spam that buries whatever else was
  // going wrong. Never `error`: an unknown frame from a newer backend is
  // the wire working as designed, and routing it to the always-on error
  // log would fill that log with non-faults.
  private noteUnknownInput(kind: string): void {
    this.unknownInputTotal += 1;
    const label = clampString(kind, UNKNOWN_KIND_LABEL_MAX);
    const seen = this.unknownInputKinds.get(label);
    if (seen !== undefined) {
      this.unknownInputKinds.set(label, seen + 1);
      return;
    }
    // Bounded: a peer that names a new type on every frame must not be
    // able to grow this map without limit. Past the cap the total still
    // counts, only the per-kind breakdown stops.
    if (this.unknownInputKinds.size >= MAX_TRACKED_UNKNOWN_KINDS) return;
    this.unknownInputKinds.set(label, 1);
    console.debug(`wsClient: ignoring unrecognized wire input (${label})`);
  }

  /** Tally of wire input this build could not address, by kind. Read by
   *  the future-dialect tests; a running client's counters are also the
   *  quickest way to tell "skewed against a newer backend" from "broken". */
  getUnknownInputStats(): { total: number; kinds: Record<string, number> } {
    return {
      total: this.unknownInputTotal,
      kinds: Object.fromEntries(this.unknownInputKinds),
    };
  }

  // applyHello records the connection's opening frame and publishes it.
  //
  // Every field is validated rather than trusted: this is remote input,
  // and a future backend may send shapes this build has never seen. A
  // malformed field falls back to its neutral value instead of rejecting
  // the frame, because a hello we half-understand is still worth more
  // than none — and refusing it would make an additive server-side change
  // look like a backend with no capabilities at all. Unknown FIELDS are
  // ignored for free: nothing here enumerates the object.
  private applyHello(socket: ActiveSocket, frame: ServerHelloFrame): void {
    const launchId = typeof frame.launchId === 'string' ? frame.launchId : '';
    const capabilities = Array.isArray(frame.capabilities)
      ? frame.capabilities.filter((c): c is string => typeof c === 'string')
      : [];
    const serverTimeMs = Number.isFinite(frame.serverTimeMs) ? frame.serverTimeMs : 0;
    const next: TransportHello = {
      launchId,
      protocolVersion: Number.isFinite(frame.protocolVersion) ? frame.protocolVersion : 0,
      capabilities,
      backendId: typeof frame.backendId === 'string' ? frame.backendId : '',
      backendName: typeof frame.backendName === 'string' ? frame.backendName : '',
      serverTimeMs,
      clockSkewMs: serverTimeMs === 0 ? 0 : serverTimeMs - Date.now(),
      bundleId: typeof frame.bundleId === 'string' ? frame.bundleId : '',
      bundleVersion: typeof frame.bundleVersion === 'string' ? frame.bundleVersion : '',
      // A floor is a whole number of builds. Anything else is a backend
      // this build cannot read, and 0 — "no floor" — is the neutral
      // value that lets the shell decide on the id alone.
      minShellBuild: Number.isSafeInteger(frame.minShellBuild) ? Number(frame.minShellBuild) : 0,
      shellBuild: Number.isSafeInteger(frame.shellBuild) ? Number(frame.shellBuild) : 0,
      bootFailures: parseBootFailures(frame.bootFailures),
      routes: mergeComputerRoutes([], frame.routes),
    };
    const nextMismatch = protocolMismatchFromHello(next);
    this.protocolMismatch = nextMismatch;

    // Bootstrap can remain cached across healthy reconnects. Only the socket's
    // own hello proves which process owns its sequence numbers. Reset before
    // sending the replay request so a restarted server never sees stale cursors
    // from its predecessor.
    if (launchId !== '' && this.replayLaunchId !== '' && launchId !== this.replayLaunchId) {
      this.restartRecoveryChannels.clear();
      for (const [channel, cursor] of this.lastSeqByChannel) {
        cursor.seq = 0;
        this.restartRecoveryChannels.add(channel);
      }
    }
    if (launchId !== '') this.replayLaunchId = launchId;

    // Publish the hello snapshot before completeHandshake flips status to
    // 'connected' so status subscribers (e.g. computerHydration) observe the
    // current hello and protocol mismatch verdict immediately.
    const previous = this.helloSnapshot;
    this.helloSnapshot = next;
    if (previous === null || !sameHello(previous, next)) {
      for (const handler of Array.from(this.helloHandlers)) {
        try {
          handler(next);
        } catch (err) {
          console.warn('wsClient: hello handler threw', err);
        }
      }
    }
    if (this.life.disposed || socket.life.disposed) return;

    if (!socket.handshakeDone) {
      this.completeHandshake(socket, nextMismatch);
    } else if (nextMismatch !== null) {
      const err = this.protocolMismatchError(nextMismatch);
      for (const call of this.pending.claimQueued((queued) => !this.rpcAllowedUnderMismatch(queued))) {
        call.reject(err);
      }
    }
    if (this.life.disposed || socket.life.disposed) return;

    // Seed quiet channels after completeHandshake sent the connection's replay
    // request so connection 1 still sends an empty cursor map, and never seed
    // non-bridge channels from a mismatched backend.
    const baseline = frame.replayBaseline;
    if (baseline && typeof baseline === 'object' && !Array.isArray(baseline)) {
      let examined = 0;
      for (const channel in baseline) {
        if (++examined > MAX_TRACKED_REPLAY_CHANNELS) break;
        if (!Object.hasOwn(baseline, channel)
          || !this.eventAllowedUnderMismatch(channel)
          || channel === NOTIFICATION_ACTIVATED_CHANNEL
          || this.lastSeqByChannel.has(channel)
          || this.lastSeqByChannel.size >= MAX_TRACKED_REPLAY_CHANNELS) continue;
        const seq = baseline[channel];
        if (channel.length > 0 && Number.isSafeInteger(seq) && seq >= 0) {
          this.recordChannelSeq(channel, seq);
        }
      }
    }
  }

  // handleEventEntry processes a single event entry — used by both
  // the regular event path and the batch iteration path.
  //
  // receiveEventEntry validates before buffering. Everything below writes
  // into `lastSeqByChannel`, and that map is echoed back to the server as
  // the replay cursor on the next reconnect: an entry keyed `undefined`
  // with a NaN seq serializes as `{"undefined": null}`, which the server
  // decodes into map[string]uint64, fails, and answers `bad_params` — so
  // one mis-shaped event from a newer backend would cost the client its
  // entire gap-recovery handshake, silently, from then on. Validate at
  // ingest and the cursor map can only ever hold real values.
  //
  // An event on a channel nobody subscribes to needs no check: dispatch
  // is subscriber-keyed, so an unrecognized channel reaches no handler
  // by construction. That is the steady state today, not an anomaly, and
  // counting it would fire constantly.
  private handleEventEntry(evt: {
    channel: string;
    seq: number;
    data: unknown;
    gap?: boolean;
    gapThreads?: string[];
    watermark?: boolean;
  }): void {
    if (evt.watermark === true) {
      // A watermark carries no data. It says every frame up to its seq on
      // this channel that this connection may receive has already been
      // sent, and the rest were withheld by the watch set or the lease. The
      // server sends one every WatermarkEvery while it withholds frames, so
      // the cursor the next reconnect sends stays inside the replay ring's
      // age limit and replays instead of gapping. Forward only: a frame
      // that arrived first may already have moved the cursor past it. It is
      // not an event and reports no loss, so nothing is dispatched.
      const cursor = this.lastSeqByChannel.get(evt.channel);
      if (cursor === undefined || evt.seq > cursor.seq) this.recordChannelSeq(evt.channel, evt.seq);
      return;
    }
    if (evt.gap === true) {
      // A gap marker is a resync instruction, not a data event, so it
      // is honoured BEFORE the dedup check and its seq is adopted in
      // both directions. The server emits one with a seq BELOW our
      // cursor when our cursor sits above its head — a sequence space
      // that isn't ours, i.e. the backend restarted underneath us (see
      // internal/transport/AGENTS.md § Wire frames). Dropping it as a
      // duplicate would strand the cursor above the new head and
      // silently discard every live event on that channel forever.
      this.recordChannelSeq(evt.channel, evt.seq);
      console.warn(
        `wsClient: event gap on ${clampString(evt.channel)} (seq ${evt.seq})`,
      );
      this.diagnosticsSink?.(
        'transport: event gap marker received',
        `${clampString(evt.channel)} seq ${evt.seq}`,
      );
      this.emitGap(this.gapEvent(evt));
      // Standalone gap markers (replayGapMarker / flushGapMarkers) omit data,
      // so `data: null` on a gap frame with seq > 0 on a nullable channel is
      // unambiguously a piggybacked emission.
      if (
        evt.data !== undefined
        && (
          evt.data !== null
          || (evt.seq > 0 && isNullablePayloadEventChannel(evt.channel))
        )
      ) {
        this.dispatchToSubscribers(evt.channel, evt.data, evt.seq);
      }
      return;
    }
    const cursor = this.lastSeqByChannel.get(evt.channel);
    if (cursor !== undefined && evt.seq <= cursor.seq) return;
    if (
      cursor !== undefined
      && cursor.epoch === this.connectionEpoch
      && evt.seq > cursor.seq + 1
      // …unless the server is deliberately withholding this channel's
      // frames for threads, or subagent scopes, we did not name. A
      // withheld frame still spent
      // its channel's seq, so on a narrowed channel a forward skip is the
      // NORMAL case and means nothing was lost — reading it as a drop would
      // fire a full resync for every frame addressed to another thread.
      // Both halves of the condition matter: the exemption applies only to
      // channels the backend actually narrows, and only once this
      // connection has armed a filter. Explicit `gap:true` markers are
      // untouched; they are handled above, before this heuristic runs.
      && !(this.watch !== null && isEntityFilteredChannel(evt.channel))
    ) {
      // Forward skip inside one connection: the events between the two
      // seqs existed and never reached us, because the server's fanout
      // drops non-blockingly when a subscriber's buffer fills
      // (internal/transport/eventbus.go Subscriber.deliver). Nothing
      // else will announce it — the explicit `gap:true` marker only
      // covers the reconnect-replay path — so for an edge-triggered
      // channel (one frame per state change) this is the ONLY signal
      // that every consumer of that entity is now stale.
      //
      // The carried event is real data and still dispatches below: this
      // reports what came before it, not what it is.
      console.warn(
        `wsClient: dropped ${evt.seq - cursor.seq - 1} event(s) on `
          + `${clampString(evt.channel)} (seq ${cursor.seq} -> ${evt.seq})`,
      );
      this.diagnosticsSink?.(
        'transport: dropped events detected by seq skip',
        `${clampString(evt.channel)} seq ${cursor.seq} -> ${evt.seq}`,
      );
      this.emitGap({ channel: evt.channel, seq: evt.seq });
    }
    this.recordChannelSeq(evt.channel, evt.seq);
    this.dispatchToSubscribers(evt.channel, evt.data, evt.seq);
  }

  // emitGap is the only producer of transport:gap. An unattributed gap
  // resyncs the whole channel, so it also satisfies that channel's pending
  // restart recovery. A thread-attributed gap recovers only the named
  // threads and leaves the restart gap pending.
  private emitGap(gap: TransportGap): void {
    if (gap.threads === undefined) this.restartRecoveryChannels.delete(gap.channel);
    this.dispatchToSubscribers(TRANSPORT_GAP_CHANNEL, gap);
  }

  // The gap event a server marker becomes. The marker's thread list is
  // kept only when well formed; a malformed one is reported and dropped,
  // which leaves an unattributed gap whose recovery covers every thread.
  private gapEvent(evt: { channel: string; seq: number; gapThreads?: unknown }): TransportGap {
    const threads = evt.gapThreads;
    if (threads === undefined) return { channel: evt.channel, seq: evt.seq };
    if (!Array.isArray(threads) || threads.length === 0 || threads.length > MAX_WATCH_THREADS
      || !threads.every((id) => typeof id === 'string' && id !== '' && id.length <= MAX_WATCH_THREAD_ID_LENGTH)) {
      this.noteUnknownInput('gap-threads');
      return { channel: evt.channel, seq: evt.seq };
    }
    return { channel: evt.channel, seq: evt.seq, threads };
  }

  // recordChannelSeq updates the per-channel last-seen seq and evicts
  // the oldest entry once the cap is reached. Map iteration order in
  // V8/modern engines is insertion order, so the first entry yielded by
  // .keys() is the oldest — that's what we evict.
  private recordChannelSeq(channel: string, seq: number): void {
    const cursor = this.lastSeqByChannel.get(channel);
    if (cursor !== undefined) {
      cursor.seq = seq;
      cursor.epoch = this.connectionEpoch;
      // Re-insert so the entry moves to the tail and stays "fresh"
      // rather than aging out on the next overflow — but skip the
      // delete/re-insert when the entry already sits at the tail,
      // which is the dominant streaming pattern (back-to-back events
      // on one channel). A plain .set() on an existing key keeps its
      // position, so the LRU order is preserved exactly.
      if (channel !== this.lastSeqTailChannel) {
        this.lastSeqByChannel.delete(channel);
        this.lastSeqByChannel.set(channel, cursor);
      }
    } else {
      if (this.lastSeqByChannel.size >= MAX_TRACKED_REPLAY_CHANNELS) {
        const oldest = this.lastSeqByChannel.keys().next().value;
        if (typeof oldest === 'string') {
          this.lastSeqByChannel.delete(oldest);
        }
      }
      this.lastSeqByChannel.set(channel, { seq, epoch: this.connectionEpoch });
    }
    this.lastSeqTailChannel = channel;
    if (channel === NOTIFICATION_ACTIVATED_CHANNEL && this.notificationCheckpointScope !== null) {
      storeNotificationActivationSeq(this.notificationCheckpointScope, seq);
    }
  }

  private dispatchToSubscribers(channel: string, data: unknown, sequence?: number): void {
    const set = this.subscribers.get(channel);
    if (!set || set.size === 0) return;
    // Read once per fanout rather than per handler: the drain is synchronous
    // inside handleFrame's replay branch, so every dispatch it causes is
    // replay and nothing else can interleave.
    const replayed = this.drainingReplay;
    // Copy so a handler that unsubscribes mid-iteration doesn't perturb
    // the loop — into a reused module-level scratch rather than a fresh
    // `[...set]` per event, since a streaming drain dispatches here for
    // every event. The scratch is safe because dispatch is only ever
    // driven by WS onmessage (handleFrame/handleEventEntry), so no
    // handler can synchronously re-enter the fanout; the nested-use
    // fallback below keeps a future nested dispatch correct instead of
    // silently corrupting the shared array.
    const usingScratch = !fanoutScratchInUse;
    const handlers = usingScratch ? fanoutScratch : [...set];
    if (usingScratch) {
      fanoutScratchInUse = true;
      for (const handler of set) handlers.push(handler);
    }
    try {
      for (const handler of handlers) {
        // Re-check membership: a prior handler in this fanout may have
        // unsubscribed `handler`, in which case skipping it preserves the
        // documented unsubscribe contract — once unsubscribed, no further
        // events on this channel. (Handlers added mid-fanout are absent
        // from the copy and correctly wait for the next event.)
        if (!set.has(handler)) continue;
        try {
          handler(data, sequence, replayed);
        } catch (err) {
          console.warn(`wsClient: subscriber on ${clampString(channel)} threw`, err);
          this.diagnosticsSink?.(
            'transport: event subscriber threw',
            `${clampString(channel)}\n${err instanceof Error ? (err.stack ?? err.message) : String(err)}`,
          );
        }
      }
    } finally {
      if (usingScratch) {
        // Truncate so the scratch doesn't pin unsubscribed handlers
        // (and their closed-pane closures) until the next dispatch.
        fanoutScratch.length = 0;
        fanoutScratchInUse = false;
      }
    }
  }

  // setStatus updates the snapshot and notifies subscribers. Snapshots
  // are compared by shallow equality so a redundant transition (e.g.
  // 'reconnecting' → 'reconnecting' with the same timer) doesn't spam
  // the handler. Mutating handlers can race during fanout — we copy
  // before iterating to avoid the race.
  private setStatus(next: TransportStatusSnapshot): void {
    const current = this.statusSnapshot;
    if (
      next.status === current.status
      && (next.checkingConnection ?? false) === (current.checkingConnection ?? false)
      && next.nextAttemptAt === current.nextAttemptAt
      // Optional status fields are normalized so the dedupe
      // normalizes rather than comparing an absent value against an
      // explicit one and republishing an identical snapshot.
      && (next.dormant ?? false) === (current.dormant ?? false)
      && (next.lastConnectedAt ?? null) === (current.lastConnectedAt ?? null)
      && sameTransportStartup(next.startup, current.startup)
    ) return;
    this.statusSnapshot = next;
    if (this.statusHandlers.size === 0) return;
    for (const handler of Array.from(this.statusHandlers)) {
      try {
        handler(next);
      } catch (err) {
        console.warn('wsClient: status handler threw', err);
      }
    }
  }

  // failPending settles every outstanding RPC with one preserved cause.
  //
  // The exception is the allowlisted few (RetryOnTransientCloseEntry):
  // on a NON-terminal close they keep their Pending entry and their
  // running timeout, and their frame moves from `retry` to the queue for
  // one re-send on the next open. A terminal failure, or a closed client,
  // rejects them like everything else: there is no next open to wait
  // for. A call that already used its re-send is rejected too, so it gets
  // at most one; a call never written has not used it. Nothing is written
  // here: the slots are released first, so no claim below starts a flush.
  // The queue flushes on the next open.
  //
  // One error instance is shared across the drained set on purpose: the
  // cause genuinely IS shared (one socket died), and minting N copies of
  // it would allocate per in-flight call at exactly the moment the app
  // is already doing reconnect work.
  //
  // One pass drains the whole table before any caller hears: each reject
  // is the promise's own capability from sendRPC, so its handlers run as
  // microtasks after this returns, and a call they issue is admitted
  // rather than rejected by the same failure.
  private failPending(err: DisconnectedError): void {
    if (this.pending.size === 0) return;
    this.pending.releaseWire();
    const holdForRetry = !err.terminal && !this.life.disposed;
    for (const [id, flight] of this.pending.flights()) {
      if (holdForRetry && flight.retry !== null) {
        this.pending.queue(id, flight.retry);
        // A call still waiting for its first write keeps its re-send.
        if (flight.sentAt !== 0) flight.retry = null;
        continue;
      }
      this.pending.claim(id)?.reject(err);
    }
  }

  // rejectUnsent settles calls whose frame waits for a write that will
  // never happen. Called when the ladder stops (enterTerminal), so a queued
  // call does not sit out its RPC timeout against a ladder that will not
  // run. Calls already written keep their own exit. Claiming the id being
  // visited is safe: Map iteration tolerates deleting the current key.
  private rejectUnsent(err: DisconnectedError): void {
    for (const id of this.pending.queued()) this.pending.claim(id)?.reject(err);
  }
}

// sameHello compares the two backends' SUBSTANTIVE answers. Clock skew
// is excluded on purpose: it differs on every connection by definition,
// so including it would defeat the change check entirely.
function sameHello(a: TransportHello, b: TransportHello): boolean {
  return a.protocolVersion === b.protocolVersion
    && a.backendId === b.backendId
    && a.backendName === b.backendName
    // A same-build backend restart mints a new launchId and resets process-scoped
    // counters (e.g. project defaults revisions), so subscribers must see it.
    && a.launchId === b.launchId
    // A backend that rebuilt its SPA between two connections is a real
    // change and the one the shell is subscribed for.
    && a.bundleId === b.bundleId
    && a.bundleVersion === b.bundleVersion
    && a.minShellBuild === b.minShellBuild
    && a.shellBuild === b.shellBuild
    // A restart whose sweeps fail differently, or no longer fail, is news
    // the transport strip shows.
    && sameBootFailures(a.bootFailures ?? [], b.bootFailures ?? [])
    && sameHelloRoutes(a.routes ?? [], b.routes ?? [])
    && a.capabilities.length === b.capabilities.length
    && a.capabilities.every((cap, i) => cap === b.capabilities[i]);
}

function sameHelloRoutes(a: readonly ComputerRoute[], b: readonly ComputerRoute[]): boolean {
  return a.length === b.length
    && a.every((route, i) =>
      route.endpoint === b[i]?.endpoint
      && (route.certFingerprint ?? '') === (b[i]?.certFingerprint ?? ''));
}

function loadNotificationActivationSeq(scope: string): number {
  try {
    const value = globalThis.sessionStorage?.getItem(NOTIFICATION_ACTIVATION_SEQ_KEY);
    if (!value) return 0;
    const parsed = JSON.parse(value) as { scope?: unknown; seq?: unknown };
    if (parsed.scope !== scope) return 0;
    return Number.isSafeInteger(parsed.seq) && Number(parsed.seq) >= 0 ? Number(parsed.seq) : 0;
  } catch (error) {
    if (!notificationCheckpointLoadWarningLogged) {
      notificationCheckpointLoadWarningLogged = true;
      console.warn('wsClient: could not load notification activation checkpoint', error);
    }
    return 0;
  }
}

function storeNotificationActivationSeq(scope: string, seq: number): void {
  try {
    globalThis.sessionStorage?.setItem(
      NOTIFICATION_ACTIVATION_SEQ_KEY,
      JSON.stringify({ scope, seq }),
    );
  } catch (error) {
    // Storage is a reload-dedup optimization. Sequence tracking in memory
    // remains authoritative for the live connection when storage is denied.
    if (!notificationCheckpointStoreWarningLogged) {
      notificationCheckpointStoreWarningLogged = true;
      console.warn('wsClient: could not store notification activation checkpoint', error);
    }
  }
}

// generateId returns a random request id. Through `utils/randomId`, never
// `crypto.randomUUID` directly: that API is secure-context only, and a
// plain-HTTP LAN page is a shipped context for this client
// (docs/specs/remote-access.md §15 constraint 6).
function generateId(): string {
  return randomId();
}

// createWSClient is the test entry point. Production code uses the
// singleton at the bottom of this file.
export function createWSClient(opts: WSClientOptions = {}): WSClient {
  return new WSClient(opts);
}

// The production singleton. Module load is side-effect free — the
// connection is established lazily on the first call, subscribe, or
// other public method.
export const wsClient = new WSClient();

// Channel name for the synthetic gap event. Exported so subscribers
// don't have to hard-code the literal.
export const transportGapChannel = TRANSPORT_GAP_CHANNEL;

/** The synthetic event on `transportGapChannel`: frames on `channel` were
 *  lost. `threads`, when present, names every thread whose frames the
 *  server dropped; absent, the loss may have touched any thread. */
export interface TransportGap {
  channel: string;
  seq: number;
  threads?: readonly string[];
}

// Vite HMR re-evaluates this module on edit; without disposing, stale
// clients accumulate with surviving subscribers. dispose() is a no-op
// outside HMR (production builds strip the `import.meta.hot` block).
if (import.meta.hot) {
  import.meta.hot.accept(() => {
    wsClient.close();
  });
}
