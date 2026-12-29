// Wire-frame shapes for the HTTP+WS transport — the TypeScript mirror
// of /internal/transport/frame.go ServerFrame / ClientFrame. We allow
// `unknown` for `result` and `data` because the generated bindings
// unpack them via Create.* factories on the caller's side, not here.

import type { BootFailure } from './bootFailures';
import type { ComputerRoute } from './computerRoute';
import { truncateEnd } from '../utils/truncate';
import { PAGE_MESSAGE_LIMIT } from '../generated/transportConstants';

export interface ServerRPCFrame {
  type: 'rpc';
  id: string;
  result?: unknown;
  // `reason` is present only alongside code 'auth_failed', and names which
  // credential check refused the call. Map it through
  // ./authReason.ts — never render it raw, and never branch on `message`,
  // which is generic prose for non-loopback callers.
  //
  // `scope` is present only alongside 'scope_required', and names the
  // capability the caller's session was not granted (one member of
  // ./scopes.ts's set, `host` included). Same rule: map it through
  // ./scopeRefusal.ts. It is a field rather than prose for the reason
  // `code` is one — a method error's TEXT does not survive the wire for a
  // non-loopback caller, and this is exactly what such a caller must
  // branch on to explain a disabled surface.
  //
  // `backgroundAgents` is present only alongside 'background_agents_running'
  // (a refused Stop) and lists the live background agents the call would
  // have killed. The transport carries it raw: the element shape belongs
  // to the method that refused, and ./backgroundKillRefusal.ts validates
  // it as untrusted input.
  // `reserve` and `resumeAt` are present only alongside
  // 'forge_rate_limited': whether the forge's quota was kept for the
  // user's own actions, and when the forge may be asked again (RFC 3339).
  // `detail` is the failure's diagnostic record (internal/transport
  // ErrorDetail), carried raw and validated by ./errorDetail.ts.
  error?: {
    code: string; message: string; reason?: string; scope?: string;
    transfer?: { operationId: string; backendId: string };
    backgroundAgents?: unknown;
    reserve?: unknown;
    resumeAt?: unknown;
    detail?: unknown;
    // `dispatch` is the dispatcher's mark of its own refusal before any
    // method ran, validated by ./dispatchRefusal.ts.
    dispatch?: unknown;
  };
}

export interface ServerEventFrame {
  type: 'event';
  channel: string;
  seq: number;
  data: unknown;
  gap?: boolean;
  /** On a gap only: the threads whose frames the server dropped
   *  (internal/transport Event.GapThreads). Absent when unattributed. */
  gapThreads?: string[];
  /** A cursor-only frame with no `data` (internal/transport
   *  Event.Watermark): every frame up to `seq` on this channel that this
   *  connection is entitled to has already been sent, and the rest were
   *  withheld by its watch set or lease. Advances the cursor, dispatches
   *  nothing. */
  watermark?: boolean;
}

export interface ServerBatchFrame {
  type: 'batch';
  events: Array<{
    channel: string;
    seq: number;
    data: unknown;
    gap?: boolean;
    gapThreads?: string[];
    watermark?: boolean;
  }>;
}

export interface ServerReplayFrame {
  type: 'replay';
  id?: string;
}

// Server keepalive heartbeat (internal/transport/conn.go keepalive
// loop), or an ordered delivery-boundary echo carrying the client ping's
// `id`. Its arrival — like any frame's — refreshes the staleness watchdog
// and settles any in-flight resume probe.
export interface ServerPingFrame {
  type: 'ping';
  id?: string;
}

// Server hello: the first frame on every connection
// (internal/transport/frame.go helloFrame). States what backend this is,
// what wire dialect it speaks, and its deployment capabilities, so a client
// classifies compatibility before any other frame leaves or is processed.
//
// `WSClient.completeHandshake` gates every connection on `protocolVersion`
// through `protocolMismatchFromHello` (./protocol.ts): compatible proceeds;
// peer-outdated allows only the generated `//ao:bridge` update/step-up RPCs
// and `BRIDGE_EVENT_CHANNELS`; self-outdated blocks all RPCs and events.
export interface ServerHelloFrame {
  type: 'hello';
  /** Current public route snapshot advertised by the backend. */
  routes?: ComputerRoute[];
  /** Channel heads when this socket subscribed, including never-emitted channels. */
  replayBaseline?: Record<string, number>;
  protocolVersion: number;
  capabilities: string[];
  backendId?: string;
  /** Backend process identity; replay cursors cannot cross launches. */
  launchId?: string;
  /** The backend's display name (its hostname). Display only — see
   *  TransportHello.backendName in wsClient.ts. */
  backendName?: string;
  serverTimeMs: number;
  /** The content id of the SPA this backend serves
   *  (internal/bundle). Absent on a backend that supplies no bundle —
   *  a dev-server boot, or one too old to have the routes at all —
   *  which reads as "nothing to sync from" and is never an error. */
  bundleId?: string;
  /** That bundle's app version, for picking the newest among several
   *  attached backends. */
  bundleVersion?: string;
  /** The lowest Android `versionCode` that bundle's native seams can
   *  run on. A shell below it declines the download and says why. */
  minShellBuild?: number;
  /** The Android `versionCode` of the APK published with this backend's
   *  release (`mobile/shell-build.txt`). Sent only beside a bundle. A shell
   *  below it offers that release's APK (lib/native/apkUpdate.ts). */
  shellBuild?: number;
  /** Each boot phase of this backend process that failed without
   *  stopping the boot (transport/bootFailures.ts). Absent when none did. */
  bootFailures?: BootFailure[];
}

export interface ServerSessionEndedFrame {
  type: 'session-ended';
  error: NonNullable<ServerRPCFrame['error']>;
}

export type ServerFrame =
  | ServerSessionEndedFrame
  | ServerRPCFrame
  | ServerEventFrame
  | ServerBatchFrame
  | ServerReplayFrame
  | ServerPingFrame
  | ServerHelloFrame;

export interface ClientRPCFrame {
  type: 'rpc';
  id: string;
  methodId?: number;
  method?: string;
  params: unknown[];
  /**
   * A step-up proof for THIS call: the single-use token
   * `FinishPasskeyStepUp` minted for this session.
   *
   * On the frame rather than in `params` because it is a property of the
   * presentation and not an argument of the method — the gate reads it
   * before dispatch, and no method signature changes to accept one.
   *
   * **Presenting it SPENDS it**, whatever the call answers. So it is
   * attached to exactly one frame, never retained, and never replayed:
   * ./stepUp.ts arms the slot and the frame writer drains it in the same
   * synchronous step.
   */
  stepUpToken?: string;
}

/** Mirrors internal/transport/frame.go MaxReplayChannels. */
export const MAX_REPLAY_CHANNELS = 1024;

export interface ClientReplayFrame {
  type: 'replay';
  lastSeqByChannel: Record<string, number>;
}

/**
 * Name the threads this connection is looking at. The backend narrows the
 * entity-filtered channels (./entityFilteredChannels.ts) to this set and
 * leaves every other channel alone.
 *
 * `threads` is ABSOLUTE — each frame replaces the last, and an empty array
 * is a legal, meaningful value meaning "no panes open". A connection that
 * has never sent one receives everything, which is the default every client
 * that does not speak this frame keeps.
 *
 * `scopes` narrows `provider:item_event` one level further, to the subagent
 * transcripts this connection is viewing: a row whose `parentId` is set
 * arrives only when its `{threadId, scopeRootId}` pair is named here, while
 * root rows follow `threads`. Replaced together with `threads`. `[]` means
 * no agent is being viewed; an ABSENT field means every scope of a watched
 * thread, which is what a client sends when it cannot state its set
 * (internal/transport/frame.go ClientFrame.Scopes).
 *
 * Its own frame type rather than a field on a subscribe frame: the SPA must
 * never send a channel `subscribe`, because the backend counts those to
 * decide whether a dedicated launcher bridge is attached.
 */
export interface ClientWatchFrame {
  type: 'watch';
  threads: string[];
  scopes?: WatchScope[];
  /** Threads whose every scope this connection receives: the compact form
   * of a scope set past the wire's pair bound (internal/transport/frame.go
   * ClientFrame.ScopeThreads). Sent only beside `scopes`. */
  scopeThreads?: string[];
}

/**
 * One subagent transcript a connection is viewing: the rows of `threadId`
 * whose `parentId` is `scopeRootId` (internal/transport/frame.go
 * WatchScope).
 */
export interface WatchScope {
  threadId: string;
  scopeRootId: string;
}

/**
 * Whether this CLIENT is in the foreground. The whole-app native lifecycle
 * and nothing finer: never a pane, never `document.visibilityState`, never
 * focus. A backgrounded connection is one the OS has paused, which is the
 * only case in which nothing on it is being looked at.
 */
export type LeaseState = 'active' | 'background';

/**
 * State this client's lifecycle for one connection. While it says
 * `background` the backend withholds highlight seeds and merges transcript
 * deltas into one frame per row per 250ms; turns, approvals, errors and
 * thread rows are untouched, so badges and push mapping keep working.
 *
 * `active` is what every connection starts in, so a client that never sends
 * one — every desktop and browser client — behaves exactly as it did before
 * the frame existed. The state survives nothing: a reconnect starts active
 * and the client restates a non-active one after hello, the same way it
 * restates its watch set.
 */
export interface ClientLeaseFrame {
  type: 'lease';
  state: LeaseState;
}

/**
 * State whether the screen this client is drawn on is being LOOKED AT, and
 * which threads it is showing.
 *
 * Read for exactly one decision: whether the backend raises an OS
 * notification it was about to raise (`internal/app/app_notifications.go`
 * `screenIsAlreadyLooking`). It never changes what this connection is sent,
 * what it renders, or what work the backend does — off-view work shedding is
 * a rejected design here, and the alternative to a toast is no toast, not a
 * stale pane.
 *
 * Only the backend's OWN screen counts, which the backend decides for itself
 * from the connection's origin: a phone the owner is staring at never
 * silences the desktop in front of them.
 *
 * Both fields are ABSOLUTE and replace the last frame together — this is not
 * a latch. `threads` carries the same bounds as `watch`, and an empty array
 * is legal and meaningful (a screen sitting on its settings page is focused
 * with no thread on it). A connection that has never sent one is treated as
 * unattended, which is what every client predating the frame is and what
 * makes it additive.
 */
export interface ClientPresenceFrame {
  type: 'presence';
  focused: boolean;
  active?: boolean;
  threads: string[];
}

export type ClientFrame =
  | { type: 'ping'; id?: string }
  | ClientRPCFrame
  | ClientReplayFrame
  | ClientWatchFrame
  | ClientLeaseFrame
  | ClientPresenceFrame;

// Logged strings (channel names, error messages) get clamped before
// reaching console / toast surfaces. Bounds remote log output while
// preserving the prefix that identifies the channel. The bound is
// internal/app's pageMessageLimit, which shortens a remote error's label
// so its remedy fits.
const LOG_STRING_MAX = PAGE_MESSAGE_LIMIT;

// clampString truncates oversized log content before it reaches
// console or toast surfaces. The `…` suffix preserves the visual signal
// that the value was abbreviated.
export function clampString(value: string, max = LOG_STRING_MAX): string {
  return truncateEnd(value, max);
}

// extractRpcIdFromOversizedFrame pulls the `id` out of the leading
// portion of a frame too large to JSON.parse safely. ServerFrame's
// `id` is an RPC uuid emitted by call() and is always present at the
// frame's top level; a tolerant regex over the first ~256 chars is
// sufficient to recover it without parsing megabytes of payload.
// Returns null when the prefix doesn't contain an obvious id (frame
// is not an rpc response or shape changed).
const oversizedIdRegex = /"id"\s*:\s*"([^"]{1,128})"/;
export function extractRpcIdFromOversizedFrame(text: string): string | null {
  const prefix = text.slice(0, 256);
  const m = oversizedIdRegex.exec(prefix);
  return m ? m[1] : null;
}
